package orchtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/orchcli"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/preflight"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/render"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
)

var spec = map[string]any{"refined_prompt": "Goal: create hello.py that prints hi.", "scope": "hello.py only",
	"out_of_scope": "", "done_criteria": []any{"python3 hello.py prints hi"}, "limits": "2 fix rounds",
	"assumptions": []any{"python 3"}, "questions": []any{
		map[string]any{"question": "Python or shell?", "default": "Python"},
		map[string]any{"question": "Add a test?", "default": "no"},
		"Commit?", map[string]any{"question": "fourth (dropped)", "default": "x"}}}

// reply makes the fake pi answer text as its only (last) assistant message.
func (e *env) reply(text string) {
	f := filepath.Join(e.tmp, "reply.jsonl")
	write(e.t, f, ev("stop", text, ""))
	e.t.Setenv("FAKE_PI_SCRIPT", fmt.Sprintf("cat '%s'; exec >/dev/null", f)) // drop the fake's own reply
}

func (e *env) preflight(id, answers, prompt string) (string, string, error) {
	var out bytes.Buffer
	d, err := (&preflight.Runner{Svc: e.svc}).Ask(context.Background(), id, prompt, e.opts(""), strings.NewReader(answers), &out)
	return d, out.String(), err
}

func TestQ1ParseToleratesFenceAndCapsQuestions(t *testing.T) {
	s, err := preflight.Parse("Sure:\n```json\n" + jsonOf(spec) + "\n```")
	must(t, err)
	eq(t, len(s.Questions), preflight.MaxQuestions)
	eq(t, s.Questions[2], preflight.Question{Question: "Commit?"})
	eq(t, jsonOf(s.DoneCriteria), `["python3 hello.py prints hi"]`)
	for _, bad := range []string{"no json here", "[1, 2]", jsonOf(map[string]any{"scope": "x"})} {
		_, err := preflight.Parse(bad)
		eq(t, taskerr.Is(err), true, bad)
	}
}

func TestQ2ConfirmedPreflightBecomesRunPrompt(t *testing.T) {
	e := setup(t)
	id := randID()
	src := filepath.Join(e.tmp, "in")
	write(t, filepath.Join(src, "pkg", "a.py"), "x")
	_, err := e.svc.StageInput(id, bytes.NewReader(tarOf(t, src)))
	must(t, err)
	e.reply(jsonOf(spec))
	// Q1: Enter = default, Q2: own answer, Q3: Enter (no default), then a note, then yes.
	d, shown, err := e.preflight(id, "\nyes please\n\ne\nkeep it tiny\ny\n", "make hello")
	must(t, err)
	contains(t, shown, "Goal: create hello.py")
	eq(t, exists(e.box("pre-"+id)), false, "preflight sandbox not deleted")
	lines := strings.Split(strings.TrimSpace(read(t, filepath.Join(e.fake, "pi-args.jsonl"))), "\n")
	var args []string
	must(t, json.Unmarshal([]byte(lines[len(lines)-1]), &args))
	req := args[len(args)-1]
	contains(t, req, "PREFLIGHT MODE")
	contains(t, req, "pkg/a.py")
	var data struct {
		Answers []preflight.Answer
		Note    string
		Prompt  string
	}
	must(t, json.Unmarshal([]byte(read(t, filepath.Join(d, "preflight.json"))), &data))
	eq(t, data.Answers[0].Answer+"|"+data.Answers[1].Answer+"|"+data.Answers[2].Answer, "Python|yes please|(no answer)")
	eq(t, data.Note, "keep it tiny")
	for _, part := range []string{preflight.Heading, "Goal: create hello.py", "<<<\nmake hello\n>>>",
		"A: yes please", "Note from the user: keep it tiny", "python3 hello.py prints hi"} {
		contains(t, data.Prompt, part)
	}
	// `run --task-id` adopts it: the task prompt is the confirmed one, the dir moves along.
	t.Setenv("FAKE_PI_SCRIPT", "true")
	_, errOut, code := e.cli(nil, "run", "make hello", "--task-id", id)
	eq(t, code, 0, errOut)
	tdir := e.taskDir(id)
	eq(t, read(t, filepath.Join(tdir, "prompt.txt")), data.Prompt)
	eq(t, exists(filepath.Join(tdir, "preflight", "preflight.json")), true)
	eq(t, exists(e.svc.PreflightDir(id)), false)
	eq(t, e.status(id)["preflight"], any(true))
	lines = strings.Split(strings.TrimSpace(read(t, filepath.Join(e.fake, "pi-args.jsonl"))), "\n")
	must(t, json.Unmarshal([]byte(lines[len(lines)-1]), &args))
	eq(t, args[len(args)-1], data.Prompt)
}

func TestQ3CancelAndMismatchedPrompt(t *testing.T) {
	e := setup(t)
	id := randID()
	e.reply(jsonOf(spec))
	var cancelled preflight.ErrCancelled
	_, _, err := e.preflight(id, "\n\n\nn\n", "make hello")
	eq(t, errors.As(err, &cancelled), true, err)
	_, _, err = e.preflight(id, "\n", "make hello") // input closed mid-way
	eq(t, errors.As(err, &cancelled), true, err)
	_, _, err = e.preflight(id, "\n\n\ny\n", "make hello")
	must(t, err)
	_, _, _, err = preflight.Adopt(e.svc, id, "a different prompt")
	eq(t, taskerr.Is(err), true, err)
	_, _, ok, err := preflight.Adopt(e.svc, randID(), "make hello")
	must(t, err)
	eq(t, ok, false)
}

func TestQ4FailedPassOffersOriginalPrompt(t *testing.T) {
	e := setup(t)
	id := randID()
	e.reply("not json")
	d, shown, err := e.preflight(id, "\n", "make hello")
	must(t, err)
	eq(t, d, "")
	contains(t, shown, "not a JSON object")
	eq(t, exists(e.svc.PreflightDir(id)), false)
	var cancelled preflight.ErrCancelled
	_, _, err = e.preflight(id, "n\n", "make hello")
	eq(t, errors.As(err, &cancelled), true, err)
	e.reply(jsonOf(spec)) // a good reply, but the sandbox setup fails
	t.Setenv("FAKE_FAIL", "mkdir")
	d, shown, err = e.preflight(id, "y\n", "make hello")
	must(t, err)
	eq(t, d, "")
	contains(t, shown, "Run with the original prompt")
}

func TestQ5ReaperKeepsLivePreflightAndReapsDeadOne(t *testing.T) {
	e := setup(t)
	live, dead := randID(), randID()
	for id, owner := range map[string]any{live: status.Self().Map(), dead: map[string]any{"pid": 1, "start": "0", "boot": "x"}} {
		e.makeBox("pre-" + id)
		write(t, filepath.Join(e.svc.PreflightDir(id), "owner.json"), jsonOf(owner))
	}
	eq(t, strings.Join(e.svc.Reap(context.Background()), ","), "pre-"+dead)
	eq(t, exists(e.box("pre-"+live)), true)
}

func TestQ6NonUTF8InputIsRefusedNotACrash(t *testing.T) {
	// Issue #21: a non-UTF-8 console leaves bytes that are not UTF-8 in argv / TTY input;
	// writing them crashed preflight after all the questions.
	e := setup(t)
	bad := "s\xc3a"
	_, err := e.svc.NewTask(bad, e.opts(""), "", "", "", "")
	eq(t, taskerr.Is(err), true, err)
	// A bad answer is asked again, the good one is kept and preflight.json is written.
	id := randID()
	e.reply(jsonOf(spec))
	d, shown, err := e.preflight(id, bad+"\nsửa\n\n\ny\n", "sửa hello")
	must(t, err)
	contains(t, shown, "not valid UTF-8")
	var data struct{ Answers []preflight.Answer }
	must(t, json.Unmarshal([]byte(read(t, filepath.Join(d, "preflight.json"))), &data))
	eq(t, data.Answers[0].Answer, "sửa")
	// CLI: the bad argv byte gives a short error, no crash, nothing created.
	for _, cmd := range []string{"run", "preflight"} {
		id := randID()
		_, errOut, code := e.cli(nil, cmd, bad, "--task-id", id)
		if code == 0 {
			t.Fatalf("%s accepted a non-UTF-8 prompt", cmd)
		}
		contains(t, errOut, "not valid UTF-8")
		notContains(t, errOut, "panic")
		eq(t, exists(e.taskDir(id)), false)
	}
}

func TestR1TextFormatIsReadableAndQuiet(t *testing.T) {
	e := setup(t)
	t.Setenv("FAKE_PI_SCRIPT", "echo hi > hello.py")
	id := randID()
	out, errOut, code := e.cli(nil, "run", "make hello", "--task-id", id, "--format", "text", "--no-color")
	eq(t, code, 0, errOut)
	notContains(t, errOut, "+ openshell") // command traces go to orchestrator.log
	contains(t, errOut, "task "+id+" · default profile")
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatal(out)
	}
	for _, part := range []string{"✓ done", "fake done", "Files changed in the workspace (1)", "1 added, 0 modified, 0 deleted",
		"  A  hello.py", "results/tasks/" + id + "/work/"} {
		contains(t, out, part)
	}
	notContains(t, out, "\033[")
	contains(t, read(t, filepath.Join(e.taskDir(id), "orchestrator.log")), "+ openshell sandbox create")
	// default stays JSON for scripts
	out, _, _ = e.cli(nil, "run", "make hello", "--task-id", randID())
	var st map[string]any
	must(t, json.Unmarshal([]byte(out), &st))
	eq(t, st["status"], any("done"))
}

func TestR2RenderFailedResult(t *testing.T) {
	e := setup(t)
	tdir := e.taskDir("abcabcabcabc")
	must(t, os.MkdirAll(tdir, 0o755))
	st := roundTrip(map[string]any{"id": "abcabcabcabc", "status": "failed", "error": "LLM error: 429 quota",
		"summary": "## Result\nNot done.", "progress": map[string]any{"elapsed_s": 75, "turns": 2},
		"usage": map[string]any{"input": 12345, "output": 67}})
	text := render.Result(st, tdir, render.Style{}, 15)
	for _, part := range []string{"✗ failed · 1m 15s · 2 turns · 12.3k tokens in / 67 out", "error: LLM error: 429 quota", "\nResult\nNot done."} {
		contains(t, text, part)
	}
	notContains(t, text, "Files changed") // no changes.txt: the run failed early
	contains(t, render.Result(st, tdir, render.Style{Color: true}, 15), "\033[1;31m")
}

// ------------------------------------------------------------------ R1 resume

func (e *env) finishedChat() string {
	opts, err := e.svc.Cfg.ResolveOptions("", "", "gemini-4-argon", "high", "")
	must(e.t, err)
	e.t.Setenv("FAKE_PI_SCRIPT", `echo v1 > x.txt; echo old > "$HOME/.pi/sessions/old.jsonl"`)
	id := e.newTask("first", opts, "chat", "")
	st := e.run(id, "first", opts) // stands in for the interactive run
	eq(e.t, st.Str("status"), "done", st)
	return id
}

// main runs the orchestrator command line in-process with stdin treated as a terminal.
func (e *env) main(args ...string) (int, string) {
	r, w, err := os.Pipe()
	must(e.t, err)
	saved := os.Stderr
	os.Stderr = w
	code := orchcli.Run(args, true)
	os.Stderr = saved
	w.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	r.Close()
	return code, buf.String()
}

func TestR1InheritOptions(t *testing.T) {
	prev := status.Status{"profile": "review", "policy": "offline", "provider": "vertex", "model": "gemini-4-argon", "thinking": "high"}
	none := map[string]string{}
	got := inherit(none, prev)
	eq(t, jsonOf(got), `{"model":"gemini-4-argon","policy":"offline","profile":"review","provider":"vertex","thinking":"high"}`)
	eq(t, inherit(map[string]string{"thinking": "low"}, prev)["thinking"], "low")
	eq(t, inherit(map[string]string{"provider": "deepseek"}, prev)["model"], "", "gemini model carried to another provider")
}

func TestR1ResumeContinuesSessionWithPreviousFilesAndOptions(t *testing.T) {
	e := setup(t)
	x := e.finishedChat()
	y := randID()
	t.Setenv("FAKE_PI_SCRIPT", `exec >/dev/null 2>&1; ls "$HOME/.pi/sessions" > sess.txt; cat x.txt > seen-x.txt; echo v2 > x.txt`)
	code, errOut := e.main("chat", "--resume", x, "--task-id", y)
	eq(t, code, 0, errOut)
	st := e.status(y)
	eq(t, strings.Join([]string{st.Str("resumed_from"), st.Str("mode"), st.Str("model"), st.Str("thinking"), st.Str("status")}, "|"),
		x+"|chat|gemini-4-argon|high|done", st)
	ydir := e.taskDir(y)
	eq(t, read(t, filepath.Join(ydir, "work", "sess.txt")), "old.jsonl\n")
	eq(t, read(t, filepath.Join(ydir, "work", "seen-x.txt")), "v1\n")
	eq(t, read(t, filepath.Join(ydir, "input", "x.txt")), "v1\n")
	eq(t, read(t, filepath.Join(ydir, "changes.txt")), "A\tseen-x.txt\nA\tsess.txt\nM\tx.txt\n")
	eq(t, read(t, filepath.Join(e.taskDir(x), "work", "x.txt")), "v1\n", "X's work changed")
	lines := strings.Split(strings.TrimSpace(read(t, filepath.Join(e.fake, "pi-args.jsonl"))), "\n")
	var pi []string
	must(t, json.Unmarshal([]byte(lines[len(lines)-1]), &pi))
	contains(t, strings.Join(pi, " "), "--continue")
	contains(t, strings.Join(pi, " "), "--model gemini-4-argon")
	contains(t, strings.Join(pi, " "), "--session-dir")
}

func TestR1ResumeUsesStagedWorkspaceAndExplicitOptions(t *testing.T) {
	e := setup(t)
	x := e.finishedChat()
	y := randID()
	src := filepath.Join(e.tmp, "ws")
	write(t, filepath.Join(src, "x.txt"), "from workspace\n")
	_, err := e.svc.StageInput(y, bytes.NewReader(tarOf(t, src)))
	must(t, err)
	t.Setenv("FAKE_PI_SCRIPT", "exec >/dev/null 2>&1; cat x.txt > seen-x.txt")
	code, errOut := e.main("chat", "--resume", x, "--task-id", y, "--model", "gemini-4-hydrogen")
	eq(t, code, 0, errOut)
	st := e.status(y)
	eq(t, st.Str("model")+"|"+st.Str("thinking"), "gemini-4-hydrogen|high")
	eq(t, read(t, filepath.Join(e.taskDir(y), "work", "seen-x.txt")), "from workspace\n")
}

func TestR1ResumeRejectsBadSources(t *testing.T) {
	e := setup(t)
	opts := e.opts("")
	review := e.newTask("x", opts, "review", "")
	_, err := status.Update(e.taskDir(review), map[string]any{"status": "done"})
	must(t, err)
	running := e.newTask("x", opts, "chat", "")
	_, err = status.Update(e.taskDir(running), map[string]any{"status": "running"})
	must(t, err)
	nosession := e.newTask("x", opts, "chat", "")
	_, err = status.Update(e.taskDir(nosession), map[string]any{"status": "done"})
	must(t, err)
	for id, msg := range map[string]string{"0123456789ab": "unknown task", review: "only chat/run",
		running: "still running", nosession: "no saved session", "zz": "12 lowercase"} {
		_, _, err := e.svc.ResumeSource(id)
		if err == nil || !taskerr.Is(err) {
			t.Fatalf("%s: %v", id, err)
		}
		contains(t, err.Error(), msg)
	}
	y := randID()
	code, errOut := e.main("chat", "--resume", nosession, "--task-id", y)
	eq(t, code, 1)
	contains(t, errOut, "no saved session")
	eq(t, exists(e.taskDir(y)), false)
}
