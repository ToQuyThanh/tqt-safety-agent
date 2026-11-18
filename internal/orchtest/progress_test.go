package orchtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/progress"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/server"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/task"
)

func ev(reason, text, errMsg string) string {
	content := []any{}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	msg := map[string]any{"role": "assistant", "stopReason": reason, "content": content,
		"usage": map[string]any{"input": 10, "output": 5, "cost": map[string]any{"total": 0.5}}}
	if errMsg != "" {
		msg["errorMessage"] = errMsg
	}
	return jsonOf(map[string]any{"type": "message_end", "message": msg}) + "\n"
}

func (e *env) events(lines ...string) string {
	f := filepath.Join(e.tmp, "events.jsonl")
	write(e.t, f, strings.Join(lines, ""))
	return f
}

func TestH2ErrorThenRetrySuccessIsNotAnError(t *testing.T) {
	e := setup(t)
	text, err, usage := task.ParseEvents(e.events(ev("error", "", "429 RESOURCE_EXHAUSTED"), ev("stop", "final answer", "")))
	eq(t, text+"|"+err, "final answer|")
	eq(t, jsonOf(usage), `{"cost":1,"input":20,"output":10}`)
}

func TestH2SuccessThenErrorKeepsError(t *testing.T) {
	e := setup(t)
	_, err, _ := task.ParseEvents(e.events(ev("stop", "partial", ""), ev("error", "", "429 quota")))
	eq(t, err, "429 quota")
}

func TestH6FinalLengthIsFailureUnlessSuperseded(t *testing.T) {
	e := setup(t)
	_, err, _ := task.ParseEvents(e.events(ev("stop", "a", ""), ev("length", "cut off", "")))
	eq(t, err, task.TruncatedError)
	_, err, _ = task.ParseEvents(e.events(ev("length", "cut off", ""), ev("stop", "done", "")))
	eq(t, err, "")
}

func TestH6RunTaskMarksTruncatedAnswerFailed(t *testing.T) {
	e := setup(t)
	line := strings.ReplaceAll(strings.TrimSpace(ev("length", "cut", "")), "'", `'\''`)
	t.Setenv("FAKE_PI_SCRIPT", fmt.Sprintf(`printf '%%s\n' '%s'`, line))
	opts := e.opts("")
	id := e.newTask("x", opts, "", "")
	st := e.run(id, "x", opts) // fake pi then emits its own "stop": superseded
	eq(t, st.Str("status"), "done", st)
	t.Setenv("FAKE_PI_SCRIPT", fmt.Sprintf(`printf '%%s\n' '%s'; exec >/dev/null`, line)) // drop the later "stop"
	id = e.newTask("x", opts, "", "")
	st = e.run(id, "x", opts)
	eq(t, st.Str("status")+"|"+st.Str("error"), "failed|"+task.TruncatedError)
}

func TestH5StreamsLargeFileAndSkipsOtherEvents(t *testing.T) {
	e := setup(t)
	big := jsonOf(map[string]any{"type": "tool_execution_update", "details": strings.Repeat("x", 200_000)}) + "\n"
	lines := []string{}
	for i := 0; i < 200; i++ {
		lines = append(lines, big)
	}
	lines = append(lines, "not json\n", `{"type": "message_end", broken`+"\n", ev("stop", "ok", ""), "[1, 2]\n")
	text, err, _ := task.ParseEvents(e.events(lines...))
	eq(t, text+"|"+err, "ok|")
}

func pe(typ string, kv ...any) map[string]any {
	m := map[string]any{"type": typ}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return roundTrip(m) // numbers as JSON decodes them
}

func feed(evs ...map[string]any) *progress.Tracker {
	t := progress.NewTracker()
	for _, e := range evs {
		t.Feed(e)
	}
	return t
}

func TestG1TurnsToolsTokens(t *testing.T) {
	tr := feed(pe("session", "version", 3), pe("agent_start"), pe("turn_start"),
		pe("message_start", "message", map[string]any{"role": "assistant", "content": []any{}}))
	p := tr.Snapshot(0)
	eq(t, tr.State()+"|"+p["step"].(string)+"|"+jsonOf(p["turns"]), "running|turn 1: model responding|1")
	tr.Feed(pe("message_end", "message", map[string]any{"role": "assistant", "stopReason": "toolUse", "content": []any{},
		"usage": map[string]any{"input": 1500, "output": 20, "cost": map[string]any{"total": 0.01}}}))
	tr.Feed(pe("tool_execution_start", "toolCallId", "c1", "toolName", "bash", "args", map[string]any{"command": "ls"}))
	tr.Feed(pe("tool_execution_start", "toolCallId", "c2", "toolName", "read", "args", map[string]any{}))
	p = tr.Snapshot(12.34)
	eq(t, p["step"].(string)+"|"+p["phase"].(string)+"|"+jsonOf(p["tools_running"]), `turn 1: running bash, read|tool|["bash","read"]`)
	eq(t, jsonOf(p["tokens"]), `{"cost":0.01,"input":1500,"output":20,"total":1520}`)
	eq(t, jsonOf(p["tool_calls"])+"|"+jsonOf(p["elapsed_s"]), "2|12.3")
	tr.Feed(pe("tool_execution_end", "toolCallId", "c1", "toolName", "bash", "isError", true))
	eq(t, tr.Snapshot(0)["step"], any("turn 1: running read"))
	tr.Feed(pe("tool_execution_end", "toolCallId", "c2", "toolName", "read", "isError", false))
	p = tr.Snapshot(0)
	eq(t, p["step"].(string)+"|"+jsonOf(p["tool_errors"]), "turn 1: waiting for model|1")
	tr.Feed(pe("turn_end", "message", map[string]any{}, "toolResults", []any{}))
	tr.Feed(pe("turn_start"))
	p = tr.Snapshot(0)
	eq(t, jsonOf(p["turns"])+"|"+p["step"].(string), "2|turn 2: waiting for model")
	contains(t, p["line"].(string), "turns 2, tool calls 2, tokens 1.5k in / 20 out")
}

func TestG2Retry429IsRetryingThenRunning(t *testing.T) {
	tr := feed(pe("agent_start"), pe("turn_start"),
		pe("message_end", "message", map[string]any{"role": "assistant", "stopReason": "error", "errorMessage": `429 "RESOURCE_EXHAUSTED"`}),
		pe("turn_end"), pe("agent_end", "messages", []any{}, "willRetry", true),
		pe("auto_retry_start", "attempt", 1, "maxAttempts", 3, "delayMs", 2000, "errorMessage", `429 "RESOURCE_EXHAUSTED"`))
	p := tr.Snapshot(0)
	eq(t, tr.State()+"|"+jsonOf(p["retries"]), "retrying|1")
	eq(t, jsonOf(p["retry"]), `{"attempt":1,"delay_ms":2000,"error":"429  RESOURCE_EXHAUSTED","max_attempts":3}`)
	if !strings.HasPrefix(p["step"].(string), "retrying (1/3) in 2s: 429") {
		t.Fatal(p["step"])
	}
	notContains(t, p["line"].(string), `"`)
	// pi re-runs the same turn: still retrying, turn count unchanged
	tr.Feed(pe("agent_start"))
	tr.Feed(pe("turn_start"))
	p = tr.Snapshot(0)
	eq(t, tr.State()+"|"+jsonOf(p["turns"])+"|"+p["step"].(string), "retrying|1|retry 1/3: waiting for model")
	tr.Feed(pe("message_end", "message", map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{}}))
	tr.Feed(pe("auto_retry_end", "success", true, "attempt", 1))
	p = tr.Snapshot(0)
	eq(t, tr.State()+"|"+jsonOf(p["retry"])+"|"+jsonOf(p["last_error"]), "running|null|null")
}

func TestG3AgentEndIsNotFinalAgentSettledIs(t *testing.T) {
	tr := feed(pe("agent_start"), pe("turn_start"), pe("turn_end"), pe("agent_end", "messages", []any{}, "willRetry", false))
	p := tr.Snapshot(0)
	eq(t, jsonOf(p["settled"])+"|"+p["step"].(string), "false|finishing")
	tr.Feed(pe("agent_settled", "aborted", false))
	p = tr.Snapshot(0)
	eq(t, jsonOf(p["settled"])+"|"+p["phase"].(string)+"|"+p["step"].(string), "true|settled|agent finished")
	p = feed(pe("agent_settled", "aborted", true)).Snapshot(0)
	eq(t, p["step"].(string)+"|"+jsonOf(p["aborted"]), "aborted|true")
}

func TestG4RetriesExhaustedAndCompaction(t *testing.T) {
	tr := feed(pe("auto_retry_start", "attempt", 3, "maxAttempts", 3, "delayMs", 8000, "errorMessage", "429"),
		pe("auto_retry_end", "success", false, "attempt", 3, "finalError", "429 quota"))
	p := tr.Snapshot(0)
	eq(t, tr.State()+"|"+p["step"].(string)+"|"+jsonOf(p["last_error"]), `running|retries exhausted: 429 quota|"429 quota"`)
	tr.Feed(pe("compaction_start", "reason", "overflow"))
	eq(t, tr.Snapshot(0)["step"], any("compacting context (overflow)"))
}

func TestG5LineFilterSkipsIrrelevantEvents(t *testing.T) {
	tr := progress.NewTracker()
	big := jsonOf(map[string]any{"type": "tool_execution_update", "toolCallId": "c", "partialResult": strings.Repeat("x", 10_000)})
	eq(t, progress.FeedLine(tr, []byte(big)), false)
	eq(t, progress.FeedLine(tr, []byte(`{"type":"turn_start", broken`)), false)
	eq(t, progress.FeedLine(tr, []byte("not json")), false)
	eq(t, progress.FeedLine(tr, []byte(`{"type":"turn_start"}`)), true)
	eq(t, jsonOf(tr.Snapshot(0)["turns"]), "1")
}

func TestG6TailReadsOnlyCompleteLines(t *testing.T) {
	e := setup(t)
	f := filepath.Join(e.tmp, "ev.jsonl")
	write(t, f, `{"type":"a"}`+"\n"+`{"type":`)
	tail := &progress.Tail{Path: f}
	eq(t, jsonOf(strs(tail.Lines(false))), `["{\"type\":\"a\"}"]`)
	fh, err := os.OpenFile(f, os.O_WRONLY|os.O_APPEND, 0)
	must(t, err)
	_, _ = fh.WriteString(`"b"}` + "\n")
	fh.Close()
	eq(t, jsonOf(strs(tail.Lines(false))), `["{\"type\":\"b\"}"]`)
	eq(t, len(tail.Lines(true)), 0)
}

func strs(b [][]byte) []string {
	out := []string{}
	for _, x := range b {
		out = append(out, string(x))
	}
	return out
}

func TestG7RunTaskShowsProgressWhileRunning(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.ProgressPoll = 50 * time.Millisecond
	flag := filepath.Join(e.tmp, "go")
	emit := func(evs ...map[string]any) string {
		var b strings.Builder
		for _, x := range evs {
			fmt.Fprintf(&b, "printf '%%s\\n' '%s'\n", jsonOf(x))
		}
		return b.String()
	}
	wait := func(n int) string { return fmt.Sprintf("while [ ! -e %s%d ]; do sleep 0.05; done\n", flag, n) }
	t.Setenv("FAKE_PI_SCRIPT", emit(pe("agent_start"), pe("turn_start"), pe("tool_execution_start", "toolCallId", "c1", "toolName", "bash", "args", map[string]any{}))+
		wait(1)+emit(pe("tool_execution_end", "toolCallId", "c1", "toolName", "bash", "isError", false),
		pe("auto_retry_start", "attempt", 1, "maxAttempts", 3, "delayMs", 1000, "errorMessage", "429 quota"))+
		wait(2)+emit(pe("auto_retry_end", "success", true, "attempt", 1), pe("agent_end", "messages", []any{}, "willRetry", false),
		pe("agent_settled", "aborted", false)))
	opts := e.opts("")
	id := e.newTask("x", opts, "", "")
	eq(t, e.status(id).Str("state"), "queued")
	done := make(chan struct{})
	go func() { _, _ = e.svc.RunTask(context.Background(), id, "x", opts, "", ""); close(done) }()
	until := func(pred func(status.Status) bool, what string) status.Status {
		var st status.Status
		waitFor(t, 20*time.Second, func() bool {
			s, err := status.Read(e.taskDir(id))
			if err != nil {
				return false
			}
			st = s
			return pred(s)
		}, func() string { return what + ": " + jsonOf(st) })
		return st
	}
	prog := func(s status.Status) map[string]any { p, _ := s["progress"].(map[string]any); return p }
	st := until(func(s status.Status) bool { return prog(s)["step"] == "turn 1: running bash" }, "tool step")
	eq(t, st.Str("status")+"|"+st.Str("state"), "running|running")
	eq(t, jsonOf(prog(st)["tools_running"]), `["bash"]`)
	write(t, flag+"1", "")
	st = until(func(s status.Status) bool { return s.Str("state") == "retrying" }, "retrying")
	eq(t, st.Str("status"), "running") // old vocabulary for existing pollers
	eq(t, prog(st)["retry"].(map[string]any)["error"], any("429 quota"))
	write(t, flag+"2", "")
	<-done
	st = e.status(id)
	eq(t, st.Str("status")+"|"+st.Str("state"), "done|done", st)
	p := prog(st)
	eq(t, p["step"].(string)+"|"+jsonOf(p["turns"])+"|"+jsonOf(p["tool_calls"])+"|"+jsonOf(p["settled"]), "done|1|1|true")
}

// ------------------------------------------------------------------ HTTP

func (e *env) serve() string {
	e.t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(e.t, err)
	srv := &http.Server{Handler: &server.Server{Svc: e.svc, Ctx: context.Background()}}
	go func() { _ = srv.Serve(ln) }()
	e.t.Cleanup(func() { srv.Close() })
	return "http://" + ln.Addr().String()
}

func post(t *testing.T, url, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	must(t, err)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	if out == nil {
		out = map[string]any{"raw": string(data)}
	}
	return resp.StatusCode, out
}

func TestO5BadInputReturns400(t *testing.T) {
	e := setup(t)
	base := e.serve()
	for _, body := range []string{`[1]`, `"str"`, "\xff\xfe", `{bad json`, `{"prompt": 5}`,
		`{"prompt": "x", "profile": 7}`, `{"prompt": "x", "upload_id": ["a"]}`, `{"prompt": ""}`, `{"prompt": "bad \xff"}`} {
		code, data := post(t, base+"/tasks", body, nil)
		eq(t, code, 400, body, data)
		if _, ok := data["error"]; !ok {
			t.Fatalf("%q: no error in %v", body, data)
		}
	}
	code, _ := post(t, base+"/tasks/zzz/review", "[]", nil)
	eq(t, code, 400)
	// A malformed Content-Length never reaches the handler: the server answers 400.
	c, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	must(t, err)
	fmt.Fprintf(c, "POST /tasks HTTP/1.1\r\nHost: x\r\nContent-Length: abc\r\n\r\n")
	buf := make([]byte, 64)
	n, _ := c.Read(buf)
	c.Close()
	contains(t, string(buf[:n]), " 400 ")
}

func TestO5UnexpectedErrorReturns500JSON(t *testing.T) {
	e := setup(t)
	base := e.serve()
	write(t, filepath.Join(e.data, "tasks"), "not a dir") // the task dir cannot be created
	code, data := post(t, base+"/tasks", `{"prompt": "x"}`, nil)
	eq(t, code, 500, data)
	contains(t, data["error"].(string), "internal error:")
	resp, err := http.Get(base + "/health")
	must(t, err)
	resp.Body.Close()
	eq(t, resp.StatusCode, 200) // server still serving
}

func TestO5TaskLifecycleOverHTTP(t *testing.T) {
	e := setup(t)
	base := e.serve()
	t.Setenv("FAKE_PI_SCRIPT", "echo hi > hello.txt")
	code, data := post(t, base+"/tasks", `{"prompt": "make hello"}`, nil)
	eq(t, code, 202, data)
	id := data["id"].(string)
	eq(t, data["model"], any("gemini-4-hydrogen"))
	waitFor(t, 30*time.Second, func() bool {
		st, err := status.Read(e.taskDir(id))
		return err == nil && st.Str("status") == "done"
	}, nil)
	resp, err := http.Get(base + "/tasks/" + id + "/changes")
	must(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	eq(t, string(body), "A\thello.txt\n")
	resp, err = http.Get(base + "/tasks/" + id + "/output.tar.gz")
	must(t, err)
	eq(t, resp.Header.Get("Content-Type"), "application/gzip")
	resp.Body.Close()
}
