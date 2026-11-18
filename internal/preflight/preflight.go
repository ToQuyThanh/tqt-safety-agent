// Package preflight asks the user before a run, so the run itself never has to: a short
// sandbox pass (skills prompt-refiner + autorun-preflight in preflight mode; only the
// workspace file names, not their contents) turns the request into a refined prompt,
// scope, done criteria, limits and at most MaxQuestions questions with defaults (JSON).
// The user answers on the terminal and confirms; the contract lands in
// preflight/<task id>/preflight.json and `run --task-id <id>` adopts it as the task
// prompt (the dir moves to tasks/<id>/preflight/).
package preflight

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/jsonx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/progress"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/task"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/textutil"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/trace"
)

const (
	// MaxQuestions asked before a run.
	MaxQuestions = 3
	maxFiles     = 200
	// Heading opens the contract section of the run prompt.
	Heading = "## Preflight (confirmed by the user before the run)"
	shape   = `{"refined_prompt": "...", "scope": "...", "out_of_scope": "...", ` +
		`"done_criteria": ["..."], "limits": "...", "assumptions": ["..."], ` +
		`"questions": [{"question": "...", "default": "..."}]}`
)

// ErrCancelled: the user declined to start the run (or closed the terminal).
type ErrCancelled struct{ Why string }

func (e ErrCancelled) Error() string { return e.Why }

// Question is one preflight question with its default answer.
type Question struct {
	Question string `json:"question"`
	Default  string `json:"default"`
}

// Spec is the validated preflight reply.
type Spec struct {
	RefinedPrompt string     `json:"refined_prompt"`
	Scope         string     `json:"scope"`
	OutOfScope    string     `json:"out_of_scope"`
	DoneCriteria  []string   `json:"done_criteria"`
	Limits        string     `json:"limits"`
	Assumptions   []string   `json:"assumptions"`
	Questions     []Question `json:"questions"`
}

// Answer is the user's answer to one question.
type Answer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// StagedFiles returns the first maxFiles file names of the staged workspace and the total.
func StagedFiles(staged string) ([]string, int) {
	var names []string
	total := 0
	_ = filepath.WalkDir(staged, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		total++
		if len(names) < maxFiles {
			rel, _ := filepath.Rel(staged, p)
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	})
	return names, total
}

// Request is the preflight prompt sent to pi.
func Request(prompt string, files []string, total int) string {
	listing := strings.Join(files, "\n")
	if listing == "" {
		listing = "(no files)"
	}
	if total > len(files) {
		listing += fmt.Sprintf("\n... and %d more", total-len(files))
	}
	return "PREFLIGHT MODE. Do not do the task, do not create or change files, do not delegate. " +
		"This pass only prepares what the orchestrator shows the user before the real run; " +
		"the run itself will not be able to ask anything.\n" +
		"Apply the `prompt-refiner` skill, then the `autorun-preflight` skill (preflight mode) " +
		"to the user request below. Reply with ONLY one JSON object (no code fence, no other " +
		"text) of this shape:\n" + shape + "\n" +
		fmt.Sprintf("At most %d questions, each with a sensible default answer; ", MaxQuestions) +
		"[] when the request is already clear. Write every value in the language of the " +
		"user request.\n\n" +
		fmt.Sprintf("Workspace files uploaded for the run (%d; contents are not available in this pass):\n%s\n\n", total, listing) +
		"User request:\n<<<\n" + prompt + "\n>>>"
}

func txt(v any, limit int) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return textutil.Truncate(strings.TrimSpace(s), limit)
}

func items(v any) []string {
	vals, ok := v.([]any)
	if !ok {
		vals = []any{v}
	}
	out := []string{}
	for _, x := range vals {
		if t := txt(x, 1000); t != "" && len(out) < 10 {
			out = append(out, t)
		}
	}
	return out
}

// Parse validates the preflight reply (prose or a code fence around the JSON is tolerated).
func Parse(text string) (Spec, error) {
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	var raw map[string]any
	if start < 0 || start >= end || json.Unmarshal([]byte(text[start:end+1]), &raw) != nil || raw == nil {
		return Spec{}, taskerr.New("preflight reply is not a JSON object")
	}
	questions := []Question{}
	qs, _ := raw["questions"].([]any)
	for _, q := range qs {
		if s, ok := q.(string); ok {
			q = map[string]any{"question": s}
		}
		if m, ok := q.(map[string]any); ok && txt(m["question"], 4000) != "" {
			questions = append(questions, Question{Question: txt(m["question"], 1000), Default: txt(m["default"], 1000)})
		}
	}
	if len(questions) > MaxQuestions {
		questions = questions[:MaxQuestions]
	}
	spec := Spec{RefinedPrompt: txt(raw["refined_prompt"], 20000), Scope: txt(raw["scope"], 4000),
		OutOfScope: txt(raw["out_of_scope"], 4000), DoneCriteria: items(raw["done_criteria"]),
		Limits: txt(raw["limits"], 4000), Assumptions: items(raw["assumptions"]), Questions: questions}
	if spec.RefinedPrompt == "" {
		return Spec{}, taskerr.New("preflight reply has no refined_prompt")
	}
	return spec, nil
}

// Compose is the run's prompt: refined request + the contract the user confirmed.
func Compose(original string, spec Spec, answers []Answer, note string) string {
	lines := []string{spec.RefinedPrompt, "", Heading,
		"The user confirmed this before the run. It is the task contract: follow it and do " +
			"not ask questions during the run.", "",
		"Original request (it wins if the refined text above conflicts with it):",
		"<<<", original, ">>>", ""}
	for _, f := range [][2]string{{"Scope", spec.Scope}, {"Out of scope", spec.OutOfScope}, {"Limits", spec.Limits}} {
		if f[1] != "" {
			lines = append(lines, "- "+f[0]+": "+f[1])
		}
	}
	for _, f := range []struct {
		label string
		vals  []string
	}{{"Done when", spec.DoneCriteria}, {"Assumptions", spec.Assumptions}} {
		if len(f.vals) > 0 {
			lines = append(lines, "- "+f.label+":")
			for _, v := range f.vals {
				lines = append(lines, "  - "+v)
			}
		}
	}
	if len(answers) > 0 {
		lines = append(lines, "- Answers from the user:")
		for _, a := range answers {
			lines = append(lines, "  - Q: "+a.Question, "    A: "+a.Answer)
		}
	}
	if note != "" {
		lines = append(lines, "- Note from the user: "+note)
	}
	return strings.TrimRight(strings.Join(lines, "\n"), " \t\n\r") + "\n"
}

// Runner runs preflight passes.
type Runner struct{ Svc *task.Service }

// pass is one short pi call in a throwaway sandbox; returns the validated spec.
func (r *Runner) pass(ctx context.Context, id, prompt string, opts config.Options, work string) (Spec, error) {
	s := r.Svc
	files, total := StagedFiles(filepath.Join(s.TaskDir(id), "input"))
	name := "pre-" + id // OpenShell 0.1.8: sandbox names are at most 19 chars
	events := filepath.Join(work, "events.jsonl")
	rc, err := func() (int, error) {
		release, err := s.Slot(ctx, func() { fmt.Fprintln(os.Stderr, "preflight: waiting for a free sandbox slot...") })
		if err != nil {
			return 0, err
		}
		defer release()
		defer s.Shell.Delete(name, 0)
		if err := s.CreateSandbox(ctx, name, opts); err != nil {
			return 0, err
		}
		if _, err := s.Shell.Sh(ctx, name, fmt.Sprintf(`mkdir -p "%s"`, config.SandboxWork), nil, 0); err != nil {
			return 0, err
		}
		ev, err := os.Create(events)
		if err != nil {
			return 0, err
		}
		defer ev.Close()
		errLog, err := os.OpenFile(filepath.Join(work, "stderr.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return 0, err
		}
		defer errLog.Close()
		pi := append(s.PiArgs(opts, false), "--mode", "json", "--session-dir", config.SandboxSession, Request(prompt, files, total))
		execOpts := append([]string{"--workdir", config.SandboxWork, "--timeout", fmt.Sprint(int(s.Cfg.PreflightTimeout.Seconds()))}, task.PiEnv()...)
		res, err := openshell.Run(ctx, openshell.Cmd{Args: s.Shell.ExecArgs(name, execOpts, pi...), Stdout: ev, Stderr: errLog,
			Timeout: s.Cfg.PreflightTimeout + s.Cfg.PiTimeoutGrace})
		if err != nil {
			return 0, err
		}
		if res.TimedOut {
			return 0, taskerr.New("preflight timed out after %ds", int(s.Cfg.PreflightTimeout.Seconds()))
		}
		return res.Code, nil
	}()
	if err != nil {
		return Spec{}, err
	}
	text, llmErr, _ := task.ParseEvents(events)
	if llmErr != "" || rc != 0 {
		if llmErr == "" {
			llmErr = fmt.Sprintf("pi exit code %d", rc)
		}
		return Spec{}, taskerr.New("preflight failed: %s", llmErr)
	}
	return Parse(text)
}

func show(spec Spec, out io.Writer) {
	fmt.Fprintf(out, "\n== Refined task ==\n%s\n", spec.RefinedPrompt)
	for _, f := range [][2]string{{"Scope", spec.Scope}, {"Out of scope", spec.OutOfScope}, {"Limits", spec.Limits}} {
		if f[1] != "" {
			fmt.Fprintf(out, "\n%s: %s\n", f[0], f[1])
		}
	}
	for _, f := range []struct {
		label string
		vals  []string
	}{{"Done when", spec.DoneCriteria}, {"Assumptions", spec.Assumptions}} {
		if len(f.vals) > 0 {
			fmt.Fprintf(out, "\n%s:\n", f.label)
			for _, v := range f.vals {
				fmt.Fprintf(out, "  - %s\n", v)
			}
		}
	}
}

// Ask runs the preflight: returns preflight/<id>/ holding preflight.json, or "" when
// the user chose to run the original prompt after a failed pass. ErrCancelled when the
// user says no.
func (r *Runner) Ask(ctx context.Context, id, prompt string, opts config.Options, in io.Reader, out io.Writer) (string, error) {
	work := r.Svc.PreflightDir(id)
	os.RemoveAll(work)
	if err := os.MkdirAll(work, 0o755); err != nil {
		return "", err
	}
	owner, _ := jsonx.Compact(status.Self().Map()) // for task.Reap
	if err := os.WriteFile(filepath.Join(work, "owner.json"), owner, 0o644); err != nil {
		return "", err
	}
	if trace.Active() { // quiet CLI: command traces stay with the preflight
		if err := trace.SetLog(filepath.Join(work, "orchestrator.log")); err != nil {
			return "", err
		}
	}
	br := bufio.NewReader(in)
	ask := func(question string) (string, error) {
		fmt.Fprint(out, question)
		for {
			line, err := br.ReadString('\n')
			if line == "" && err != nil {
				return "", ErrCancelled{"no answer (input closed)"}
			}
			if utf8.ValidString(line) {
				return strings.TrimSpace(line), nil
			}
			fmt.Fprintf(out, "preflight: that answer %s\n%s", textutil.NotUTF8Hint, question)
		}
	}
	fmt.Fprintln(out, "preflight: refining the request and preparing questions (Ctrl-C cancels)...")
	spec, err := r.pass(ctx, id, prompt, opts, work)
	if err != nil {
		if ctx.Err() != nil {
			return "", context.Cause(ctx)
		}
		fmt.Fprintf(out, "preflight: %v\n", err) // sandbox or LLM
		a, aerr := ask("Run with the original prompt, without preflight? [Y/n] ")
		if aerr != nil {
			return "", aerr
		}
		if a = strings.ToLower(a); a == "n" || a == "no" {
			return "", ErrCancelled{"cancelled by the user"}
		}
		os.RemoveAll(work)
		return "", nil
	}
	show(spec, out)
	answers := []Answer{}
	for i, q := range spec.Questions {
		hint := ""
		if q.Default != "" {
			hint = "\n   [Enter = " + q.Default + "]"
		}
		a, err := ask(fmt.Sprintf("\nQ%d. %s%s\n> ", i+1, q.Question, hint))
		if err != nil {
			return "", err
		}
		if a == "" {
			a = q.Default
		}
		if a == "" {
			a = "(no answer)"
		}
		answers = append(answers, Answer{Question: q.Question, Answer: a})
	}
	note := ""
	for {
		c, err := ask("\nStart the run with this? [Y]es / [n]o / [e] add a note for the agent: ")
		if err != nil {
			return "", err
		}
		c = strings.ToLower(c)
		if c == "" || c == "y" || c == "yes" {
			break
		}
		if c == "n" || c == "no" {
			return "", ErrCancelled{"cancelled by the user"}
		}
		if c == "e" || c == "note" {
			n, err := ask("Note: ")
			if err != nil {
				return "", err
			}
			note = strings.TrimSpace(note + "\n" + n)
		}
	}
	data, err := jsonx.Indent(map[string]any{"original_prompt": prompt, "spec": spec, "answers": answers, "note": note,
		"prompt": Compose(prompt, spec, answers, note), "confirmed": progress.Now()})
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(work, "preflight.json"), data, 0o644); err != nil {
		return "", err
	}
	fmt.Fprintln(out, "preflight: confirmed; the run will not ask anything else.")
	return work, nil
}

// Adopt returns the confirmed prompt and the preflight dir for `run --task-id`, ok=false
// without a preflight.
func Adopt(svc *task.Service, id, prompt string) (string, string, bool, error) {
	d := svc.PreflightDir(id)
	data, err := os.ReadFile(filepath.Join(d, "preflight.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, taskerr.New("unreadable preflight for task %s: %v", id, err)
	}
	var pf struct {
		Original *string `json:"original_prompt"`
		Prompt   *string `json:"prompt"`
	}
	if err := json.Unmarshal(data, &pf); err != nil {
		return "", "", false, taskerr.New("unreadable preflight for task %s: %v", id, err)
	}
	if pf.Original == nil || *pf.Original != prompt || pf.Prompt == nil {
		return "", "", false, taskerr.New("the preflight of task %s was made for a different prompt", id)
	}
	return *pf.Prompt, d, true, nil
}
