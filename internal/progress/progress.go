// Package progress folds pi's JSON event stream (events.jsonl) into status.json while a
// run is under way: `state` (queued / running / retrying / done / failed / error) and
// `progress` (current step, running tools, turn count, elapsed time, tokens).
// `status` keeps its old vocabulary: a retry is `status: running` + `state: retrying`,
// so existing pollers keep working. Event names are pi 1.5.2's: `agent_end` only closes
// one low-level run (a retry can follow); `agent_settled` is the final signal.
package progress

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/textutil"
)

// Events are the event types that change progress; others (message_update,
// tool_execution_update: by far the most and the largest lines) are skipped unparsed.
var Events = map[string]bool{
	"agent_start": true, "agent_end": true, "agent_settled": true, "turn_start": true, "turn_end": true,
	"message_start": true, "message_end": true, "tool_execution_start": true, "tool_execution_end": true,
	"auto_retry_start": true, "auto_retry_end": true, "compaction_start": true, "compaction_end": true,
}

var eventTypeRE = regexp.MustCompile(`"type"\s*:\s*"([a-z_]+)"`)

// Tracker folds events into progress. Pure (no I/O).
type Tracker struct {
	step, phase                  string // phase: starting | model | tool | retrying | compacting | settled
	turns, toolCalls, toolErrors int
	tools                        map[string]string // toolCallId -> toolName, still running
	retries                      int
	retry                        map[string]any
	tokIn, tokOut, cost          float64
	lastError                    *string
	settled, aborted             bool
}

// NewTracker starts before pi does.
func NewTracker() *Tracker {
	return &Tracker{step: "starting pi", phase: "starting", tools: map[string]string{}}
}

// State is the top-level `state` while pi runs.
func (t *Tracker) State() string {
	if t.phase == "retrying" {
		return "retrying"
	}
	return "running"
}

func (t *Tracker) turn(what string) string {
	if t.turns > 0 {
		return fmt.Sprintf("turn %d: %s", t.turns, what)
	}
	return what
}

func (t *Tracker) runningTools() []string {
	set := map[string]bool{}
	for _, n := range t.tools {
		set[n] = true
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (t *Tracker) afterTools() {
	if len(t.tools) > 0 {
		t.phase, t.step = "tool", t.turn("running "+strings.Join(t.runningTools(), ", "))
	} else {
		t.phase, t.step = "model", t.turn("waiting for model")
	}
}

func str(v any) string { s, _ := v.(string); return s }

func num(v any) float64 { f, _ := v.(float64); return f }

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }

func plainOr(v any, def string, limit int) string {
	s := str(v)
	if s == "" {
		s = def
	}
	return textutil.Plain(s, limit)
}

// Feed folds one decoded event; true when the progress changed.
func (t *Tracker) Feed(ev map[string]any) bool {
	if ev == nil {
		return false
	}
	before := t.key()
	typ := str(ev["type"])
	retrying := t.phase == "retrying" && t.retry != nil
	switch {
	case (typ == "agent_start" || typ == "turn_start") && retrying:
		// pi re-runs the failed turn after auto_retry_start: same turn, still retrying.
		t.step = fmt.Sprintf("retry %s/%s: waiting for model", textutil.Str(t.retry["attempt"]), textutil.Str(t.retry["max_attempts"]))
	case typ == "agent_start":
		t.settled = false
		t.phase, t.step = "model", t.turn("waiting for model")
	case typ == "turn_start":
		t.turns++
		t.tools = map[string]string{}
		t.phase, t.step = "model", t.turn("waiting for model")
	case typ == "message_start":
		if str(obj(ev["message"])["role"]) == "assistant" {
			if retrying { // the retried call is under way
				t.step = fmt.Sprintf("retry %s/%s: model responding", textutil.Str(t.retry["attempt"]), textutil.Str(t.retry["max_attempts"]))
			} else {
				t.phase, t.step = "model", t.turn("model responding")
			}
		}
	case typ == "message_end":
		msg := obj(ev["message"])
		if str(msg["role"]) == "assistant" {
			u := obj(msg["usage"])
			t.tokIn += num(u["input"])
			t.tokOut += num(u["output"])
			t.cost += num(obj(u["cost"])["total"])
			switch str(msg["stopReason"]) {
			case "error":
				e := plainOr(msg["errorMessage"], "LLM error", 300)
				t.lastError = &e
			case "aborted":
			default:
				t.lastError = nil
			}
		}
	case typ == "tool_execution_start":
		t.toolCalls++
		t.tools[textutil.Str(ev["toolCallId"])] = plainOr(ev["toolName"], "tool", 40)
		t.afterTools()
	case typ == "tool_execution_end":
		delete(t.tools, textutil.Str(ev["toolCallId"]))
		if b, _ := ev["isError"].(bool); b {
			t.toolErrors++
		}
		t.afterTools()
	case typ == "turn_end":
		t.tools = map[string]string{}
		if t.phase != "retrying" {
			t.phase, t.step = "model", t.turn("turn finished")
		}
	case typ == "auto_retry_start":
		t.retries++
		t.retry = map[string]any{"attempt": ev["attempt"], "max_attempts": ev["maxAttempts"],
			"delay_ms": ev["delayMs"], "error": textutil.Plain(str(ev["errorMessage"]), 300)}
		wait := ""
		if d, ok := ev["delayMs"].(float64); ok {
			wait = fmt.Sprintf(" in %.0fs", d/1000)
		}
		t.phase = "retrying"
		t.step = fmt.Sprintf("retrying (%s/%s)%s: %s", textutil.Str(ev["attempt"]), textutil.Str(ev["maxAttempts"]),
			wait, plainOr(ev["errorMessage"], "LLM error", 100))
	case typ == "auto_retry_end":
		t.retry = nil
		if b, _ := ev["success"].(bool); b {
			t.afterTools()
		} else {
			last := "retry failed"
			if t.lastError != nil && *t.lastError != "" {
				last = *t.lastError
			}
			e := plainOr(ev["finalError"], last, 300)
			t.lastError = &e
			t.phase, t.step = "model", "retries exhausted: "+textutil.Plain(e, 100)
		}
	case typ == "compaction_start":
		t.phase, t.step = "compacting", fmt.Sprintf("compacting context (%s)", plainOr(ev["reason"], "?", 20))
	case typ == "compaction_end":
		t.afterTools()
	case typ == "agent_end":
		// Not final: pi may still retry, recover from an overflow or run queued work.
		if b, _ := ev["willRetry"].(bool); !b && t.phase != "retrying" {
			t.phase, t.step = "model", "finishing"
		}
	case typ == "agent_settled":
		t.aborted, _ = ev["aborted"].(bool)
		t.settled = true
		t.tools = map[string]string{}
		t.retry = nil
		t.phase, t.step = "settled", "agent finished"
		if t.aborted {
			t.step = "aborted"
		}
	default:
		return false
	}
	return t.key() != before
}

func (t *Tracker) key() string {
	b, _ := json.Marshal(t.Snapshot(0))
	return string(b)
}

// Snapshot renders the progress (merged into status.json as `progress`).
func (t *Tracker) Snapshot(elapsed float64) map[string]any {
	var retry, lastErr any
	if t.retry != nil {
		retry = t.retry
	}
	if t.lastError != nil {
		lastErr = *t.lastError
	}
	prog := map[string]any{"step": t.step, "phase": t.phase, "tools_running": t.runningTools(),
		"turns": t.turns, "tool_calls": t.toolCalls, "tool_errors": t.toolErrors,
		"retries": t.retries, "retry": retry,
		"tokens": map[string]any{"input": t.tokIn, "output": t.tokOut, "cost": textutil.Round(t.cost, 6),
			"total": t.tokIn + t.tokOut},
		"last_error": lastErr, "settled": t.settled, "aborted": t.aborted,
		"elapsed_s": textutil.Round(elapsed, 1)}
	prog["line"] = Line(prog)
	return prog
}

func asNum(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	}
	return 0
}

// Line is the one-line summary (progress.line) shown by the CLI.
func Line(prog map[string]any) string {
	tok := obj(prog["tokens"])
	line := fmt.Sprintf("%s | turns %s, tool calls %s, tokens %s in / %s out", str(prog["step"]),
		textutil.Num(asNum(prog["turns"])), textutil.Num(asNum(prog["tool_calls"])),
		textutil.Tokens(asNum(tok["input"])), textutil.Tokens(asNum(tok["output"])))
	if r := asNum(prog["retries"]); r != 0 {
		line += ", retries " + textutil.Num(r)
	}
	return textutil.Plain(line, 300)
}

// FeedLine parses one events.jsonl line only if its type matters for progress.
func FeedLine(t *Tracker, line []byte) bool {
	head := line
	if len(head) > 200 {
		head = head[:200] // pi writes "type" first
	}
	m := eventTypeRE.FindSubmatch(head)
	if m == nil || !Events[string(m[1])] {
		return false
	}
	var ev map[string]any
	if json.Unmarshal(line, &ev) != nil {
		return false
	}
	return t.Feed(ev)
}

// Tail reads the complete lines appended to a file since the last call.
type Tail struct {
	Path string
	pos  int64
	rest []byte
}

// Lines returns the new complete lines (final: also a last unterminated one).
func (t *Tail) Lines(final bool) [][]byte {
	f, err := os.Open(t.Path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(t.pos, io.SeekStart); err != nil {
		return nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	t.pos += int64(len(data))
	parts := bytes.Split(append(t.rest, data...), []byte("\n"))
	if final {
		t.rest = nil
	} else {
		t.rest = append([]byte(nil), parts[len(parts)-1]...)
		parts = parts[:len(parts)-1]
	}
	var out [][]byte
	for _, p := range parts {
		if len(bytes.TrimSpace(p)) > 0 {
			out = append(out, p)
		}
	}
	return out
}
