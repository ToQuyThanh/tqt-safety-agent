package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

type runOpts struct {
	workspace, resume  string
	inputs, inputNames []string
	pass               []string
	sync, allFiles     bool
	ask, json          bool
}

func (c *cli) parseRun(cmd string, args []string) (*runOpts, error) {
	o := &runOpts{sync: true, ask: true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		next := func() string {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		switch a {
		case "--workspace":
			d := next()
			if d == "" || !isDir(d) {
				return nil, usageError("--workspace needs an existing directory")
			}
			abs, err := filepath.Abs(d)
			if err != nil {
				return nil, err
			}
			o.workspace = abs
			i++
		case "--input":
			p := next()
			if p == "" || !lexists(p) {
				return nil, usageError(fmt.Sprintf("--input: '%s' does not exist", p))
			}
			o.inputs = append(o.inputs, p)
			abs, _ := filepath.Abs(p)
			o.inputNames = append(o.inputNames, filepath.Base(abs))
			i++
		case "--no-sync":
			o.sync = false
		case "--all-files":
			o.allFiles = true
		case "--yes", "-y":
			o.ask = false
		case "--json":
			o.json = cmd == "run"
		case "--resume":
			r := next()
			if r == "" || !idRE.MatchString(r) {
				return nil, usageError("--resume needs a task id")
			}
			o.resume = r
			o.pass = append(o.pass, a, r)
			i++
		default:
			o.pass = append(o.pass, a)
		}
	}
	return o, nil
}

func (c *cli) runOrChat(cmd string, args []string) error {
	o, err := c.parseRun(cmd, args)
	if err != nil {
		return err
	}
	// --resume X without --workspace: reuse the folder X ran against, if it still exists.
	if o.resume != "" && o.workspace == "" {
		if data, err := os.ReadFile(filepath.Join(c.results, "tasks", o.resume, "workspace.path")); err == nil {
			prev := strings.TrimRight(strings.SplitN(string(data), "\n", 2)[0], "\r")
			if prev != "" && isDir(prev) {
				o.workspace, _ = filepath.Abs(prev)
				fmt.Fprintf(c.stderr, "resuming %s with --workspace %s\n", o.resume, o.workspace)
			} else {
				fmt.Fprintf(c.stderr, "agent: %s ran against '%s', which no longer exists; resuming without --workspace\n", o.resume, prev)
			}
		}
	}
	// An --input lands at the workspace top level under its basename and is never synced
	// back, so a clash would hide the agent's edits to that workspace entry: refuse it.
	for i, n := range o.inputNames {
		if o.workspace != "" && lexists(filepath.Join(o.workspace, n)) {
			return usageError(fmt.Sprintf("--input '%s' clashes with '%s' (top level of --workspace); rename or move the input",
				n, filepath.Join(o.workspace, n)))
		}
		for _, m := range o.inputNames[:i] {
			if m == n {
				return usageError(fmt.Sprintf("two --input paths share the name '%s'", n))
			}
		}
	}
	id := newID()
	pass := append(o.pass, "--task-id", id)
	tdir := filepath.Join(c.results, "tasks", id)
	// chat --workspace with sync on: changes reach the workspace while chatting (live
	// sync) instead of once at the end.
	live := cmd == "chat" && o.workspace != "" && o.sync
	if live {
		pass = append(pass, "--live")
	}
	stamp0 := FileStamp("") // before the upload: your edits from now on are sent to the agent
	if o.workspace != "" || len(o.inputs) > 0 {
		if err := c.stage(id, o); err != nil {
			return err
		}
	}
	var ls *LiveSync
	logPath := filepath.Join(tdir, "live-sync.log")
	if live {
		logf, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		defer logf.Close()
		ls = &LiveSync{TaskDir: tdir, Dir: o.workspace, ID: id, Skip: o.inputNames, AllFiles: o.allFiles,
			Stamp0: stamp0, Interval: envSeconds("AGENT_LIVE_INTERVAL", 2), Push: envOr("AGENT_LIVE_PUSH", "1") == "1",
			Log: logf}
		ls.Start()
	}
	rc := 0
	if cmd == "chat" {
		rc, err = c.orchTask(id, true, append([]string{"chat"}, pass...)...)
	} else {
		rc, err = c.runTask(id, o, pass)
	}
	if err != nil {
		if ls != nil {
			ls.Stop(c.stderr, logPath)
		}
		return err
	}
	if c.interrupted != nil {
		if ls != nil {
			ls.Stop(c.stderr, logPath)
		}
		return exitCode(signalExit(c.interrupted))
	}
	src := 0
	switch {
	case live:
		fmt.Fprintln(c.stderr)
		fmt.Fprintf(c.stderr, "chat ended; applying the last changes to %s ...\n", o.workspace)
		src = ls.Finish(envSeconds("AGENT_LIVE_DRAIN", 60), c.stderr, logPath)
	case o.workspace != "" && o.sync:
		fmt.Fprintln(c.stderr)
		src = SyncBack(c.results, id, o.workspace, o.inputNames, c.stderr).Code()
	}
	if rc != 0 {
		return exitCode(rc)
	}
	return exitCode(src)
}

// stage streams one tar into tasks/<id>/input via `orchestrator stage` (no copy on
// disk): workspace contents at the root, each --input under its basename. In a git work
// tree only non-ignored files go (build output, caches stay home).
func (c *cli) stage(id string, o *runOpts) error {
	var list []string
	if o.workspace != "" && !o.allFiles {
		list = gitListed(o.workspace)
		if len(list) > 0 {
			fmt.Fprintf(c.stderr, "workspace is in a git repo: uploading %d non-ignored files (--all-files for everything)\n", len(list))
		} else {
			list = nil
		}
	}
	pr, pw := io.Pipe()
	var werr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		werr = writeUpload(pw, o.workspace, list, o.inputs)
		pw.CloseWithError(werr)
	}()
	rc, err := c.orch(false, pr, nil, "stage", "--task-id", id, "--input-tar", "-")
	pr.CloseWithError(io.ErrClosedPipe) // a failed stage must not leave the packer blocked
	wg.Wait()
	if err == nil && rc == 0 && werr != nil && !errors.Is(werr, io.ErrClosedPipe) {
		err = werr
	}
	if err != nil {
		return err
	}
	if rc != 0 {
		fmt.Fprintf(c.stderr, "agent: staging the workspace failed (exit %d)\n", rc)
		return exitCode(rc)
	}
	// Remembered for `--resume <id>` (the default --workspace of a resumed chat).
	if o.workspace != "" {
		if err := os.WriteFile(filepath.Join(c.results, "tasks", id, "workspace.path"), []byte(o.workspace+"\n"), 0o644); err != nil {
			fmt.Fprintf(c.stderr, "agent: could not write results/tasks/%s/workspace.path (--resume will need --workspace)\n", id)
		}
	}
	return nil
}

// runTask: preflight questions before the run (on a terminal), none during it; progress
// lines on stderr while it runs; readable output on a terminal, JSON otherwise.
func (c *cli) runTask(id string, o *runOpts, pass []string) (int, error) {
	var fmtArgs []string
	if !o.json && isTerminal(os.Stdout) {
		fmtArgs = []string{"--format", "text"}
		if os.Getenv("NO_COLOR") != "" || !colorOK() {
			fmtArgs = append(fmtArgs, "--no-color")
		}
		if os.Getenv("AGENT_VERBOSE") == "1" {
			fmtArgs = append(fmtArgs, "--verbose")
		}
	}
	if o.ask && os.Getenv("AGENT_PREFLIGHT") != "0" && isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		rc, err := c.orchTask(id, true, append(append([]string{"preflight"}, pass...), fmtArgs...)...)
		if err != nil || rc != 0 || c.interrupted != nil {
			return rc, err
		}
	}
	ctx, stop := context.WithCancel(c.ctx)
	var wg sync.WaitGroup
	if os.Getenv("AGENT_PROGRESS") != "0" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			followProgress(ctx, filepath.Join(c.results, "tasks", id, "status.json"), false,
				envSeconds("AGENT_PROGRESS_INTERVAL", 1), envSeconds("AGENT_PROGRESS_HEARTBEAT", 30), c.stderr, c.stdout)
		}()
	}
	rc, err := c.orchTask(id, false, append(append([]string{"run"}, pass...), fmtArgs...)...)
	stop()
	wg.Wait()
	return rc, err
}

// liveSyncOnly is `_live-sync <id> <dir> [skip...]` (tests): the live loop in the
// foreground until live/DONE is applied.
func (c *cli) liveSyncOnly(id, dir string, skip []string) error {
	tdir := filepath.Join(c.syncResults(), "tasks", id)
	abs, _ := filepath.Abs(dir)
	logPath := filepath.Join(tdir, "live-sync.log")
	logf, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer logf.Close()
	ls := &LiveSync{TaskDir: tdir, Dir: abs, ID: id, Skip: skip, AllFiles: os.Getenv("AGENT_ALL_FILES") == "1",
		Stamp0: FileStamp(""), Interval: envSeconds("AGENT_LIVE_INTERVAL", 2), Push: envOr("AGENT_LIVE_PUSH", "1") == "1", Log: logf}
	ls.Start()
	code := ls.Finish(envSeconds("AGENT_LIVE_DRAIN", 60), c.stderr, logPath)
	return exitCode(code)
}

func signalExit(s os.Signal) int {
	switch s {
	case syscall.SIGTERM:
		return 143
	case syscall.SIGHUP:
		return 129
	}
	return 130
}

// signalName is the name written into the lease ("stop SIGINT").
func signalName(s os.Signal) string {
	switch s {
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGHUP:
		return "SIGHUP"
	}
	return "SIGINT"
}
