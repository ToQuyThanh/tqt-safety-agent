package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

// Live progress (issue #14). The orchestrator folds pi's event stream into status.json:
// top-level "state" (queued | running | retrying | done | failed | error) and
// progress.line / progress.elapsed_s.

type progressView struct {
	State, Line string
	Elapsed     *float64
}

func readProgress(path string) (progressView, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return progressView{}, false
	}
	var st struct {
		Status   string `json:"status"`
		State    string `json:"state"`
		Progress struct {
			Line    string   `json:"line"`
			Elapsed *float64 `json:"elapsed_s"`
		} `json:"progress"`
	}
	if json.Unmarshal(data, &st) != nil {
		return progressView{}, false // being replaced: next poll
	}
	v := progressView{State: st.State, Line: st.Progress.Line, Elapsed: st.Progress.Elapsed}
	if v.State == "" {
		v.State = st.Status // tasks from before issue #14
	}
	return v, true
}

func final(state string) bool { return state == "done" || state == "failed" || state == "error" }

// followProgress prints a line whenever state or step changes (and every heartbeat).
// follow=false (inside `run`): stops at a final state or when ctx ends, printing nothing
// for it (run prints the result). follow=true (`status --follow`): prints the final
// line and "status: <state>" on stdout, then returns.
func followProgress(ctx context.Context, path string, follow bool, interval, beat time.Duration, out, stdout io.Writer) {
	prev, last := "", time.Time{}
	for {
		if v, ok := readProgress(path); ok {
			fin := final(v.State)
			if !fin || follow {
				key := v.State + "|" + v.Line
				if key != prev || time.Since(last) >= beat {
					el := "--:--"
					if v.Elapsed != nil {
						s := int(*v.Elapsed)
						el = fmt.Sprintf("%02d:%02d", s/60, s%60)
					}
					fmt.Fprintf(out, "[%s] %-8s %s\n", el, v.State, v.Line)
					prev, last = key, time.Now()
				}
			}
			if fin {
				if follow {
					fmt.Fprintf(stdout, "status: %s\n", v.State)
				}
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
