package orchcli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/preflight"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/render"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/server"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/task"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/trace"
)

type taskFlags struct {
	profile, policy, provider, model, thinking, repo, inputTar, taskID string
	format                                                             string
	noColor, verbose, live                                             bool
	resume                                                             string
}

func taskCmd(name string) *cobra.Command {
	f := &taskFlags{}
	use := name + ` "<prompt>"`
	args := cobra.ExactArgs(1)
	short := "run a task and wait for it"
	switch name {
	case "chat":
		use, args, short = `chat ["<first prompt>"]`, cobra.MaximumNArgs(1), "interactive pi TUI in a sandbox (needs a TTY)"
	case "preflight":
		short = "ask the user a few questions before `run --task-id` (needs a terminal)"
	}
	c := &cobra.Command{Use: use, Short: short, Args: args,
		RunE: func(cmd *cobra.Command, argv []string) error {
			prompt := ""
			if len(argv) > 0 {
				prompt = argv[0]
			}
			if f.format != "json" && f.format != "text" {
				return fail(2, "orchestrator: --format must be json or text")
			}
			if f.format == "text" && !f.verbose {
				_ = trace.SetLog(os.DevNull) // until the task (or preflight) dir exists
			}
			a, err := bootstrap(true)
			if err != nil {
				return err
			}
			defer a.watchLease(f.taskID)()
			switch name {
			case "preflight":
				return a.preflight(prompt, f)
			case "chat":
				return a.chat(prompt, f)
			}
			return a.run(prompt, f)
		}}
	fl := c.Flags()
	fl.StringVar(&f.profile, "profile", "", "harness profile (harness/<NAME>)")
	fl.StringVar(&f.policy, "policy", "", "sandbox policy (policies/<NAME>.yaml)")
	fl.StringVar(&f.provider, "provider", "", "LLM backend: vertex | aistudio | deepseek")
	fl.StringVar(&f.model, "model", "", "model id")
	fl.StringVar(&f.thinking, "thinking", "", "off | minimal | low | medium | high")
	fl.StringVar(&f.repo, "repo", "", "https git repo cloned into workspace/repo")
	fl.StringVar(&f.inputTar, "input-tar", "", "tar of input files: a path, or '-' for stdin (run only)")
	fl.StringVar(&f.taskID, "task-id", "", "12 hex chars; adopts input staged by `stage --task-id`")
	if name != "chat" {
		fl.StringVar(&f.format, "format", "json", "text: readable result, command traces only in the task's orchestrator.log")
		fl.BoolVar(&f.noColor, "no-color", false, "text format without ANSI colours")
		fl.BoolVar(&f.verbose, "verbose", false, "text format, but keep command traces on stderr")
	} else {
		f.format = "json"
		fl.BoolVar(&f.live, "live", false, "keep live/ snapshots of the workspace for the CLI's live sync")
		fl.StringVar(&f.resume, "resume", "", "continue the pi session of a finished chat/run")
	}
	return c
}

func (a *app) options(f *taskFlags) (config.Options, error) {
	return a.cfg.ResolveOptions(f.profile, f.policy, f.model, f.thinking, f.provider)
}

func (a *app) preflight(prompt string, f *taskFlags) error {
	err := func() error {
		opts, err := a.options(f)
		if err != nil {
			return err
		}
		if strings.TrimSpace(prompt) == "" {
			return taskerr.New("prompt is empty")
		}
		if err := task.CheckUTF8(prompt, "prompt"); err != nil { // before the sandbox and the questions
			return err
		}
		if !config.IDRE.MatchString(f.taskID) {
			return taskerr.New("preflight needs --task-id (12 lowercase hex chars)")
		}
		if !isTerminal(os.Stdin) {
			return taskerr.New("preflight needs a terminal (use `docker compose exec`, without -T)")
		}
		_, err = (&preflight.Runner{Svc: a.svc}).Ask(a.ctx, f.taskID, prompt, opts, ctxStdin(a.ctx), os.Stderr)
		return err
	}()
	var cancelled preflight.ErrCancelled
	var intr task.Interrupt
	if errors.As(err, &cancelled) || errors.As(err, &intr) {
		// Nothing runs: drop the staged workspace and the preflight with it.
		if dir := a.svc.TaskDir(f.taskID); task.IsStaged(dir) {
			os.RemoveAll(dir)
		}
		os.RemoveAll(a.svc.PreflightDir(f.taskID))
		why := "cancelled"
		if cancelled.Why != "" {
			why = cancelled.Why
		}
		fmt.Fprintf(os.Stderr, "\npreflight: %s; nothing was run\n", why)
		return exitError{code: 130}
	}
	return taskFail(err)
}

// ctxStdin reads stdin in the background, so a Ctrl-C ends a pending answer.
func ctxStdin(ctx context.Context) *ctxReader {
	r := &ctxReader{ctx: ctx, ch: make(chan readResult)}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			data := append([]byte(nil), buf[:n]...)
			select {
			case r.ch <- readResult{data, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return r
}

type readResult struct {
	data []byte
	err  error
}

type ctxReader struct {
	ctx  context.Context
	ch   chan readResult
	rest []byte
	err  error
}

func (r *ctxReader) Read(p []byte) (int, error) {
	for len(r.rest) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		select {
		case <-r.ctx.Done():
			return 0, context.Cause(r.ctx)
		case res := <-r.ch:
			r.rest, r.err = res.data, res.err
		}
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

// prepare is the common part of run and chat: options (inherited on --resume), staged
// input, the task itself.
func (a *app) prepare(cmd, prompt string, f *taskFlags) (id string, opts config.Options, resumeDir, finalPrompt string, err error) {
	given := map[string]string{"profile": f.profile, "policy": f.policy, "provider": f.provider,
		"model": f.model, "thinking": f.thinking}
	if f.resume != "" {
		var prev status.Status
		if resumeDir, prev, err = a.svc.ResumeSource(f.resume); err != nil {
			return
		}
		given = task.InheritOptions(given, prev)
	}
	if opts, err = a.cfg.ResolveOptions(given["profile"], given["policy"], given["model"], given["thinking"], given["provider"]); err != nil {
		return
	}
	if cmd == "run" && strings.TrimSpace(prompt) == "" {
		err = taskerr.New("prompt is empty")
		return
	}
	if f.taskID != "" && !config.IDRE.MatchString(f.taskID) {
		err = taskerr.New("task id must be 12 lowercase hex chars")
		return
	}
	if cmd == "chat" && !isTerminal(os.Stdin) {
		err = taskerr.New("chat needs a terminal (use `docker compose exec`, without -T)")
		return
	}
	id = f.taskID
	if id == "" {
		id = openshell.RandHex(6)
	}
	dir := a.svc.TaskDir(id)
	stagedHere := false
	switch {
	case f.inputTar != "": // straight into tasks/<id>/input/, no uploads/ copy
		if f.inputTar == "-" && cmd == "chat" {
			err = taskerr.New("chat needs the terminal on stdin; pass --input-tar <path>")
			return
		}
		r, closeIn, oerr := openInput(f.inputTar)
		if oerr != nil {
			err = oerr
			return
		}
		warnings, serr := a.svc.StageInput(id, r)
		closeIn()
		if serr != nil {
			err = serr
			return
		}
		stagedHere = true
		for _, w := range warnings {
			fmt.Fprintf(os.Stderr, "warning: %s\n", w)
		}
	case resumeDir != "" && !task.IsStaged(dir):
		if err = a.svc.StageFromDir(id, filepath.Join(resumeDir, "work")); err != nil { // continue with its files
			return
		}
		stagedHere = true
	}
	finalPrompt = prompt
	var pfDir string
	confirmed := false
	if cmd == "run" {
		var p string
		if p, pfDir, confirmed, err = preflight.Adopt(a.svc, id, prompt); err != nil {
			return
		}
		if confirmed {
			finalPrompt = p
		}
	}
	if _, err = a.svc.NewTask(finalPrompt, opts, f.repo, "", cmd, id); err != nil {
		if stagedHere {
			os.RemoveAll(dir)
		}
		return
	}
	if f.resume != "" {
		if _, err = status.Update(dir, map[string]any{"resumed_from": f.resume}); err != nil {
			return
		}
	}
	if confirmed { // kept with the task: questions, answers, original prompt
		if err = os.Rename(pfDir, filepath.Join(dir, "preflight")); err != nil {
			return
		}
		_, err = status.Update(dir, map[string]any{"preflight": true})
	}
	return
}

func (a *app) run(prompt string, f *taskFlags) error {
	id, opts, _, finalPrompt, err := a.prepare("run", prompt, f)
	if err != nil {
		return taskFail(err)
	}
	dir := a.svc.TaskDir(id)
	style := render.Style{Color: !f.noColor}
	if f.format == "text" {
		if !f.verbose {
			_ = trace.SetLog(filepath.Join(dir, "orchestrator.log"))
		}
		fmt.Fprintln(os.Stderr, render.Header(id, opts, style))
	} else {
		fmt.Fprintf(os.Stderr, "task %s: profile=%s policy=%s provider=%s model=%s\n", id, opts.Profile, opts.Policy, opts.Provider, opts.Model)
	}
	st, err := a.svc.RunTask(a.ctx, id, finalPrompt, opts, f.repo, "")
	if err != nil {
		return taskFail(err)
	}
	if f.format == "text" {
		_ = trace.SetLog("")
		fmt.Println(render.Result(st, dir, style, 15))
	} else {
		printJSON(os.Stdout, st)
	}
	if st.Str("status") != "done" {
		return exitError{code: 1}
	}
	return nil
}

func (a *app) chat(prompt string, f *taskFlags) error {
	id, opts, resumeDir, _, err := a.prepare("chat", prompt, f)
	if err != nil {
		return taskFail(err)
	}
	if f.resume != "" {
		fmt.Fprintf(os.Stderr, "resuming chat %s as %s\n", f.resume, id)
	}
	st, err := a.svc.ChatTask(a.ctx, id, opts, f.repo, prompt, f.live, resumeDir)
	if err != nil {
		return taskFail(err)
	}
	fmt.Fprintf(os.Stderr, "\nchat %s: %s - workspace: results/tasks/%s/work/ session: results/tasks/%s/session/\n",
		id, st.Str("status"), id, id)
	if st.Str("status") != "done" {
		return exitError{code: 1}
	}
	return nil
}

func serveCmd() *cobra.Command {
	return &cobra.Command{Use: "serve", Short: "HTTP API on :3000", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := bootstrap(true)
			if err != nil {
				return err
			}
			a.svc.Reconcile()
			for _, item := range a.svc.Sweep(time.Now()) {
				fmt.Fprintf(os.Stderr, "+ swept stale %s\n", item)
			}
			// Tasks run under their own context: a signal first records them as
			// interrupted ("orchestrator restarted") and deletes their sandboxes.
			taskCtx, cancelTasks := context.WithCancelCause(context.Background())
			defer cancelTasks(nil)
			srv := &server.Server{Svc: a.svc, Ctx: taskCtx}
			hs := &http.Server{Addr: "0.0.0.0:3000", Handler: srv, ReadHeaderTimeout: 30 * time.Second}
			ln, err := (&net.ListenConfig{}).Listen(a.ctx, "tcp", hs.Addr)
			if err != nil {
				return err
			}
			go a.svc.Reap(a.ctx)
			fmt.Fprintln(os.Stderr, "orchestrator listening on :3000")
			go func() { _ = hs.Serve(ln) }()
			<-a.ctx.Done()
			// Ordered shutdown: stop taking requests, interrupt tasks (they record their
			// status and delete their sandboxes), wait a bounded time, clean up the rest.
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = hs.Shutdown(shutCtx)
			cancelTasks(task.Interrupt{Msg: config.Interrupted})
			done := make(chan struct{})
			go func() { srv.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(45 * time.Second):
			}
			a.svc.StopActive()
			return nil
		}}
}

func setupCmd() *cobra.Command {
	return &cobra.Command{Use: "setup", Short: "register gateway + LLM providers (keys present in env)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := bootstrap(true)
			if err != nil {
				return err
			}
			return a.setup()
		}}
}

// setup registers every provider whose key is set in .env; skips the others.
func (a *app) setup() error {
	sh := a.svc.Shell
	run := func(capture bool, args ...string) (openshell.Result, error) {
		return openshell.Run(a.ctx, openshell.Cmd{Args: sh.Args(args...), Capture: capture})
	}
	must := func(args ...string) error {
		res, err := run(false, args...)
		if err == nil && res.Code != 0 {
			err = fmt.Errorf("command '%s' returned non-zero exit status %d", strings.Join(sh.Args(args...), " "), res.Code)
		}
		return err
	}
	if err := must("status"); err != nil {
		return err
	}
	if _, ok := a.cfg.Provider(a.cfg.DefaultProvider); !ok {
		return fail(1, "DEFAULT_PROVIDER must be one of %v", a.cfg.ProviderNames())
	}
	var registered []string
	for _, p := range a.cfg.Providers {
		profile := filepath.Join(a.cfg.ProviderDir, p.Profile+".yaml")
		if err := must("provider", "profile", "lint", "-f", profile); err != nil {
			return err
		}
		_, _ = run(true, "provider", "profile", "import", "-f", profile, "--global") // fails harmlessly when imported
		if !a.cfg.HasKey(p) {
			fmt.Fprintf(os.Stderr, "skip provider %s: %s is empty\n", p.Name, p.Env)
			continue
		}
		// Reads the key from this process env; the value never leaves the gateway.
		existing, err := run(true, "provider", "get", p.OpenShell)
		if err != nil {
			return err
		}
		if existing.Code != 0 {
			err = must("provider", "create", "--name", p.OpenShell, "--type", p.Profile, "--credential", p.Env)
		} else { // keep the gateway in sync when the key in .env changes
			err = must("provider", "update", p.OpenShell, "--credential", p.Env)
		}
		if err != nil {
			return err
		}
		registered = append(registered, p.Name)
	}
	if len(registered) == 0 {
		return fail(1, "no LLM key set; fill GOOGLE_CLOUD_API_KEY (Vertex), GEMINI_API_KEY or DEEPSEEK_API_KEY in .env")
	}
	found := false
	for _, r := range registered {
		found = found || r == a.cfg.DefaultProvider
	}
	if !found {
		fmt.Fprintf(os.Stderr, "warning: DEFAULT_PROVIDER=%s has no key; tasks must pass --provider %s\n", a.cfg.DefaultProvider, registered[0])
	}
	return nil
}

func healthCmd() *cobra.Command {
	return &cobra.Command{Use: "healthcheck", Short: "exit 0 when the local API answers /health", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:3000/health", nil)
			if err != nil {
				return err
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return fail(1, "unhealthy: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fail(1, "unhealthy: HTTP %d", resp.StatusCode)
			}
			return nil
		}}
}
