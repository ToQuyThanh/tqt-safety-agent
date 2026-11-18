// Package trace is where command traces ("+ openshell ...") and openshell's own output
// go: stderr by default; a CLI `run`/`preflight --format text` points it at the task's
// orchestrator.log, so the terminal shows only progress and the result.
package trace

import (
	"fmt"
	"io"
	"os"
	"sync"
)

var (
	mu  sync.Mutex
	log *os.File
)

type writer struct{}

func (writer) Write(p []byte) (int, error) {
	mu.Lock()
	defer mu.Unlock()
	if log != nil {
		return log.Write(p)
	}
	return os.Stderr.Write(p)
}

// Out is the current trace stream (safe to keep: it follows SetLog).
func Out() io.Writer { return writer{} }

// Active reports whether traces go to a log file (quiet terminal).
func Active() bool {
	mu.Lock()
	defer mu.Unlock()
	return log != nil
}

// File returns the open trace log, nil when traces go to stderr. Child processes get
// it as their stdout/stderr (a real file: no copy goroutine to wait for).
func File() *os.File {
	mu.Lock()
	defer mu.Unlock()
	return log
}

// SetLog sends traces to path (appended); "" sends them back to stderr.
func SetLog(path string) error {
	mu.Lock()
	defer mu.Unlock()
	if log != nil {
		log.Close()
		log = nil
	}
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	log = f
	return nil
}

// Printf writes one trace line.
func Printf(format string, args ...any) {
	fmt.Fprintf(Out(), format+"\n", args...)
}
