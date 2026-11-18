package progress

import (
	"fmt"
	"os"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/textutil"
)

// Now is the wall clock in seconds (status.json timestamps).
func Now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// SetStep records progress outside pi (sandbox setup, result pull), keeping earlier
// counters, plus any extra status fields.
func SetStep(taskDir, step string, fields map[string]any) (status.Status, error) {
	unlock, err := status.Lock(taskDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := status.Read(taskDir)
	if err != nil {
		return nil, err
	}
	prog := map[string]any{}
	if old, ok := st["progress"].(map[string]any); ok {
		for k, v := range old {
			prog[k] = v
		}
	}
	started := asNum(st["started"])
	if started == 0 {
		started = asNum(st["created"])
	}
	if started == 0 {
		started = Now()
	}
	prog["step"], prog["phase"], prog["tools_running"], prog["retry"] = step, "orchestrator", []string{}, nil
	prog["elapsed_s"] = textutil.Round(Now()-started, 1)
	if _, ok := prog["turns"]; ok { // counters once pi ran
		prog["line"] = Line(prog)
	} else {
		prog["line"] = textutil.Plain(step, 300)
	}
	st["progress"] = prog
	for k, v := range fields {
		st[k] = v
	}
	return st, status.Write(taskDir, st)
}

// Finish writes the final status of a run: result fields + a last progress step.
func Finish(taskDir string, result map[string]any) (status.Status, error) {
	step, _ := result["status"].(string)
	if step == "" {
		step = "error"
	}
	if e, _ := result["error"].(string); e != "" {
		step += ": " + textutil.Plain(e, 120)
	}
	fields := map[string]any{"finished": Now()}
	for k, v := range result {
		fields[k] = v
	}
	return SetStep(taskDir, step, fields)
}

// Watch tails eventsFile into status.json until stop is closed (then one last read).
// status.json is written when progress changed, else every beat (elapsed time).
func Watch(taskDir, eventsFile string, stop <-chan struct{}, started float64, poll, beat time.Duration) *Tracker {
	tracker, tail := NewTracker(), &Tail{Path: eventsFile}
	var lastWrite time.Time
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		done := false
		select {
		case <-stop:
			done = true
		case <-ticker.C:
		}
		changed := false
		for _, line := range tail.Lines(done) {
			if FeedLine(tracker, line) {
				changed = true
			}
		}
		if changed || done || time.Since(lastWrite) >= beat {
			if _, err := status.Update(taskDir, map[string]any{"state": tracker.State(),
				"progress": tracker.Snapshot(Now() - started)}); err != nil {
				fmt.Fprintf(os.Stderr, "warning: progress %s: %v\n", taskDir, err) // never kill the task over progress
			}
			lastWrite = time.Now()
		}
		if done {
			return tracker
		}
	}
}
