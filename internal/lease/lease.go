// Package lease ties an orchestrator task to the host CLI that started it.
//
// `docker compose exec` neither forwards signals into the container nor kills the
// exec'd process when the client dies (Ctrl-C, closed terminal, kill -9): the task kept
// running, holding its sandbox and slot. So the CLI holds a lease file,
// results/.leases/<id>, rewritten every renew interval; the orchestrator watches it and
// cancels the task when the CLI asks it to stop ("stop <SIGNAL>") or stops renewing.
//
// Only the file's content is compared, against the watcher's own ticks: no clock is
// shared between the host and the container. Used on both sides (the CLI also runs on
// Windows and macOS), so it depends on nothing platform-specific.
package lease

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Dir is the lease directory under the data dir (results/ on the host, /data inside).
const Dir = ".leases"

// Path is the lease file of task id.
func Path(dataDir, id string) string { return filepath.Join(dataDir, Dir, id) }

// Holder renews a lease until Stop or Release.
type Holder struct {
	path    string
	mu      sync.Mutex
	n       int
	done    bool
	stopped bool
	quit    chan struct{}
	wg      sync.WaitGroup
}

// Hold creates the lease file and renews it every interval in the background.
func Hold(path string, interval time.Duration) (*Holder, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	h := &Holder{path: path, quit: make(chan struct{})}
	if err := h.write("alive 0\n"); err != nil {
		return nil, err
	}
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-h.quit:
				return
			case <-t.C:
				h.mu.Lock()
				if !h.done {
					h.n++
					_ = h.write(fmt.Sprintf("alive %d\n", h.n)) // a missed renewal is retried next tick
				}
				h.mu.Unlock()
			}
		}
	}()
	return h, nil
}

// write rewrites the file in place (no rename: Windows refuses to replace a file another
// process has open). A reader may see it half written; that only counts as a renewal.
func (h *Holder) write(content string) error {
	return os.WriteFile(h.path, []byte(content), 0o644)
}

// Stop asks the orchestrator to interrupt the task with signal name sig (SIGINT, ...)
// and stops renewing. Safe to call more than once.
func (h *Holder) Stop(sig string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.done, h.stopped = true, true
	_ = h.write("stop " + sig + "\n")
}

// Release stops renewing and removes the lease (the orchestrator command has ended).
// A stopped lease is left in place: the docker client may have died before the
// orchestrator read "stop" (it removes the file itself when its command ends).
func (h *Holder) Release() {
	h.mu.Lock()
	h.done = true
	stopped := h.stopped
	h.mu.Unlock()
	close(h.quit)
	h.wg.Wait()
	if !stopped {
		os.Remove(h.path)
	}
}

// Lost is why a watched lease ended.
type Lost struct {
	Sig string // signal name the CLI received, "" when it stopped renewing
	Msg string // set when Sig is empty
}

// Watch polls the lease until ctx ends (ok false) or the lease is lost: the CLI wrote
// "stop <SIG>", or the content did not change for at least timeout and timeout/poll
// polls (counting polls too means a clock jump after a suspend cannot fire it alone).
// A missing or unreadable file counts as no renewal.
func Watch(ctx context.Context, path string, poll, timeout time.Duration) (Lost, bool) {
	t := time.NewTicker(poll)
	defer t.Stop()
	need := max(1, int(timeout/poll))
	last, _ := os.ReadFile(path)
	since, polls := time.Now(), 0
	for {
		select {
		case <-ctx.Done():
			return Lost{}, false
		case <-t.C:
		}
		data, err := os.ReadFile(path)
		if err == nil {
			s := strings.TrimSpace(string(data))
			if sig, ok := strings.CutPrefix(s, "stop "); ok {
				return Lost{Sig: strings.TrimSpace(sig)}, true
			}
			if string(data) != string(last) {
				last, since, polls = data, time.Now(), 0
				continue
			}
		}
		polls++
		if polls >= need && time.Since(since) >= timeout {
			return Lost{Msg: fmt.Sprintf("interrupted (the agent CLI went away: no heartbeat for %ds)",
				int(timeout.Seconds()))}, true
		}
	}
}
