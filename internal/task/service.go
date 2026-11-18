// Package task runs tasks: one task = one ephemeral OpenShell sandbox running pi.
// It owns the task directory layout (results/tasks/<id>/: input = workspace before,
// work = after, changes.txt, status.json, events.jsonl, artifacts/, session/), the
// sandbox slots shared by every orchestrator process, and startup/shutdown cleanup.
package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/workspace"
)

// Service is the task runner. One per process (built by the CLI bootstrap).
type Service struct {
	Cfg    *config.Config
	Shell  *openshell.Shell
	Puller *workspace.Puller
	Pusher *workspace.Pusher

	// BeforeChanges, when set, runs right before changes.txt is written (tests).
	BeforeChanges func(taskDir string)

	mu     sync.Mutex
	active map[string]string // sandbox name -> task dir, sandboxes this process owns
}

// New wires a Service from the configuration.
func New(cfg *config.Config) *Service {
	sh := openshell.New(cfg.OpTimeout)
	return &Service{
		Cfg:    cfg,
		Shell:  sh,
		Puller: &workspace.Puller{Shell: sh, OpTimeout: cfg.OpTimeout, XferTimeout: cfg.XferTimeout},
		Pusher: &workspace.Pusher{Shell: sh, XferTimeout: cfg.XferTimeout},
		active: map[string]string{},
	}
}

// TaskDir is results/tasks/<id>.
func (s *Service) TaskDir(id string) string { return filepath.Join(s.Cfg.DataDir, "tasks", id) }

// Interrupt is the cancel cause of a task stopped by a signal. Msg, when set, is the
// error recorded instead (serve shutdown: config.Interrupted).
type Interrupt struct {
	Sig os.Signal
	Msg string
}

func (i Interrupt) Error() string {
	if i.Msg != "" {
		return i.Msg
	}
	return "interrupted (" + i.Name() + ")"
}

// Name is the signal name (SIGTERM, ...).
func (i Interrupt) Name() string {
	if s, ok := i.Sig.(syscall.Signal); ok {
		switch s {
		case syscall.SIGINT:
			return "SIGINT"
		case syscall.SIGTERM:
			return "SIGTERM"
		case syscall.SIGHUP:
			return "SIGHUP"
		}
		return "signal " + strconv.Itoa(int(s))
	}
	return fmt.Sprint(i.Sig)
}

// ExitCode is 128 + signal number, the shell convention.
func (i Interrupt) ExitCode() int {
	if s, ok := i.Sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 130
}

// interrupted returns the interrupt behind a cancelled context, if any.
func interrupted(ctx context.Context) (Interrupt, bool) {
	var i Interrupt
	if errors.As(context.Cause(ctx), &i) {
		return i, true
	}
	if ctx.Err() != nil {
		return Interrupt{Sig: syscall.SIGTERM}, true
	}
	return i, false
}

// Slot holds one of MaxParallel sandbox slots (flock'd files in DATA_DIR/.slots, shared
// with every CLI process on the same volume). onWait runs once if all are taken.
func (s *Service) Slot(ctx context.Context, onWait func()) (release func(), err error) {
	dir := filepath.Join(s.Cfg.DataDir, ".slots")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	waited := false
	for {
		for n := 0; n < s.Cfg.MaxParallel; n++ {
			f, err := os.OpenFile(filepath.Join(dir, strconv.Itoa(n)), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
			if err != nil {
				return nil, err
			}
			if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
				return func() { f.Close() }, nil // closing releases the lock
			}
			f.Close()
		}
		if !waited && onWait != nil {
			onWait()
		}
		waited = true
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(s.Cfg.SlotPoll):
		}
	}
}

// session registers the sandbox while in use; the returned func always deletes it.
func (s *Service) session(name, taskDir string) func() {
	s.mu.Lock()
	s.active[name] = taskDir
	s.mu.Unlock()
	return func() {
		s.Shell.Delete(name, 0)
		s.mu.Lock()
		delete(s.active, name)
		s.mu.Unlock()
	}
}

// Active returns a copy of the sandboxes this process owns.
func (s *Service) Active() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.active))
	for k, v := range s.active {
		out[k] = v
	}
	return out
}
