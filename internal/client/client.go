// Package client is the agent CLI (`./agent`, `agent.bat`): one Go binary for Linux,
// macOS and Windows around the orchestrator container. It stages workspaces, runs
// tasks through `docker compose exec`, shows progress and syncs results back (3-way).
package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/lease"
)

const usage = `agent: CLI around the orchestrator container.

  agent run "<prompt>" [options]        run a task and wait for it. On a terminal it
                                        first refines the prompt and asks up to 3
                                        questions (scope, done criteria, limits), then
                                        runs without asking anything else
      --yes, -y           run: skip those questions (also AGENT_PREFLIGHT=0, or no terminal)
      --json              run: print the final status as JSON (the default when stdout is
                          not a terminal); on a terminal the result is shown as text and
                          command traces go to results/tasks/<id>/orchestrator.log
                          (AGENT_VERBOSE=1 keeps them on screen; NO_COLOR=1: no colours)
  agent chat ["<first prompt>"] [options]  interactive pi TUI in a sandbox
      --workspace DIR     contents of DIR become the workspace (/sandbox/work, a git repo
                          whose first commit is the upload); the agent's changes are synced
                          back into DIR: at the end (run) or every few seconds while
                          chatting (chat; log: results/tasks/<id>/live-sync.log); while
                          chatting, your own edits in DIR are sent to the agent too
      --no-sync           do not write changes back into --workspace
      --resume TASK-ID    continue an earlier chat (its conversation, and its files unless
                          --workspace is given); --workspace defaults to the folder TASK-ID
                          ran against, when it still exists
      --all-files         upload the whole --workspace; default for a git repo is
                          only files git does not ignore (tracked + untracked)
      --input PATH        copy a file or dir into the workspace (repeatable, never synced back;
                          its name must not exist at the top level of --workspace)
      --profile NAME      harness profile (harness/<NAME>), default: default
      --policy NAME       sandbox policy (policies/<NAME>.yaml), default: from profile
      --provider NAME     vertex (default) | aistudio | deepseek
      --model ID          gemini-4-hydrogen | gemini-4-argon | gemini-4-carbon
                          (deepseek: deepseek-flash | deepseek-v4-pro)
      --thinking LEVEL    off | minimal | low | medium | high
      --repo URL          https git repo cloned into workspace/repo
  agent review <task-id> [options]     re-validate a finished task in a new sandbox
                                       (checks claims, re-runs tests, writes REVIEW.md)
  agent artifacts <task-id>            list working notes + subagent runs of a task
  agent sync <task-id> <dir>           apply a task's changes to <dir> (3-way, safe);
                                       AGENT_RESULTS_DIR overrides the results dir
  agent status <task-id>               print status.json
  agent status <task-id> --follow      live progress until the task ends (also printed
                                       on stderr by run; AGENT_PROGRESS=0 turns it off)
  agent config                         list profiles, policies, providers, models
  agent logs <task-id>                 pi event stream (JSONL)
  agent shell                          shell in the orchestrator container

Relative paths (--workspace, --input, sync <dir>) are relative to the current directory.

Per task: results/tasks/<id>/input (before), work (after = /sandbox/work), changes.txt,
  changes.patch, artifacts/ (notes, subagents/), session/ (pi session JSONL),
  workspace.path (the --workspace folder, used by --resume)

Exit codes (run, chat, sync): the task's exit code when it is non-zero (1 = task failed);
  otherwise 0 = done and synced cleanly, 3 = synced with conflicts (<file>.agent-<id>
  copies written), 4 = sync failures (refused changes.txt rows, failed copy/delete,
  missing changes.txt). 2 = usage error.
`

// progName is how the user called us: tqt-agent (installed on PATH), ./agent (the repo
// launcher, which passes AGENT_PROG) or agent.bat.
func progName() string {
	p := os.Getenv("AGENT_PROG")
	if p == "" {
		p = strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	}
	if p == "agent" {
		return "./agent"
	}
	return p
}

// usageText is the help with the caller's command name.
func usageText() string {
	prog := progName()
	return strings.ReplaceAll(strings.Replace(usage, "agent: CLI", prog+": CLI", 1), "\n  agent ", "\n  "+prog+" ")
}

// usageError exits 2 with "agent: <msg>".
type usageError string

func (e usageError) Error() string { return string(e) }

// exitCode exits with the code, silently.
type exitCode int

func (e exitCode) Error() string { return "exit " + strconv.Itoa(int(e)) }

// cli is the bootstrapped state shared by every command.
type cli struct {
	root    string // repo root: docker-compose.yml and results/ live here
	results string
	stdout  io.Writer
	stderr  io.Writer
	ctx     context.Context
	sig     chan os.Signal
	// interrupted is the Ctrl-C / SIGTERM / SIGHUP received while a child ran (exit
	// 130 / 143 / 129 once it is done).
	interrupted os.Signal
	// lease is held while an orchestrator task command runs (orchTask).
	lease *lease.Holder
}

// Execute runs the agent CLI and returns the exit code.
func Execute() int {
	c := &cli{stdout: os.Stdout, stderr: os.Stderr}
	c.root = findRoot()
	c.results = filepath.Join(c.root, "results")
	var cancel context.CancelFunc
	c.ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	c.sig = make(chan os.Signal, 2)
	// SIGHUP: a closed terminal must stop the task too, not just kill this process.
	signal.Notify(c.sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(c.sig)
	restore := setupConsole()
	defer restore()
	warnIfStale(c.root, c.stderr)
	err := c.dispatch(os.Args[1:])
	var ue usageError
	var ec exitCode
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue):
		fmt.Fprintf(c.stderr, "agent: %s\n", strings.ReplaceAll(string(ue), "usage: agent ", "usage: "+progName()+" "))
		return 2
	case errors.As(err, &ec):
		return int(ec)
	default:
		fmt.Fprintf(c.stderr, "agent: %v\n", err)
		return 1
	}
}

// findRoot: AGENT_ROOT (set by the ./agent and agent.bat launchers), else the binary's
// dir or its parent (bin/tqt-agent) when it holds docker-compose.yml, else the binary's dir.
func findRoot() string {
	if r := os.Getenv("AGENT_ROOT"); r != "" {
		if abs, err := filepath.Abs(r); err == nil {
			return abs
		}
		return r
	}
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	dir := filepath.Dir(exe)
	for _, d := range []string{dir, filepath.Dir(dir)} {
		if lexists(filepath.Join(d, "docker-compose.yml")) {
			return d
		}
	}
	return dir
}

// warnIfStale tells when the binary is older than its sources in a repo checkout (after
// a git pull): the ./agent launcher rebuilds by itself, agent.bat cannot.
func warnIfStale(root string, out io.Writer) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	st, err := os.Stat(exe)
	if err != nil || !lexists(filepath.Join(root, "cmd", "agent")) {
		return
	}
	built := st.ModTime()
	stale := false
	for _, src := range []string{"cmd/agent", "internal/client", "go.mod", "go.sum"} {
		_ = filepath.Walk(filepath.Join(root, filepath.FromSlash(src)), func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && info.ModTime().After(built) {
				stale = true
				return filepath.SkipAll
			}
			return nil
		})
	}
	if stale {
		fmt.Fprintf(out, "agent: warning: %s is older than its sources; rebuild it (bootstrap, or scripts/build-agent.sh)\n", exe)
	}
}

// needsRoot: commands that talk to the orchestrator or read results/ need the checkout.
var needsRoot = map[string]bool{"status": true, "logs": true, "review": true, "artifacts": true,
	"config": true, "shell": true, "run": true, "chat": true}

func (c *cli) dispatch(args []string) error {
	cmd := ""
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	if needsRoot[cmd] && !lexists(filepath.Join(c.root, "docker-compose.yml")) && !isDir(c.results) {
		return usageError(fmt.Sprintf("cannot find the tqt-safety-agent checkout (no docker-compose.yml in %s); "+
			"run its bootstrap (installs the agent command), or set AGENT_ROOT to the repo folder", c.root))
	}
	switch cmd {
	case "status":
		return c.status(args)
	case "logs":
		if len(args) < 1 {
			return usageError("usage: agent logs <task-id>")
		}
		return c.cat(filepath.Join(c.results, "tasks", args[0], "events.jsonl"))
	case "sync":
		if len(args) < 2 {
			return usageError("usage: agent sync <task-id> <dir>")
		}
		dir, _ := filepath.Abs(args[1])
		return exitCode(SyncBack(c.syncResults(), args[0], dir, nil, c.stderr).Code())
	case "review":
		return c.review(args)
	case "artifacts":
		return c.artifacts(args)
	case "config":
		return c.orchExit(false, nil, "config")
	case "shell":
		return c.compose(true, nil, "exec", "orchestrator", "bash")
	case "_sync-apply": // internal entry points for tests/test_sync.sh (no docker)
		if len(args) < 5 {
			return usageError("usage: agent _sync-apply <base> <new> <rows> <dir> <id> [skip...]")
		}
		return exitCode(SyncApply(args[0], args[1], args[2], args[3], args[4], args[5:], nil, c.stderr).Code())
	case "_live-sync":
		if len(args) < 2 {
			return usageError("usage: agent _live-sync <task-id> <dir> [skip...]")
		}
		return c.liveSyncOnly(args[0], args[1], args[2:])
	case "run", "chat":
		return c.runOrChat(cmd, args)
	case "", "help", "-h", "--help":
		fmt.Fprint(c.stdout, usageText())
		return nil
	}
	fmt.Fprint(c.stderr, usageText())
	return exitCode(2)
}

func (c *cli) syncResults() string {
	if r := os.Getenv("AGENT_RESULTS_DIR"); r != "" {
		return r
	}
	return c.results
}

func (c *cli) cat(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(c.stdout, f)
	return err
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envSeconds(k string, def float64) time.Duration {
	v, err := strconv.ParseFloat(os.Getenv(k), 64)
	if err != nil || v < 0 {
		v = def
	}
	return time.Duration(v * float64(time.Second))
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

func (c *cli) status(args []string) error {
	follow, id := false, ""
	for _, a := range args {
		if a == "-f" || a == "--follow" {
			follow = true
		} else {
			id = a
		}
	}
	if id == "" {
		return usageError("usage: agent status <task-id> [--follow]")
	}
	f := filepath.Join(c.results, "tasks", id, "status.json")
	if !follow {
		return c.cat(f)
	}
	if !idRE.MatchString(id) {
		return usageError(fmt.Sprintf("bad task id '%s'", id))
	}
	if !lexists(f) {
		return usageError("no such task: results/tasks/" + id + "/status.json")
	}
	followProgress(c.ctx, f, true, envSeconds("AGENT_PROGRESS_INTERVAL", 1), envSeconds("AGENT_PROGRESS_HEARTBEAT", 30), c.stderr, c.stdout)
	return nil
}

func (c *cli) artifacts(args []string) error {
	id := ""
	if len(args) > 0 {
		id = args[0]
	}
	dir := filepath.Join(c.results, "tasks", id, "artifacts")
	if id == "" || !isDir(dir) {
		return usageError(fmt.Sprintf("usage: agent artifacts <task-id> (no artifacts for '%s')", id))
	}
	var files []string
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && !strings.HasSuffix(info.Name(), ".json") {
			rel, _ := filepath.Rel(dir, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(files)
	for _, f := range files {
		fmt.Fprintln(c.stdout, f)
	}
	return nil
}

func (c *cli) review(args []string) error {
	if len(args) < 1 {
		return usageError("usage: agent review <task-id> [--policy P] [--model M] ...")
	}
	id := newID()
	rc, err := c.orchTask(id, false, append(append([]string{"review"}, args...), "--task-id", id)...)
	if err != nil {
		return err
	}
	report := filepath.Join(c.results, "tasks", id, "artifacts", "REVIEW.md")
	if lexists(report) {
		fmt.Fprintf(c.stderr, "report: results/tasks/%s/artifacts/REVIEW.md\n", id)
	}
	return exitCode(rc)
}

// compose runs `docker compose <args>` in the repo root. tty: the terminal is the
// child's (interactive); otherwise stdin is in (nil: none) and stdout ours.
func (c *cli) compose(tty bool, in io.Reader, args ...string) error {
	rc, err := c.run(exec.CommandContext(c.ctx, "docker", append([]string{"compose"}, args...)...), tty, in, nil)
	if err != nil {
		return err
	}
	return exitCode(rc)
}

// orch runs an orchestrator command in its container: `docker compose exec [-T]
// orchestrator orchestrator <args>`. tty is needed by chat and preflight.
func (c *cli) orch(tty bool, in io.Reader, out io.Writer, args ...string) (int, error) {
	full := []string{"compose", "exec"}
	if tty {
		// Keys typed into the container's TTY (chat TUI, preflight answers) must arrive
		// as UTF-8, or Vietnamese text from a cp1252/cp1258 console breaks (#21).
		defer utf8Input()()
	} else {
		full = append(full, "-T")
	}
	full = append(full, "orchestrator", "orchestrator")
	cmd := exec.CommandContext(c.ctx, "docker", append(full, args...)...)
	if !tty && c.lease != nil {
		// Out of the terminal's process group: Ctrl-C must not kill the docker client
		// before the orchestrator has deleted the sandbox (the lease tells it to stop).
		ownGroup(cmd)
	}
	return c.run(cmd, tty, in, out)
}

// orchTask runs an orchestrator command that owns task id (run, chat, preflight,
// review) under a lease (results/.leases/<id>): `docker compose exec` neither forwards
// signals nor ends the command when this process dies, so the orchestrator stops the
// task (and frees its sandbox slot) when we write "stop" or stop renewing.
func (c *cli) orchTask(id string, tty bool, args ...string) (int, error) {
	every := envSeconds("AGENT_LEASE_INTERVAL", 5)
	if every <= 0 {
		every = 5 * time.Second
	}
	h, err := lease.Hold(lease.Path(c.results, id), every)
	if err != nil {
		fmt.Fprintf(c.stderr, "agent: warning: no lease for task %s (%v); closing this terminal will not stop it\n", id, err)
		return c.orch(tty, nil, nil, args...)
	}
	c.lease = h
	defer func() {
		c.lease = nil
		h.Release()
	}()
	return c.orch(tty, nil, nil, args...)
}

func (c *cli) orchExit(tty bool, in io.Reader, args ...string) error {
	rc, err := c.orch(tty, in, nil, args...)
	if err != nil {
		return err
	}
	return exitCode(rc)
}

// run starts cmd and waits. Under a lease the first Ctrl-C / SIGTERM / SIGHUP asks the
// orchestrator to stop the task and we keep waiting while it records the status and
// deletes the sandbox; a second one quits at once (the lease still stops the task).
// Without a lease, or with a TTY, the signal reaches the child too.
func (c *cli) run(cmd *exec.Cmd, tty bool, in io.Reader, out io.Writer) (int, error) {
	cmd.Dir = c.root
	switch {
	case tty:
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	default:
		cmd.Stdin, cmd.Stdout, cmd.Stderr = in, c.stdout, c.stderr
		if out != nil {
			cmd.Stdout = out
		}
	}
	if err := cmd.Start(); err != nil {
		if errorsIsNotFound(err) {
			return 0, fmt.Errorf("docker not found on PATH: install Docker and run the bootstrap first")
		}
		return 0, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case err := <-done:
			if err == nil {
				return 0, nil
			}
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return ee.ExitCode(), nil
			}
			return 0, err
		case s := <-c.sig:
			if c.lease != nil {
				c.lease.Stop(signalName(s))
				if !tty {
					if c.interrupted == nil {
						c.interrupted = s
						fmt.Fprintln(c.stderr, "\nagent: stopping the task and deleting its sandbox... (again to quit now)")
						continue
					}
					_ = cmd.Process.Kill()
					continue
				}
			}
			forward(cmd.Process, s) // the terminal already sent SIGINT to the group; harmless twice
			c.interrupted = s
		}
	}
}

func errorsIsNotFound(err error) bool {
	return strings.Contains(err.Error(), "executable file not found")
}
