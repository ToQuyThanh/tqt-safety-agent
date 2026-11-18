// Package orchcli is the orchestrator's command line (run inside the orchestrator
// container, usually through the agent CLI's `docker compose exec`):
//
//	orchestrator serve        HTTP API on :3000
//	orchestrator setup        register gateway + LLM providers (keys present in env)
//	orchestrator config       print available profiles / policies / providers / models
//	orchestrator run "<prompt>" [--profile P] [--policy P] [--provider P] [--model M]
//	             [--thinking L] [--repo URL] [--input-tar -|FILE] [--task-id ID]
//	             [--format json|text] [--no-color] [--verbose]
//	orchestrator chat ["<first prompt>"] [same options; --input-tar FILE] [--live]
//	             [--resume TASK-ID]   interactive pi TUI in a sandbox (needs a TTY)
//	orchestrator preflight "<prompt>" --task-id ID   questions before `run --task-id`
//	orchestrator stage --task-id ID --input-tar -|FILE
//	             extract a tar straight into tasks/<ID>/input/ for a later run/chat
//	orchestrator review <task-id> [--policy P] [--provider P] [--model M] [--thinking L]
//	orchestrator healthcheck  exit 0 when the local API answers /health
package orchcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/jsonx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/lease"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/task"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
)

// exitError carries an exit code (and an optional message for stderr) up to Execute.
type exitError struct {
	code int
	msg  string
}

func (e exitError) Error() string { return e.msg }

func fail(code int, format string, args ...any) error {
	return exitError{code: code, msg: fmt.Sprintf(format, args...)}
}

// taskFail turns a task error into "error: ..." (exit 1); anything else passes through.
func taskFail(err error) error {
	if err == nil {
		return nil
	}
	var ex exitError
	if errors.As(err, &ex) {
		return err
	}
	var intr task.Interrupt
	if errors.As(err, &intr) {
		return exitError{code: intr.ExitCode()}
	}
	if taskerr.Is(err) {
		return fail(1, "error: %s", err.Error())
	}
	return err
}

// app is everything a command needs; built once by bootstrap (one path for every mode).
type app struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	cfg    *config.Config
	svc    *task.Service
}

func bootstrap(gateway bool) (*app, error) {
	cfg, err := config.Load(nil)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	go func() {
		sig := <-sigs
		// Unwinds every running step: status is recorded, sandboxes are deleted.
		cancel(task.Interrupt{Sig: sig})
		<-sigs // a second signal: give up on cleanup
		os.Exit(128 + int(sig.(syscall.Signal)))
	}()
	a := &app{ctx: ctx, cancel: cancel, cfg: cfg, svc: task.New(cfg)}
	if gateway { // CLI registration is cheap and idempotent; not persisted
		a.svc.Shell.EnsureGateway(ctx, cfg.GatewayURL)
	}
	return a, nil
}

// watchLease interrupts this command's task when the agent CLI that started it holds a
// lease (results/.leases/<id>) and stops it or stops renewing it: `docker compose exec`
// never tells us the client is gone, so the sandbox and its slot would stay taken.
// Without a lease file (HTTP API, direct `docker compose exec`) nothing is watched.
// The returned func ends the watch and removes the lease.
func (a *app) watchLease(id string) func() {
	if id == "" {
		return func() {}
	}
	p := lease.Path(a.cfg.DataDir, id)
	if _, err := os.Stat(p); err != nil {
		return func() {}
	}
	ctx, stop := context.WithCancel(a.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		lost, ok := lease.Watch(ctx, p, a.cfg.LeasePoll, a.cfg.ClientLease)
		if !ok {
			return
		}
		intr := task.Interrupt{Msg: lost.Msg}
		if lost.Sig != "" {
			intr = task.Interrupt{Sig: signalByName(lost.Sig)}
		}
		// Same unwinding as a signal: status recorded, sandbox deleted, slot freed.
		a.cancel(intr)
	}()
	return func() {
		stop()
		<-done
		os.Remove(p)
	}
}

// signalByName maps the signal name the CLI wrote into its lease.
func signalByName(name string) os.Signal {
	switch name {
	case "SIGINT":
		return syscall.SIGINT
	case "SIGHUP":
		return syscall.SIGHUP
	}
	return syscall.SIGTERM
}

// stdinTTY reports whether stdin is a terminal (Run's assumeTTY overrides it in tests).
var stdinTTY = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

func isTerminal(f *os.File) bool {
	if f == os.Stdin {
		return stdinTTY()
	}
	return term.IsTerminal(int(f.Fd()))
}

func printJSON(w io.Writer, v any) {
	fmt.Fprintln(w, jsonx.MustIndent(v))
}

// Execute runs the command line and returns the process exit code.
func Execute() int { return Run(os.Args[1:], false) }

// Run executes one command line in-process; assumeTTY treats stdin as a terminal.
func Run(args []string, assumeTTY bool) int {
	if assumeTTY {
		saved := stdinTTY
		stdinTTY = func() bool { return true }
		defer func() { stdinTTY = saved }()
	}
	root := &cobra.Command{Use: "orchestrator", SilenceUsage: true, SilenceErrors: true}
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddCommand(serveCmd(), setupCmd(), configCmd(), stageCmd(), reviewCmd(), healthCmd())
	for _, name := range []string{"run", "chat", "preflight"} {
		root.AddCommand(taskCmd(name))
	}
	root.SetArgs(args)
	err := root.Execute()
	if err == nil {
		return 0
	}
	var ex exitError
	if errors.As(err, &ex) {
		if ex.msg != "" {
			fmt.Fprintln(os.Stderr, ex.msg)
		}
		return ex.code
	}
	if strings.HasPrefix(err.Error(), "unknown") || strings.Contains(err.Error(), "flag") ||
		strings.Contains(err.Error(), "arg") {
		fmt.Fprintf(os.Stderr, "orchestrator: %v\n", err)
		return 2
	}
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	return 1
}

func configCmd() *cobra.Command {
	return &cobra.Command{Use: "config", Short: "print profiles, policies, providers, models", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := bootstrap(true)
			if err != nil {
				return err
			}
			c, err := a.cfg.Summary()
			if err != nil {
				return err
			}
			printJSON(os.Stdout, c)
			return nil
		}}
}

func stageCmd() *cobra.Command {
	var id, input string
	c := &cobra.Command{Use: "stage", Short: "extract a tar into tasks/<id>/input/ for a later run/chat --task-id",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := bootstrap(false) // local only: no gateway needed
			if err != nil {
				return err
			}
			r, closeIn, err := openInput(input)
			if err != nil {
				return taskFail(err)
			}
			defer closeIn()
			warnings, err := a.svc.StageInput(id, r)
			if err != nil {
				return taskFail(err)
			}
			for _, w := range warnings {
				fmt.Fprintf(os.Stderr, "warning: %s\n", w)
			}
			return nil
		}}
	c.Flags().StringVar(&id, "task-id", "", "12 hex chars")
	c.Flags().StringVar(&input, "input-tar", "", "a path, or '-' for stdin")
	_ = c.MarkFlagRequired("task-id")
	_ = c.MarkFlagRequired("input-tar")
	return c
}

func openInput(p string) (io.Reader, func(), error) {
	if p == "-" {
		return os.Stdin, func() {}, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, taskerr.New("cannot read %s: %v", p, err)
	}
	return f, func() { f.Close() }, nil
}

func reviewCmd() *cobra.Command {
	var o struct{ profile, policy, provider, model, thinking, id string }
	c := &cobra.Command{Use: "review <task-id>", Short: "re-validate a finished task in a new sandbox",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := bootstrap(true)
			if err != nil {
				return err
			}
			defer a.watchLease(o.id)()
			opts, err := a.cfg.ResolveOptions(o.profile, o.policy, o.model, o.thinking, o.provider)
			if err != nil {
				return taskFail(err)
			}
			id, material, prompt, err := a.svc.NewReview(args[0], opts, o.id)
			if err != nil {
				return taskFail(err)
			}
			fmt.Fprintf(os.Stderr, "review %s of task %s: profile=%s policy=%s provider=%s model=%s\n",
				id, args[0], opts.Profile, opts.Policy, opts.Provider, opts.Model)
			st, err := a.svc.RunTask(a.ctx, id, prompt, opts, "", material)
			if err != nil {
				return taskFail(err)
			}
			printJSON(os.Stdout, st)
			if st.Str("status") == "done" && st.Str("verdict") == "PASS" {
				return nil
			}
			return exitError{code: 1}
		}}
	cfgDefaults, _ := config.Load(nil)
	reviewProfile := "review"
	if cfgDefaults != nil {
		reviewProfile = cfgDefaults.ReviewProfile
	}
	c.Flags().StringVar(&o.profile, "profile", reviewProfile, "harness profile")
	c.Flags().StringVar(&o.policy, "policy", "", "sandbox policy")
	c.Flags().StringVar(&o.provider, "provider", "", "LLM backend")
	c.Flags().StringVar(&o.model, "model", "", "model id")
	c.Flags().StringVar(&o.thinking, "thinking", "", "thinking level")
	c.Flags().StringVar(&o.id, "task-id", "", "12 hex chars for the review task")
	return c
}
