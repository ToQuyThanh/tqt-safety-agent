package task

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/progress"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/textutil"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/workspace"
)

// TruncatedError: stopReason "length": Gemini 4 thinking shares the output budget
// (maxTokens in harness/_shared/models.json), so a long reasoning turn can stop before
// the answer.
const TruncatedError = "output truncated (stopReason length): the model hit its output limit; " +
	"retry with a lower --thinking level or split the request"

// ParseEvents returns the last assistant text, the LLM error of the final state and the
// summed token usage from pi JSON events. Only the last assistant message decides the
// error: pi retries a failed call (e.g. 429) itself, so an error followed by a good
// reply is not one. A final stopReason "length" means the answer was cut off.
func ParseEvents(eventsFile string) (text string, llmErr string, usage map[string]any) {
	in, out, cost := 0.0, 0.0, 0.0
	defer func() { usage = map[string]any{"input": in, "output": out, "cost": cost} }()
	f, err := os.Open(eventsFile)
	if err != nil {
		return "", "", nil
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && strings.Contains(string(line), `"message_end"`) { // cheap skip
			var ev map[string]any
			if json.Unmarshal(line, &ev) == nil && ev["type"] == "message_end" {
				msg, _ := ev["message"].(map[string]any)
				if msg["role"] == "assistant" {
					u, _ := msg["usage"].(map[string]any)
					in += numOf(u["input"])
					out += numOf(u["output"])
					c, _ := u["cost"].(map[string]any)
					cost += numOf(c["total"])
					switch msg["stopReason"] {
					case "error":
						e, _ := msg["errorMessage"].(string)
						if e == "" {
							e = "LLM error"
						}
						llmErr = textutil.Truncate(e, 2000)
					case "length":
						llmErr = TruncatedError
					default:
						llmErr = "" // a later successful reply supersedes earlier failures
					}
					var parts []string
					content, _ := msg["content"].([]any)
					for _, c := range content {
						if cm, _ := c.(map[string]any); cm["type"] == "text" {
							s, _ := cm["text"].(string)
							parts = append(parts, s)
						}
					}
					if joined := strings.Join(parts, ""); joined != "" {
						text = joined
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func numOf(v any) float64 { f, _ := v.(float64); return f }

func seconds(d time.Duration) string { return strconv.Itoa(int(d.Seconds())) }

// RunTask runs a queued task to the end and returns its final status. err is set only
// when a signal interrupted it (the status is recorded first).
func (s *Service) RunTask(ctx context.Context, id, prompt string, opts config.Options, repo, reviewSrc string) (status.Status, error) {
	dir := s.TaskDir(id)
	name := "task-" + id
	first, err := status.Update(dir, map[string]any{"status": "queued", "owner": status.Self().Map()})
	if err != nil {
		return nil, err
	}
	result := map[string]any{}
	runErr := func() error {
		if _, err := progress.SetStep(dir, "queued", nil); err != nil {
			return err
		}
		release, err := s.Slot(ctx, func() {
			_, _ = progress.SetStep(dir, fmt.Sprintf("queued: waiting for a free sandbox slot (MAX_PARALLEL_SANDBOXES=%d)", s.Cfg.MaxParallel), nil)
		})
		if err != nil {
			return err
		}
		var rc *int
		timedOut, synced := false, false
		err = func() error {
			defer release()
			started := progress.Now()
			if _, err := status.Update(dir, map[string]any{"status": "running", "started": started}); err != nil {
				return err
			}
			done := s.session(name, dir)
			defer done()
			if _, err := progress.SetStep(dir, "preparing sandbox", nil); err != nil {
				return err
			}
			if err := s.PrepareSandbox(ctx, name, dir, opts, repo, reviewSrc, ""); err != nil {
				return err
			}
			pi := append(s.PiArgs(opts, false), "--mode", "json", "--session-dir", config.SandboxSession)
			events, err := os.Create(filepath.Join(dir, "events.jsonl"))
			if err != nil {
				return err
			}
			errLog, err := os.OpenFile(filepath.Join(dir, "stderr.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
			if err != nil { // keeps PrepareSandbox warnings
				events.Close()
				return err
			}
			stop, watched := make(chan struct{}), make(chan struct{})
			go func() {
				progress.Watch(dir, events.Name(), stop, started, s.Cfg.ProgressPoll, s.Cfg.ProgressBeat)
				close(watched)
			}()
			t0 := time.Now()
			opts := append([]string{"--workdir", config.SandboxWork, "--timeout", seconds(s.Cfg.TaskTimeout)}, PiEnv()...)
			res, runErr := openshell.Run(ctx, openshell.Cmd{Args: s.Shell.ExecArgs(name, opts, append(pi, prompt)...),
				Stdout: events, Stderr: errLog, Timeout: s.Cfg.TaskTimeout + s.Cfg.PiTimeoutGrace})
			close(stop)
			<-watched
			events.Close()
			errLog.Close()
			if runErr != nil {
				return runErr // interrupted
			}
			if !res.TimedOut {
				code := res.Code
				rc = &code
			}
			timedOut = rc == nil || (*rc != 0 && time.Since(t0) >= s.Cfg.TaskTimeout)
			if _, err := progress.SetStep(dir, "saving workspace and session", map[string]any{"state": "running"}); err != nil {
				return err
			}
			synced = s.PullResults(ctx, name, dir) // also after a timeout: keep partial work
			return ctx.Err()
		}()
		if err != nil {
			return err
		}
		// Sandbox deleted and slot released: the rest is local work.
		if _, err := progress.SetStep(dir, "computing changes", nil); err != nil {
			return err
		}
		summary, llmErr, usage := ParseEvents(filepath.Join(dir, "events.jsonl"))
		if s.BeforeChanges != nil {
			s.BeforeChanges(dir)
		}
		changes, skipped, err := workspace.WriteChanges(dir)
		if err != nil {
			return err
		}
		ok := rc != nil && *rc == 0 && llmErr == "" && synced
		var exitCode, errv any
		if rc != nil {
			exitCode = *rc
		}
		switch {
		case timedOut:
			errv = "timeout"
		case llmErr != "":
			errv = llmErr
		case !synced:
			errv = "workspace pull failed"
		}
		st := "failed"
		if ok {
			st = "done"
		}
		for k, v := range map[string]any{"status": st, "exit_code": exitCode, "summary": summary, "error": errv,
			"usage": usage, "changes": changes, "subagents": s.CountSubagents(dir)} {
			result[k] = v
		}
		if len(skipped) > 0 {
			result["skipped_paths"] = skipped
		}
		if first.Str("review_of") != "" {
			result["verdict"] = nullable(ReviewVerdict(dir))
		}
		return nil
	}()
	if runErr != nil {
		if intr, ok := interrupted(ctx); ok { // SIGTERM/SIGHUP/Ctrl-C: record, then exit
			final, _ := progress.Finish(dir, map[string]any{"status": "error", "error": intr.Error()})
			return final, intr
		}
		result = map[string]any{"status": "error", "error": runErr.Error()}
	}
	return progress.Finish(dir, result)
}

// CountSubagents counts the subagent runs recorded in artifacts/subagents/index.jsonl.
func (s *Service) CountSubagents(dir string) int {
	data, err := os.ReadFile(filepath.Join(dir, "artifacts", "subagents", "index.jsonl"))
	if err != nil || len(data) == 0 {
		return 0
	}
	n := strings.Count(string(data), "\n")
	if !strings.HasSuffix(string(data), "\n") {
		n++
	}
	return n
}

var verdictRE = regexp.MustCompile(`(?im)^[#>*\s-]*verdict[*\s]*:[*\s]*(PASS|PARTIAL|FAIL)\b`)

// ReviewVerdict is PASS / PARTIAL / FAIL from artifacts/REVIEW.md, "" when missing.
func ReviewVerdict(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "artifacts", "REVIEW.md"))
	if err != nil {
		return ""
	}
	m := verdictRE.FindSubmatch(data)
	if m == nil {
		return ""
	}
	return strings.ToUpper(string(m[1]))
}

// ChatTask runs the interactive pi TUI inside the sandbox, attached to this process's
// terminal. tasks/<id>/work and session/ mirror the sandbox every ChatSync and at exit.
// live also keeps live/ snapshots for the CLI's live sync. resumeFrom = a previous task
// dir whose pi session is continued.
func (s *Service) ChatTask(ctx context.Context, id string, opts config.Options, repo, prompt string, live bool, resumeFrom string) (status.Status, error) {
	dir := s.TaskDir(id)
	var snaps *workspace.Live
	if live {
		snaps = workspace.NewLive(dir)
		defer snaps.Done() // also on failure / interrupt, so the CLI's loop ends
	}
	return s.chat(ctx, dir, "chat-"+id, opts, repo, prompt, snaps, resumeFrom)
}

func (s *Service) chat(ctx context.Context, dir, name string, opts config.Options, repo, prompt string, snaps *workspace.Live, resumeFrom string) (status.Status, error) {
	log := filepath.Join(dir, "stderr.log")
	if _, err := status.Update(dir, map[string]any{"status": "queued", "owner": status.Self().Map()}); err != nil {
		return nil, err
	}
	result := map[string]any{}
	runErr := func() error {
		release, err := s.Slot(ctx, func() {
			fmt.Fprintf(os.Stderr, "Waiting for a free sandbox slot (MAX_PARALLEL_SANDBOXES=%d)...\n", s.Cfg.MaxParallel)
		})
		if err != nil {
			return err
		}
		var code int
		synced := false
		err = func() error {
			defer release()
			if _, err := status.Update(dir, map[string]any{"status": "running", "started": progress.Now()}); err != nil {
				return err
			}
			done := s.session(name, dir)
			defer done()
			fmt.Fprintf(os.Stderr, "Preparing sandbox (profile=%s policy=%s provider=%s model=%s)...\n",
				opts.Profile, opts.Policy, opts.Provider, opts.Model)
			sessionSrc := ""
			if resumeFrom != "" {
				sessionSrc = filepath.Join(resumeFrom, "session")
			}
			if err := s.PrepareSandbox(ctx, name, dir, opts, repo, "", sessionSrc); err != nil {
				return err
			}
			if snaps != nil { // after a --repo clone: it is part of the base
				if err := snaps.Start(filepath.Join(dir, "input")); err != nil {
					return err
				}
			}
			pi := append(s.PiArgs(opts, resumeFrom != ""), "--session-dir", config.SandboxSession)
			if prompt != "" {
				pi = append(pi, prompt)
			}
			term := []string{"--env", "TERM=" + envOr("TERM", "xterm-256color"), "--env", "COLORTERM=" + envOr("COLORTERM", "truecolor")}
			stop, mirrored := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(mirrored)
				if s.Cfg.ChatSync <= 0 {
					return
				}
				s.mirror(ctx, name, dir, log, snaps, stop)
			}()
			execOpts := append(append([]string{"--tty", "--workdir", config.SandboxWork}, PiEnv()...), term...)
			// No stdout redirect: pi draws its TUI straight onto the user's terminal.
			res, runErr := openshell.Run(ctx, openshell.Cmd{Args: s.Shell.ExecArgs(name, execOpts, pi...), Tty: true, Quiet: true})
			close(stop)
			<-mirrored
			if runErr != nil {
				return runErr
			}
			code = res.Code
			fmt.Fprintln(os.Stderr, "\nSaving workspace and session...")
			synced = s.PullResults(ctx, name, dir)
			return ctx.Err()
		}()
		if err != nil {
			return err
		}
		if snaps != nil {
			if _, err := snaps.Snapshot(filepath.Join(dir, "work")); err != nil { // the chat result still counts
				warnTask(dir, "final live snapshot failed: "+err.Error())
			}
		}
		changes, skipped, err := workspace.WriteChanges(dir)
		if err != nil {
			return err
		}
		st := "failed"
		if code == 0 && synced {
			st = "done"
		}
		var errv any
		if !synced {
			errv = "workspace pull failed"
		}
		for k, v := range map[string]any{"status": st, "exit_code": code, "changes": changes,
			"subagents": s.CountSubagents(dir), "error": errv} {
			result[k] = v
		}
		if len(skipped) > 0 {
			result["skipped_paths"] = skipped
		}
		return nil
	}()
	if runErr != nil {
		if intr, ok := interrupted(ctx); ok {
			final, _ := status.Update(dir, map[string]any{"status": "error", "error": intr.Error(), "finished": progress.Now()})
			return final, intr
		}
		result = map[string]any{"status": "error", "error": runErr.Error()}
	}
	result["finished"] = progress.Now()
	return status.Update(dir, result)
}

// mirror keeps tasks/<id>/work + session mirrored while the TUI runs. It backs off on
// large workspaces (never more than ~1/4 of the time pulling) and never prints: pi's
// TUI owns the terminal.
func (s *Service) mirror(ctx context.Context, name, dir, log string, snaps *workspace.Live, stop <-chan struct{}) {
	delay := s.Cfg.ChatSync
	for {
		select {
		case <-stop:
			return
		case <-time.After(delay):
		}
		t0 := time.Now()
		func() {
			defer func() {
				if r := recover(); r != nil {
					_ = fsx.AppendLine(log, fmt.Sprintf("mirror: panic: %v", r))
				}
			}()
			if snaps != nil && snaps.Started {
				s.Pusher.ApplyPushes(ctx, name, dir, snaps, log) // the user's edits first
			}
			if s.Puller.PullWork(ctx, name, dir, log, true) && snaps != nil {
				if _, err := snaps.Snapshot(filepath.Join(dir, "work")); err != nil {
					_ = fsx.AppendLine(log, "mirror: "+err.Error())
				}
			}
			s.Puller.PullDir(ctx, name, filepath.Join(dir, "session"), config.SandboxSession, log, true)
		}()
		delay = max(s.Cfg.ChatSync, 4*time.Since(t0))
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
