package orchtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/workspace"
)

// ------------------------------------------------------------------ P1 incremental pull

type pullCase struct {
	*env
	name, work, tdir string
}

func newPullCase(t *testing.T) *pullCase {
	e := setup(t)
	p := &pullCase{env: e, name: "chat-incr", tdir: filepath.Join(e.tmp, "task")}
	p.work = e.makeBox(p.name)
	must(t, os.MkdirAll(p.tdir, 0o755))
	return p
}

func (p *pullCase) pull() {
	p.t.Helper()
	log := filepath.Join(p.tdir, "stderr.log")
	if !p.puller().PullWork(context.Background(), p.name, p.tdir, log, false) {
		data, _ := os.ReadFile(log)
		p.t.Fatalf("pull failed: %s", data)
	}
}

func (p *pullCase) gen() int {
	var st struct{ Gen int }
	must(p.t, json.Unmarshal([]byte(read(p.t, filepath.Join(p.tdir, ".pull-gen"))), &st))
	return st.Gen
}

func (p *pullCase) seed() {
	w := p.work
	for _, d := range []string{"d", "sub/x", "empty", ".git", "node_modules"} {
		must(p.t, os.MkdirAll(filepath.Join(w, d), 0o755))
	}
	for f, c := range map[string]string{"a.txt": "a1", "d/b.txt": "b", "keep.txt": "keep", "sub/x/y.txt": "y",
		".git/HEAD": "ref", "node_modules/m.js": "m"} {
		write(p.t, filepath.Join(w, f), c)
	}
	must(p.t, os.Symlink("a.txt", filepath.Join(w, "ln")))
}

func TestP1IncrementalReusesInodesAndAppliesChanges(t *testing.T) {
	p := newPullCase(t)
	p.seed()
	p.pull() // no state yet: full pull, gen 0
	work := filepath.Join(p.tdir, "work")
	eq(t, p.gen(), 0)
	mapEq(t, treeText(t, work), map[string]string{"a.txt": "a1", "d/b.txt": "b", "keep.txt": "keep", "sub/x/y.txt": "y"})
	eq(t, exists(filepath.Join(work, ".git")), false, ".git pulled back")
	eq(t, exists(filepath.Join(work, "node_modules")), false)
	bIno := ino(t, filepath.Join(work, "d", "b.txt"))
	oldA := filepath.Join(p.tmp, "old-a")
	must(t, os.Link(filepath.Join(work, "a.txt"), oldA)) // another name for the pulled inode: must never change

	w := p.work
	write(t, filepath.Join(w, "a.txt"), "a2")
	write(t, filepath.Join(w, "new.txt"), "new")
	must(t, os.Remove(filepath.Join(w, "keep.txt")))
	must(t, os.Rename(filepath.Join(w, "sub"), filepath.Join(w, "moved"))) // files inside keep their ctime
	write(t, filepath.Join(w, ".git", "HEAD"), "changed")
	p.pull()
	eq(t, p.gen(), 1)
	mapEq(t, treeText(t, work), map[string]string{"a.txt": "a2", "d/b.txt": "b", "new.txt": "new", "moved/x/y.txt": "y"})
	eq(t, ino(t, filepath.Join(work, "d", "b.txt")), bIno, "unchanged file re-transferred")
	eq(t, read(t, oldA), "a1", "wrote through a hard link")
	to, err := os.Readlink(filepath.Join(work, "ln"))
	must(t, err)
	eq(t, to, "a.txt")
	eq(t, fsx.IsDir(filepath.Join(work, "empty")), true)
	eq(t, exists(filepath.Join(work, ".git")), false)
	pullDir := filepath.Join(p.box(p.name), "sandbox", ".pull")
	changed := strings.Split(read(t, filepath.Join(pullDir, "1.changed")), "\x00")
	has := func(s string) bool {
		for _, c := range changed {
			if c == s {
				return true
			}
		}
		return false
	}
	for _, s := range []string{"./a.txt", "./new.txt", "./moved/x/y.txt"} {
		eq(t, has(s), true, s)
	}
	eq(t, has("./d/b.txt"), false)
	for _, c := range changed {
		if strings.Contains(c, ".git") || strings.Contains(c, "node_modules") {
			t.Fatal(changed)
		}
	}
	entries, _ := os.ReadDir(pullDir)
	var names []string
	for _, en := range entries {
		names = append(names, en.Name())
	}
	eq(t, strings.Join(names, ","), "0.list,0.stamp,1.changed,1.list,1.stamp")

	aIno := ino(t, filepath.Join(work, "a.txt"))
	p.pull() // nothing changed: everything reused
	eq(t, p.gen(), 2)
	eq(t, ino(t, filepath.Join(work, "a.txt")), aIno)
	eq(t, read(t, filepath.Join(pullDir, "2.changed")), "")
}

func TestP1FallsBackToFullPull(t *testing.T) {
	p := newPullCase(t)
	p.seed()
	p.pull()
	work := filepath.Join(p.tdir, "work")
	expect := treeText(t, work)
	t.Run("local file missing", func(t *testing.T) {
		must(t, os.Remove(filepath.Join(work, "d", "b.txt"))) // local state no longer matches gen 0
		p.pull()
		mapEq(t, treeText(t, work), expect)
		contains(t, p.stderrText(), "falling back to a full pull")
	})
	expect["z.txt"] = "z"
	t.Run("sandbox state missing", func(t *testing.T) {
		os.RemoveAll(filepath.Join(p.box(p.name), "sandbox", ".pull"))
		write(t, filepath.Join(p.work, "z.txt"), "z")
		p.pull()
		mapEq(t, treeText(t, work), expect)
	})
	t.Run("state of another sandbox", func(t *testing.T) {
		write(t, filepath.Join(p.tdir, ".pull-gen"), `{"sandbox": "chat-other", "gen": 5}`)
		p.pull()
		mapEq(t, treeText(t, work), expect)
		eq(t, p.gen(), 0)
	})
}

func TestP1QuietPullLogsOnlyAndNeverReadsStdin(t *testing.T) {
	// Issue #6: the chat mirror must not print over pi's TUI nor share its stdin.
	p := newPullCase(t)
	log := filepath.Join(p.tdir, "stderr.log")
	// stdin is a pipe that fails the test if anything reads it.
	r, w, err := os.Pipe()
	must(t, err)
	defer r.Close()
	defer w.Close()
	saved := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = saved }()
	p.seed()
	ctx := context.Background()
	eq(t, p.puller().PullWork(ctx, p.name, p.tdir, log, true), true)
	write(t, filepath.Join(p.work, "a.txt"), "a2")
	eq(t, p.puller().PullWork(ctx, p.name, p.tdir, log, true), true) // incremental
	must(t, os.Remove(filepath.Join(p.tdir, "work", "d", "b.txt")))  // forces the full-pull fallback
	eq(t, p.puller().PullWork(ctx, p.name, p.tdir, log, true), true)
	eq(t, p.puller().PullDir(ctx, p.name, filepath.Join(p.tmp, "sess"), "/sandbox/work", log, true), true)
	eq(t, p.puller().PullDir(ctx, "chat-missing", filepath.Join(p.tmp, "gone"), "/sandbox/work", log, true), false)
	notContains(t, p.stderrText(), "+ pull")
	text := read(t, log)
	contains(t, text, "changed path(s)")
	contains(t, text, "falling back to a full pull")
	contains(t, text, "+ pull chat-missing:/sandbox/work failed")
	// Nothing consumed the pipe: what we write is still there.
	_, _ = w.WriteString("x")
	buf := make([]byte, 1)
	_ = r.SetReadDeadline(time.Now().Add(time.Second))
	n, _ := r.Read(buf)
	eq(t, n, 1, "a pull read stdin")
}

func TestP1SymlinkedDirInPreviousPullIsNotFollowed(t *testing.T) {
	p := newPullCase(t)
	p.seed()
	p.pull()
	work := filepath.Join(p.tdir, "work")
	outside := filepath.Join(p.tmp, "outside")
	write(t, filepath.Join(outside, "b.txt"), "secret")
	os.RemoveAll(filepath.Join(work, "d"))
	must(t, os.Symlink(outside, filepath.Join(work, "d"))) // tampered previous pull: d -> outside
	p.pull()                                               // incremental refuses (d is not a real dir), full pull restores
	st, err := os.Lstat(filepath.Join(work, "d"))
	must(t, err)
	eq(t, st.IsDir(), true)
	eq(t, read(t, filepath.Join(work, "d", "b.txt")), "b")
}

func TestP1FailedPullKeepsWork(t *testing.T) {
	p := newPullCase(t)
	p.seed()
	p.pull()
	t.Setenv("FAKE_FAIL", "sort -z") // every pull script fails in the sandbox
	eq(t, p.puller().PullWork(context.Background(), p.name, p.tdir, filepath.Join(p.tdir, "stderr.log"), false), false)
	eq(t, treeText(t, filepath.Join(p.tdir, "work"))["a.txt"], "a1")
	eq(t, p.gen(), 0)
}

// ------------------------------------------------------------------ P2 live push

type pushCase struct {
	*env
	name, work, tdir, log string
	live                  *workspace.Live
	n                     int
}

func newPushCase(t *testing.T) *pushCase {
	e := setup(t)
	c := &pushCase{env: e, name: "chat-push", tdir: filepath.Join(e.tmp, "task")}
	c.work = e.makeBox(c.name)
	c.log = filepath.Join(c.tdir, "stderr.log")
	for rel, text := range map[string]string{"a.txt": "a0", "d/b.txt": "b0", "gone.txt": "g0"} {
		write(t, filepath.Join(c.tdir, "input", rel), text)
		write(t, filepath.Join(c.work, rel), text)
	}
	c.live = workspace.NewLive(c.tdir)
	must(t, c.live.Start(filepath.Join(c.tdir, "input")))
	return c
}

type pushRow struct{ op, rel, new, base string } // "" content = absent

func (c *pushCase) batch(rows ...pushRow) string {
	c.n++
	b := filepath.Join(c.tdir, "push", fmt.Sprintf(".tmp-%06d", c.n))
	var lines strings.Builder
	for _, r := range rows {
		if r.new != "" {
			write(c.t, filepath.Join(b, "new", r.rel), r.new)
		}
		if r.base != "" {
			write(c.t, filepath.Join(b, "base", r.rel), r.base)
		}
		lines.WriteString(r.op + "\t" + r.rel + "\n")
	}
	write(c.t, filepath.Join(b, "rows"), lines.String())
	final := filepath.Join(c.tdir, "push", fmt.Sprintf("%06d", c.n))
	must(c.t, os.Rename(b, final))
	return final
}

func (c *pushCase) result() map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(read(c.t, filepath.Join(c.tdir, "push", fmt.Sprintf("%06d.result", c.n)))), "\n") {
		st, p, _ := strings.Cut(line, "\t")
		out[p] = st
	}
	return out
}

func (c *pushCase) apply() int {
	return c.svc.Pusher.ApplyPushes(context.Background(), c.name, c.tdir, c.live, c.log)
}

func TestP2PushAppliesMergesAndMarksEcho(t *testing.T) {
	c := newPushCase(t)
	write(t, filepath.Join(c.work, "d", "b.txt"), "agent") // the agent edited b meanwhile
	b := c.batch(pushRow{"M", "a.txt", "mine", "a0"}, pushRow{"A", "new/n.txt", "n", ""},
		pushRow{"M", "d/b.txt", "mine-b", "b0"}, pushRow{"D", "gone.txt", "", "g0"}, pushRow{"M", "same.txt", "s", "s"})
	eq(t, c.apply(), 1)
	eq(t, exists(b), false, "batch not removed")
	mapEq(t, c.result(), map[string]string{"a.txt": "ok", "new/n.txt": "ok", "d/b.txt": "conflict", "gone.txt": "ok", "same.txt": "same"})
	eq(t, read(t, filepath.Join(c.work, "a.txt")), "mine")
	eq(t, read(t, filepath.Join(c.work, "new", "n.txt")), "n")
	eq(t, read(t, filepath.Join(c.work, "d", "b.txt")), "agent", "agent edit overwritten")
	eq(t, exists(filepath.Join(c.work, "gone.txt")), false)
	entries, _ := os.ReadDir(c.work)
	var names []string
	for _, en := range entries {
		names = append(names, en.Name())
	}
	eq(t, strings.Join(names, ","), "a.txt,d,new")
	blobs, _ := filepath.Glob(filepath.Join(c.box(c.name), "sandbox", ".push-*"))
	eq(t, len(blobs), 0, "blob left in sandbox")

	// Second edit of a.txt while the CLI's base is still the old one: the sandbox holds
	// the first push, which counts as an accepted state.
	c.batch(pushRow{"M", "a.txt", "mine2", "a0"})
	c.apply()
	mapEq(t, c.result(), map[string]string{"a.txt": "ok"})
	eq(t, read(t, filepath.Join(c.work, "a.txt")), "mine2")

	// The next snapshot carries the user's own edits back: they are listed as echo, the
	// agent's b.txt edit is not.
	ctx := context.Background()
	eq(t, c.puller().PullWork(ctx, c.name, c.tdir, c.log, true), true)
	made, err := c.live.Snapshot(filepath.Join(c.tdir, "work"))
	must(t, err)
	eq(t, made, true)
	liveDir := filepath.Join(c.tdir, "live")
	echo := strings.Split(strings.TrimSpace(read(t, filepath.Join(liveDir, "000001.echo"))), "\n")
	sort.Strings(echo)
	eq(t, strings.Join(echo, ","), "a.txt,gone.txt,new/n.txt")
	contains(t, read(t, filepath.Join(liveDir, "000001.changes")), "M\td/b.txt")

	// The agent then edits a.txt: a real change again, no longer an echo.
	write(t, filepath.Join(c.work, "a.txt"), "agent-a")
	eq(t, c.puller().PullWork(ctx, c.name, c.tdir, c.log, true), true)
	made, err = c.live.Snapshot(filepath.Join(c.tdir, "work"))
	must(t, err)
	eq(t, made, true)
	eq(t, exists(filepath.Join(liveDir, "000002.echo")), false)
	_, still := c.live.Pushed["a.txt"]
	eq(t, still, false)
	contains(t, read(t, c.log), "push chat-push batch 000001: 3 written, 1 conflicts")
}

func TestP2UnsafeRowsRefusedAndSandboxLinksNotFollowed(t *testing.T) {
	c := newPushCase(t)
	outside := filepath.Join(c.tmp, "outside")
	must(t, os.MkdirAll(outside, 0o755))
	must(t, os.Symlink(outside, filepath.Join(c.work, "ln")))
	must(t, os.MkdirAll(filepath.Join(c.work, "sub"), 0o755))
	must(t, os.Symlink(filepath.Join(outside, "x"), filepath.Join(c.work, "sub", "f")))
	b := c.batch(pushRow{"A", ".git/config", "x", ""}, pushRow{"A", "../esc", "x", ""},
		pushRow{"A", "ln/x", "x", ""}, pushRow{"A", "sub/f", "x", ""}, pushRow{"D", "a.txt", "", ""})
	must(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(b, "new", "lnk")))
	f, err := os.OpenFile(filepath.Join(b, "rows"), os.O_WRONLY|os.O_APPEND, 0)
	must(t, err)
	_, _ = f.WriteString("A\tlnk\nX\tbad-op\n")
	f.Close()
	c.apply()
	res := c.result()
	for _, p := range []string{".git/config", "../esc", "a.txt", "lnk", "bad-op"} {
		eq(t, res[p], "refused", p, res)
	}
	eq(t, res["ln/x"], "conflict")
	eq(t, res["sub/f"], "conflict")
	entries, _ := os.ReadDir(outside)
	eq(t, len(entries), 0, "wrote through a sandbox symlink")
	eq(t, read(t, filepath.Join(c.work, "a.txt")), "a0")
}

func TestP2SandboxFailureAnswersBatch(t *testing.T) {
	c := newPushCase(t)
	c.batch(pushRow{"M", "a.txt", "mine", "a0"})
	t.Setenv("FAKE_FAIL", "import hashlib") // the apply step (python3 -c) fails in the sandbox
	c.apply()
	t.Setenv("FAKE_FAIL", "")
	mapEq(t, c.result(), map[string]string{"a.txt": "error"})
	eq(t, read(t, filepath.Join(c.work, "a.txt")), "a0")
	eq(t, exists(filepath.Join(c.tdir, "push", "000001")), false)
}

// ------------------------------------------------------------------ P3 round trip

func TestP3UserEditReachesSandboxAndAgentEditReachesWorkspace(t *testing.T) {
	// Issue #8 end to end: the real agent CLI live loop and the real orchestrator side.
	e := setup(t)
	id := "0123456789ab"
	name := "chat-" + id
	work := e.makeBox(name)
	tdir := e.taskDir(id)
	ws := filepath.Join(e.tmp, "ws")
	for _, root := range []string{filepath.Join(tdir, "input"), work, ws} {
		write(t, filepath.Join(root, "a.txt"), "a0")
		write(t, filepath.Join(root, "b.txt"), "b0")
	}
	live := workspace.NewLive(tdir)
	must(t, live.Start(filepath.Join(tdir, "input")))
	cmd := exec.Command(filepath.Join(binDir, "agent"), "_live-sync", id, ws)
	cmd.Env = append(os.Environ(), "AGENT_RESULTS_DIR="+e.data, "AGENT_LIVE_INTERVAL=0.1", "AGENT_LIVE_DRAIN=30")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	must(t, cmd.Start())
	ctx := context.Background()
	log := filepath.Join(tdir, "stderr.log")
	tick := func() { // one mirror round of the orchestrator
		e.svc.Pusher.ApplyPushes(ctx, name, tdir, live, log)
		if e.puller().PullWork(ctx, name, tdir, log, true) {
			_, _ = live.Snapshot(filepath.Join(tdir, "work"))
		}
	}
	until := func(cond func() bool, what string) {
		for i := 0; i < 100; i++ {
			tick()
			if cond() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		data, _ := os.ReadFile(filepath.Join(tdir, "live-sync.log"))
		t.Fatalf("timed out waiting for %s; log: %s", what, data)
	}
	readS := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	func() {
		defer live.Done()
		until(func() bool { return exists(filepath.Join(tdir, ".push-scan", "prev")) }, "the first push round")
		time.Sleep(200 * time.Millisecond)
		write(t, filepath.Join(ws, "a.txt"), "user")    // the user edits a.txt ...
		write(t, filepath.Join(work, "b.txt"), "agent") // ... while the agent edits b.txt
		until(func() bool {
			return readS(filepath.Join(work, "a.txt")) == "user" && readS(filepath.Join(ws, "b.txt")) == "agent"
		},
			"both edits to cross over")
		write(t, filepath.Join(ws, "a.txt"), "user2") // edited again: never clobbered by the echo
		until(func() bool { return readS(filepath.Join(work, "a.txt")) == "user2" }, "the second edit")
		for i := 0; i < 5; i++ {
			tick()
			time.Sleep(100 * time.Millisecond)
		}
	}()
	err := cmd.Wait()
	eq(t, err == nil, true, out.String())
	eq(t, read(t, filepath.Join(ws, "a.txt")), "user2")
	eq(t, read(t, filepath.Join(ws, "b.txt")), "agent")
	entries, _ := os.ReadDir(ws)
	eq(t, len(entries), 2, "conflict copies written")
	contains(t, out.String(), "0 conflicts, 0 failed; 2 of your edits sent to the agent")
}

// ------------------------------------------------------------------ L1 live chat

func TestL1LiveSnapshotsChangesDoneAndSessionMirror(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.ChatSync = 200 * time.Millisecond
	src := filepath.Join(e.tmp, "in")
	write(t, filepath.Join(src, "in.txt"), "in")
	write(t, filepath.Join(src, "keep.txt"), "keep")
	id := randID()
	_, err := e.svc.StageInput(id, bytes.NewReader(tarOf(t, src)))
	must(t, err)
	tdir := e.taskDir(id)
	t.Setenv("FAKE_TASK_DIR", tdir)
	t.Setenv("FAKE_PI_SCRIPT", "exec >/dev/null 2>&1\n"+
		"echo s > \"$HOME/.pi/sessions/s.jsonl\"\n"+
		"echo 1 > a.txt; sleep 2\n"+
		"echo 2 > a.txt; echo b > b.txt; sleep 2\n"+
		"rm in.txt\n"+
		"i=0; while [ $i -lt 100 ]; do\n"+
		"  if [ -f \"$FAKE_TASK_DIR/session/s.jsonl\" ]; then echo seen > seen.txt; break; fi\n"+
		"  sleep 0.1; i=$((i + 1)); done\n")
	opts := e.opts("")
	e.newTask("", opts, "chat", id)
	st, err := e.svc.ChatTask(context.Background(), id, opts, "", "", true, "")
	must(t, err)
	eq(t, st.Str("status"), "done", st)
	liveDir := filepath.Join(tdir, "live")
	final, err := strconv.Atoi(strings.TrimSpace(read(t, filepath.Join(liveDir, "DONE"))))
	must(t, err)
	if final < 2 {
		t.Fatalf("only %d snapshots", final)
	}
	want := []string{"DONE", "000000"}
	for k := 1; k <= final; k++ {
		want = append(want, fmt.Sprintf("%06d", k), fmt.Sprintf("%06d.changes", k))
	}
	sort.Strings(want)
	entries, _ := os.ReadDir(liveDir)
	var got []string
	for _, en := range entries {
		got = append(got, en.Name())
	}
	eq(t, strings.Join(got, ","), strings.Join(want, ","))
	base, _ := fsx.TreeFiles(filepath.Join(liveDir, "000000"))
	eq(t, len(base), 2)
	for k := 1; k <= final; k++ {
		rows, _, _, _, err := workspace.ChangeRows(filepath.Join(liveDir, fmt.Sprintf("%06d", k-1)), filepath.Join(liveDir, fmt.Sprintf("%06d", k)))
		must(t, err)
		if len(rows) == 0 {
			t.Fatalf("snapshot %d has no rows", k)
		}
		eq(t, read(t, filepath.Join(liveDir, fmt.Sprintf("%06d.changes", k))), workspace.FormatRows(rows), k)
	}
	last := filepath.Join(liveDir, fmt.Sprintf("%06d", final))
	mapEq(t, treeText(t, last), map[string]string{"a.txt": "2\n", "b.txt": "b\n", "keep.txt": "keep", "seen.txt": "seen\n"})
	eq(t, ino(t, filepath.Join(last, "keep.txt")), ino(t, filepath.Join(tdir, "input", "keep.txt")), "snapshot copied data")
	eq(t, exists(filepath.Join(tdir, "session", "s.jsonl")), true)
	log := e.stderrText()
	notContains(t, log, "falling back")
	if !regexp.MustCompile(`changed path\(s\), \d+ reused`).MatchString(read(t, filepath.Join(tdir, "stderr.log"))) {
		t.Fatal("no incremental pull in the mirror log")
	}
}

func TestL1DoneWrittenWhenChatFailsEarly(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.OpTimeout = time.Second
	e.svc.Shell.OpTimeout = time.Second
	t.Setenv("FAKE_HANG", "create")
	opts := e.opts("")
	id := e.newTask("", opts, "chat", "")
	st, err := e.svc.ChatTask(context.Background(), id, opts, "", "", true, "")
	must(t, err)
	eq(t, st.Str("status"), "error")
	eq(t, strings.TrimSpace(read(t, filepath.Join(e.taskDir(id), "live", "DONE"))), "000000")
}
