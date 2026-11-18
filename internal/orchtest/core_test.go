package orchtest

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/lease"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/task"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/workspace"
)

func (e *env) run(id, prompt string, opts config.Options) status.Status {
	e.t.Helper()
	st, err := e.svc.RunTask(context.Background(), id, prompt, opts, "", "")
	must(e.t, err)
	return st
}

func TestE2ERunTaskCreatesFile(t *testing.T) {
	e := setup(t)
	t.Setenv("FAKE_PI_SCRIPT", `printf 'print("hi")\n' > hello.py`)
	opts := e.opts("")
	id := e.newTask("Create hello.py", opts, "", "")
	st := e.run(id, "Create hello.py", opts)
	eq(t, st.Str("status"), "done", st)
	eq(t, jsonOf(st["changes"]), `{"A":1,"D":0,"M":0}`)
	eq(t, read(t, filepath.Join(e.taskDir(id), "changes.txt")), "A\thello.py\n")
	eq(t, exists(e.box("task-"+id)), false, "sandbox not deleted")
}

func (e *env) taskWith(st, ownerKind string) string {
	id := e.newTask("x", e.opts(""), "", "")
	s := e.status(id)
	s["status"] = st
	switch ownerKind {
	case "none":
		delete(s, "owner")
	case "live":
		s["owner"] = status.Self().Map()
	case "dead":
		c := exec.Command("true")
		must(e.t, c.Run())
		s["owner"] = map[string]any{"pid": c.Process.Pid, "start": "1", "boot": bootID()}
	}
	must(e.t, status.Write(e.taskDir(id), s))
	return id
}

func bootID() string {
	data, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(data))
}

func TestO1ReconcileMarksDeadTasksAndReapsOrphans(t *testing.T) {
	e := setup(t)
	tDead, tLegacy, tLive, tDone := e.taskWith("running", "dead"), e.taskWith("queued", "none"),
		e.taskWith("running", "live"), e.taskWith("done", "dead")
	for _, id := range []string{tDead, tLive, tDone} {
		e.makeBox("task-" + id)
	}
	e.makeBox("chat-0123456789ab") // no task dir at all
	e.makeBox("fixer-orch-keep")   // not ours: never touched
	fixed := e.svc.Reconcile()
	sort.Strings(fixed)
	want := []string{tDead, tLegacy}
	sort.Strings(want)
	eq(t, strings.Join(fixed, ","), strings.Join(want, ","))
	for _, id := range want {
		st := e.status(id)
		eq(t, st.Str("status")+"|"+st.Str("error"), "error|orchestrator restarted")
		if _, ok := st["finished"]; !ok {
			t.Fatal("no finished")
		}
	}
	eq(t, e.status(tLive).Str("status"), "running")
	reaped := e.svc.Reap(context.Background())
	sort.Strings(reaped)
	wantR := []string{"task-" + tDead, "task-" + tDone, "chat-0123456789ab"}
	sort.Strings(wantR)
	eq(t, strings.Join(reaped, ","), strings.Join(wantR, ","))
	eq(t, exists(e.box("task-"+tLive)), true, "live task's sandbox was deleted")
	eq(t, exists(e.box("fixer-orch-keep")), true)
}

func TestO1OwnerAliveRejectsPIDReuse(t *testing.T) {
	me := status.Self().Map()
	eq(t, status.Alive(roundTrip(me)), true)
	other := roundTrip(me)
	other["start"] = other["start"].(string) + "1" // same pid, other process
	eq(t, status.Alive(other), false)
	boot := roundTrip(me)
	boot["boot"] = "other-boot"
	eq(t, status.Alive(boot), false)
	eq(t, status.Alive(nil), false)
}

func TestO1SigtermSighupRecordStatusAndDeleteSandbox(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			e := setup(t)
			id := randID()
			t.Setenv("FAKE_PI_SCRIPT", "echo started > started.txt; sleep 30")
			cmd := exec.Command(filepath.Join(binDir, "orchestrator"), "run", "long task", "--task-id", id)
			var errb bytes.Buffer
			cmd.Stderr = &errb
			must(t, cmd.Start())
			started := filepath.Join(e.box("task-"+id), "sandbox", "work", "started.txt")
			waitFor(t, 30*time.Second, func() bool { return exists(started) }, func() string { return errb.String() })
			must(t, cmd.Process.Signal(sig))
			err := cmd.Wait()
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("exit: %v", err)
			}
			eq(t, ee.ExitCode(), 128+int(sig))
			st := e.status(id)
			eq(t, st.Str("status")+"|"+st.Str("error"), "error|interrupted ("+map[syscall.Signal]string{
				syscall.SIGTERM: "SIGTERM", syscall.SIGHUP: "SIGHUP"}[sig]+")")
			eq(t, exists(e.box("task-"+id)), false, "sandbox left behind")
		})
	}
}

// The agent CLI's `docker compose exec` never forwards signals nor ends the command
// when the CLI dies: the lease (results/.leases/<id>) is what stops the task, so its
// sandbox and slot do not stay taken.
func TestO1LeaseStopOrStaleStopsTaskAndDeletesSandbox(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "stop", true: "stale"}[stale], func(t *testing.T) {
			e := setup(t)
			id := randID()
			leaseFile := lease.Path(e.data, id)
			write(t, leaseFile, "alive 0\n") // written once, never renewed
			t.Setenv("FAKE_PI_SCRIPT", "echo started > started.txt; sleep 30")
			t.Setenv("CLIENT_LEASE_SECONDS", map[bool]string{false: "3600", true: "2"}[stale])
			cmd := exec.Command(filepath.Join(binDir, "orchestrator"), "run", "long task", "--task-id", id)
			errLog := filepath.Join(e.tmp, "run-stderr.log")
			f, err := os.Create(errLog)
			must(t, err)
			defer f.Close()
			cmd.Stderr = f
			t0 := time.Now()
			must(t, cmd.Start())
			if !stale { // the CLI got Ctrl-C while pi ran
				started := filepath.Join(e.box("task-"+id), "sandbox", "work", "started.txt")
				waitFor(t, 30*time.Second, func() bool { return exists(started) }, func() string {
					data, _ := os.ReadFile(errLog)
					return string(data)
				})
				write(t, leaseFile, "stop SIGINT\n")
			}
			err = cmd.Wait()
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("exit: %v", err)
			}
			if d := time.Since(t0); d > 20*time.Second {
				t.Fatalf("task ran on for %v after the lease ended", d)
			}
			eq(t, ee.ExitCode(), 130)
			want := "interrupted (SIGINT)"
			if stale {
				want = "interrupted (the agent CLI went away: no heartbeat for 2s)"
			}
			st := e.status(id)
			eq(t, st.Str("status")+"|"+st.Str("error"), "error|"+want)
			eq(t, exists(e.box("task-"+id)), false, "sandbox left behind")
			eq(t, exists(leaseFile), false, "lease left behind")
		})
	}
}

// Without a lease file (HTTP API, a direct `docker compose exec`) nothing is watched.
func TestO1NoLeaseRunsToTheEnd(t *testing.T) {
	e := setup(t)
	id := randID()
	t.Setenv("CLIENT_LEASE_SECONDS", "0.2")
	t.Setenv("FAKE_PI_SCRIPT", "sleep 1; echo hi > out.txt")
	_, stderr, code := e.cli(nil, "run", "short task", "--task-id", id)
	eq(t, code, 0, stderr)
	eq(t, e.status(id).Str("status"), "done")
}

func TestO1ServeShutdownStopsActiveTasks(t *testing.T) {
	e := setup(t)
	id := e.taskWith("running", "live")
	e.makeBox("task-" + id)
	_, err := e.svc.Slot(context.Background(), nil) // sanity: slots work
	must(t, err)
	// Register through a run that is cancelled with the serve shutdown cause.
	t.Setenv("FAKE_PI_SCRIPT", "sleep 30")
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan status.Status, 1)
	id2 := e.newTask("x", e.opts(""), "", "")
	go func() { st, _ := e.svc.RunTask(ctx, id2, "x", e.opts(""), "", ""); done <- st }()
	waitFor(t, 30*time.Second, func() bool { return len(e.svc.Active()) > 0 && exists(e.box("task-"+id2)) }, nil)
	cancel(task.Interrupt{Msg: config.Interrupted})
	st := <-done
	eq(t, st.Str("error"), "orchestrator restarted")
	eq(t, exists(e.box("task-"+id2)), false)
}

func TestO1ComposeRunsInit(t *testing.T) {
	text := read(t, filepath.Join(repo, "docker-compose.yml"))
	orch := text[strings.Index(text, "  orchestrator:"):strings.Index(text, "  sandbox-image:")]
	if !regexp.MustCompile(`\n    init: true\n`).MatchString(orch) {
		t.Fatal("orchestrator service lacks init: true")
	}
}

func TestI3OrchestratorHealthcheckAndDependsOn(t *testing.T) {
	text := read(t, filepath.Join(repo, "docker-compose.yml"))
	orch := text[strings.Index(text, "  orchestrator:"):strings.Index(text, "  sandbox-image:")]
	contains(t, orch, "healthcheck")
	if !regexp.MustCompile(`depends_on:\n      gateway:\n        condition: service_started`).MatchString(orch) {
		t.Fatal("depends_on gateway missing")
	}
}

func (e *env) puller() *workspace.Puller { return e.svc.Puller }

func TestO2PullToleratesUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads mode-000 files")
	}
	e := setup(t)
	work := e.makeBox("task-pull")
	write(t, filepath.Join(work, "ok.txt"), "ok")
	secret := filepath.Join(work, "secret.txt")
	write(t, secret, "no")
	must(t, os.Chmod(secret, 0))
	defer os.Chmod(secret, 0o600)
	dest, log := filepath.Join(e.tmp, "work"), filepath.Join(e.tmp, "stderr.log")
	eq(t, e.puller().PullDir(context.Background(), "task-pull", dest, config.SandboxWork, log, false), true)
	eq(t, read(t, filepath.Join(dest, "ok.txt")), "ok")
	eq(t, exists(filepath.Join(dest, "secret.txt")), false)
	contains(t, read(t, log), "secret.txt") // tar's warning is kept, not discarded
}

func TestO2PullFailsCleanlyWhenSandboxMissing(t *testing.T) {
	e := setup(t)
	dest := filepath.Join(e.tmp, "work")
	write(t, filepath.Join(dest, "keep.txt"), "keep")
	eq(t, e.puller().PullDir(context.Background(), "task-missing", dest, config.SandboxWork, filepath.Join(e.tmp, "log"), false), false)
	eq(t, read(t, filepath.Join(dest, "keep.txt")), "keep")
	contains(t, read(t, filepath.Join(e.tmp, "log")), "not found")
}

func TestO8PullRestoresOldDirLeftByCrash(t *testing.T) {
	e := setup(t)
	dest, old := filepath.Join(e.tmp, "work"), filepath.Join(e.tmp, ".work.old")
	write(t, filepath.Join(old, "precious.txt"), "v1")
	eq(t, e.puller().PullDir(context.Background(), "task-missing", dest, config.SandboxWork, filepath.Join(e.tmp, "log"), false), false)
	eq(t, read(t, filepath.Join(dest, "precious.txt")), "v1")
	eq(t, exists(old), false)
}

func TestO3SlotSharedViaFlockTaskWaitsQueued(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.MaxParallel = 1
	slots := filepath.Join(e.data, ".slots")
	must(t, os.MkdirAll(slots, 0o755))
	holder, err := os.OpenFile(filepath.Join(slots, "0"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	must(t, err)
	must(t, syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)) // another process holding the only slot
	opts := e.opts("")
	id := e.newTask("x", opts, "", "")
	done := make(chan status.Status, 1)
	go func() { st, _ := e.svc.RunTask(context.Background(), id, "x", opts, "", ""); done <- st }()
	time.Sleep(600 * time.Millisecond)
	eq(t, e.status(id).Str("status"), "queued")
	eq(t, exists(e.box("task-"+id)), false, "sandbox created without a slot")
	holder.Close() // release
	select {
	case st := <-done:
		eq(t, st.Str("status"), "done", st)
	case <-time.After(30 * time.Second):
		t.Fatal("task never ran")
	}
}

func TestO3SlotsLimitConcurrency(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.MaxParallel = 2
	var mu sync.Mutex
	inside, peak := 0, 0
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Go(func() {
			release, err := e.svc.Slot(context.Background(), nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer release()
			mu.Lock()
			inside++
			peak = max(peak, inside)
			mu.Unlock()
			time.Sleep(200 * time.Millisecond)
			mu.Lock()
			inside--
			mu.Unlock()
		})
	}
	wg.Wait()
	eq(t, peak, 2)
}

func TestO4CreateHangTimesOut(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.OpTimeout = time.Second
	e.svc.Shell.OpTimeout = time.Second
	t.Setenv("FAKE_HANG", "create")
	opts := e.opts("")
	id := e.newTask("x", opts, "", "")
	t0 := time.Now()
	st := e.run(id, "x", opts)
	if time.Since(t0) > 15*time.Second {
		t.Fatal("too slow")
	}
	eq(t, st.Str("status"), "error")
	contains(t, st.Str("error"), "timed out")
}

func TestO4PiTimeoutKeepsPartialWork(t *testing.T) {
	for _, c := range []struct {
		grace time.Duration
		label string
	}{{60 * time.Second, "openshell --timeout fires"}, {-500 * time.Millisecond, "our subprocess timeout fires"}} {
		t.Run(c.label, func(t *testing.T) {
			e := setup(t)
			e.svc.Cfg.TaskTimeout = time.Second
			e.svc.Cfg.PiTimeoutGrace = c.grace
			t.Setenv("FAKE_PI_SCRIPT", "echo partial > partial.txt; sleep 20")
			opts := e.opts("")
			id := e.newTask("x", opts, "", "")
			st := e.run(id, "x", opts)
			eq(t, st.Str("status")+"|"+st.Str("error"), "failed|timeout", st)
			eq(t, read(t, filepath.Join(e.taskDir(id), "work", "partial.txt")), "partial\n")
			eq(t, exists(e.box("task-"+id)), false)
		})
	}
}

func TestO6PushKeepsOriginalErrorAndStopsPacker(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	e := setup(t)
	e.makeBox("task-x")
	src := filepath.Join(e.tmp, "src")
	big := make([]byte, 8<<20) // > 2 chunks, incompressible
	f, _ := os.Open("/dev/urandom")
	_, _ = f.Read(big)
	f.Close()
	write(t, filepath.Join(src, "big"), string(big))
	t.Setenv("FAKE_FAIL", ">>") // the second chunk (cat >> blob) fails
	_, err := e.svc.Shell.PushDir(context.Background(), "task-x", src, config.SandboxWork, time.Minute)
	if err == nil {
		t.Fatal("push should fail")
	}
	contains(t, err.Error(), "sandbox exec failed (255)")
	time.Sleep(100 * time.Millisecond) // the packer goroutine sees the closed pipe
}

func TestO6PushRoundtrip(t *testing.T) {
	e := setup(t)
	e.makeBox("task-push")
	src := filepath.Join(e.tmp, "src")
	write(t, filepath.Join(src, "d", "f.txt"), "hello")
	_, err := e.svc.Shell.PushDir(context.Background(), "task-push", src, config.SandboxWork, time.Minute)
	must(t, err)
	eq(t, read(t, filepath.Join(e.box("task-push"), "sandbox", "work", "d", "f.txt")), "hello")
}

func (e *env) finishedParent() string {
	parent := e.newTask("x", e.opts(""), "", "")
	pdir := e.taskDir(parent)
	_, err := status.Update(pdir, map[string]any{"status": "done"})
	must(e.t, err)
	return parent
}

func TestO7ConcurrentReviewsKeepBothIDs(t *testing.T) {
	e := setup(t)
	parent := e.finishedParent()
	pdir := e.taskDir(parent)
	write(t, filepath.Join(pdir, "work", "a.txt"), "a")
	write(t, filepath.Join(pdir, "changes.txt"), "A\ta.txt\n")
	var mu sync.Mutex
	var ids []string
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Go(func() {
			id, _, _, err := e.svc.NewReview(parent, e.opts("review"), "")
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			ids = append(ids, id)
			mu.Unlock()
		})
	}
	wg.Wait()
	reviews, _ := e.status(parent)["reviews"].([]any)
	var got []string
	for _, r := range reviews {
		got = append(got, r.(string))
	}
	sort.Strings(got)
	sort.Strings(ids)
	eq(t, strings.Join(got, ","), strings.Join(ids, ","))
	eq(t, len(ids), 3)
}

func TestO7ReviewNeverFollowsWorkspaceSymlinks(t *testing.T) {
	// A symlink the agent left in work/ (e.g. to /proc/self/environ) must stay a link
	// in the review input, never become a copy of an orchestrator-side file.
	e := setup(t)
	secret := filepath.Join(e.tmp, "orchestrator-secret")
	write(t, secret, "KEY=real")
	parent := e.finishedParent()
	pdir := e.taskDir(parent)
	must(t, os.MkdirAll(filepath.Join(pdir, "work"), 0o755))
	must(t, os.Symlink(secret, filepath.Join(pdir, "work", "leak")))
	must(t, os.MkdirAll(filepath.Join(pdir, "artifacts"), 0o755))
	must(t, os.Symlink(secret, filepath.Join(pdir, "artifacts", "leak")))
	write(t, filepath.Join(pdir, "changes.txt"), "")
	rid, _, _, err := e.svc.NewReview(parent, e.opts("review"), "")
	must(t, err)
	rdir := e.taskDir(rid)
	for _, p := range []string{filepath.Join(rdir, "input", "leak"), filepath.Join(rdir, "review-input", "artifacts", "leak")} {
		st, err := os.Lstat(p)
		must(t, err)
		eq(t, st.Mode()&os.ModeSymlink != 0, true, p)
	}
}

func TestO9CLIInputTarUploadRemovedAfterStaging(t *testing.T) {
	e := setup(t)
	src := filepath.Join(e.tmp, "in")
	write(t, filepath.Join(src, "in.txt"), "data")
	tarPath := filepath.Join(e.tmp, "in.tar")
	must(t, os.WriteFile(tarPath, tarOf(t, src), 0o644))
	t.Setenv("FAKE_PI_SCRIPT", "cat in.txt > out.txt")
	id := randID()
	_, errOut, code := e.cli(nil, "run", "copy", "--task-id", id, "--input-tar", tarPath)
	eq(t, code, 0, errOut)
	eq(t, exists(filepath.Join(e.data, "uploads")), false, "CLI input went through uploads/")
	eq(t, read(t, filepath.Join(e.taskDir(id), "input", "in.txt")), "data")
	eq(t, read(t, filepath.Join(e.taskDir(id), "work", "out.txt")), "data")
}

func TestO9StartupSweepRemovesStaleUploadsAndIncoming(t *testing.T) {
	e := setup(t)
	old := time.Now().Add(-25 * time.Hour)
	upOld, upNew := filepath.Join(e.data, "uploads", "aaaaaaaaaaaa"), filepath.Join(e.data, "uploads", "bbbbbbbbbbbb")
	for _, d := range []string{upOld, upNew} {
		write(t, filepath.Join(d, "f"), "x")
	}
	inc := filepath.Join(e.data, ".incoming")
	write(t, filepath.Join(inc, "old.tar"), "x")
	write(t, filepath.Join(inc, "new.tar"), "x")
	must(t, os.Chtimes(upOld, old, old))
	must(t, os.Chtimes(filepath.Join(inc, "old.tar"), old, old))
	e.svc.Sweep(time.Now())
	eq(t, exists(upOld), false)
	eq(t, exists(upNew), true)
	eq(t, exists(filepath.Join(inc, "old.tar")), false)
	eq(t, exists(filepath.Join(inc, "new.tar")), true)
}

func TestO10SameFileDetectsChmodAndSameSizeEdits(t *testing.T) {
	e := setup(t)
	a, b := filepath.Join(e.tmp, "a"), filepath.Join(e.tmp, "b")
	write(t, a, "same")
	write(t, b, "same")
	same, _ := fsx.SameFile(a, b)
	eq(t, same, true)
	must(t, os.Chmod(b, 0o755))
	same, _ = fsx.SameFile(a, b)
	eq(t, same, false, "chmod +x not detected")
	must(t, os.Chmod(b, 0o644))
	write(t, b, "diff") // same size
	st, _ := os.Stat(a)
	must(t, os.Chtimes(b, st.ModTime(), st.ModTime())) // touch -r / cp -p
	same, _ = fsx.SameFile(a, b)
	eq(t, same, false, "same-size same-mtime edit not detected")
}

func TestO10WriteChangesAfterSandboxDeletedAndSlotFree(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.MaxParallel = 1
	t.Setenv("FAKE_PI_SCRIPT", "echo x > new.txt")
	opts := e.opts("")
	id := e.newTask("x", opts, "", "")
	seen := map[string]bool{}
	e.svc.BeforeChanges = func(dir string) {
		seen["box"] = exists(e.box("task-" + filepath.Base(dir)))
		f, err := os.OpenFile(filepath.Join(e.data, ".slots", "0"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		must(t, err)
		defer f.Close()
		seen["slot_free"] = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
	}
	st := e.run(id, "x", opts)
	eq(t, st.Str("status"), "done", st)
	eq(t, seen["box"], false)
	eq(t, seen["slot_free"], true)
}

var rowRE = regexp.MustCompile(`^[AMD]\t[^\t\r\n]+$`)

func TestC1C4ValidChangePathContract(t *testing.T) {
	for _, p := range []string{"a.txt", "d/e/f.py", "sp ace.txt", "ünï.txt", ".hidden", "a..b"} {
		eq(t, fsx.ValidChangePath(p), true, p)
	}
	for _, p := range []string{"", "/abs", "a/../b", "..", ".", "./a", "a//b", "a/", "x\ny", "x\ry", "x\ty", "bad\xff.txt"} {
		eq(t, fsx.ValidChangePath(p), false, p)
	}
}

func TestC1C4WriteChangesSkipsForgingAndNonUTF8Names(t *testing.T) {
	e := setup(t)
	tdir := e.taskDir("aaaaaaaaaaaa")
	write(t, filepath.Join(tdir, "input", "README.md"), "keep")
	write(t, filepath.Join(tdir, "work", "README.md"), "keep")
	write(t, filepath.Join(tdir, "work", "evil\nD\tREADME.md"), "x")
	write(t, filepath.Join(tdir, "work", "tab\tname"), "x")
	write(t, filepath.Join(tdir, "work", "bad\xff.txt"), "x")
	write(t, filepath.Join(tdir, "work", "ok.txt"), "x")
	counts, skipped, err := workspace.WriteChanges(tdir)
	must(t, err)
	text := read(t, filepath.Join(tdir, "changes.txt"))
	eq(t, text, "A\tok.txt\n")
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		eq(t, rowRE.MatchString(line), true, line)
	}
	eq(t, counts["A"], 1)
	eq(t, len(skipped), 3)
	contains(t, strings.Join(skipped, "|"), `'evil\nD\tREADME.md'`)
}

func TestC1RunTaskReportsSkippedPathsInStatus(t *testing.T) {
	e := setup(t)
	t.Setenv("FAKE_PI_SCRIPT", `printf x > "$(printf "evil\nD\tREADME.md")"; echo ok > ok.txt`)
	opts := e.opts("")
	id := e.newTask("x", opts, "", "")
	st := e.run(id, "x", opts)
	eq(t, st.Str("status"), "done", st)
	eq(t, jsonOf(st["skipped_paths"]), `["'evil\\nD\\tREADME.md'"]`)
	eq(t, read(t, filepath.Join(e.taskDir(id), "changes.txt")), "A\tok.txt\n")
}

func TestC10OutsideLinksSkippedWithWarning(t *testing.T) {
	e := setup(t)
	buf := tarOf(t, "", file("ok.txt", "ok"), link("abs", "/etc/passwd"), link("out", "../../outside"), link("in", "ok.txt"))
	var warnings []string
	uid, err := e.svc.SaveUpload(bytes.NewReader(buf), 0, "", &warnings)
	must(t, err)
	dest := filepath.Join(e.data, "uploads", uid)
	eq(t, read(t, filepath.Join(dest, "ok.txt")), "ok")
	st, err := os.Lstat(filepath.Join(dest, "in"))
	must(t, err)
	eq(t, st.Mode()&os.ModeSymlink != 0, true)
	eq(t, exists(filepath.Join(dest, "abs")), false)
	eq(t, exists(filepath.Join(dest, "out")), false)
	eq(t, len(warnings), 2, warnings)
}

func TestC10PathTraversalStillRejected(t *testing.T) {
	e := setup(t)
	_, err := e.svc.SaveUpload(bytes.NewReader(tarOf(t, "", file("../evil.txt", "x"))), 0, "", nil)
	eq(t, taskerr.Is(err), true, err)
	eq(t, exists(filepath.Join(e.data, "evil.txt")), false)
	entries, _ := os.ReadDir(filepath.Join(e.data, "uploads"))
	eq(t, len(entries), 0, "failed upload not removed")
	// The data filter strips a leading '/' from regular members: lands inside dest.
	uid, err := e.svc.SaveUpload(bytes.NewReader(tarOf(t, "", file("/abs.txt", "x"))), 0, "", nil)
	must(t, err)
	eq(t, fsx.IsFile(filepath.Join(e.data, "uploads", uid, "abs.txt")), true)
}

func TestA1WorkspaceIsARepoAndGitNeverReturns(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := setup(t)
	src := filepath.Join(e.tmp, "in")
	write(t, filepath.Join(src, "in.txt"), "data")
	id := randID()
	_, err := e.svc.StageInput(id, bytes.NewReader(tarOf(t, src)))
	must(t, err)
	t.Setenv("FAKE_PI_SCRIPT", `echo new > new.txt; git log --format=%s > "$HOME/artifacts/gitlog.txt"; `+
		`git status --porcelain > "$HOME/artifacts/status.txt"; mkdir sub && git -C sub init -q && echo s > sub/s.txt`)
	opts := e.opts("")
	e.newTask("x", opts, "", id)
	st := e.run(id, "x", opts)
	eq(t, st.Str("status"), "done", st)
	tdir := e.taskDir(id)
	eq(t, read(t, filepath.Join(tdir, "artifacts", "gitlog.txt")), "workspace snapshot (before task)\n")
	eq(t, read(t, filepath.Join(tdir, "artifacts", "status.txt")), "?? new.txt\n")
	eq(t, read(t, filepath.Join(tdir, "changes.txt")), "A\tnew.txt\nA\tsub/s.txt\n")
	eq(t, exists(filepath.Join(tdir, "work", ".git")), false)
	eq(t, exists(filepath.Join(tdir, "work", "sub", ".git")), false)
	// Generation 0 = input/: the unchanged file was never transferred back.
	eq(t, ino(t, filepath.Join(tdir, "work", "in.txt")), ino(t, filepath.Join(tdir, "input", "in.txt")))
	log := e.stderrText()
	notContains(t, log, "falling back")
	notContains(t, log, "warning:")
}

func TestA1ExistingGitDirLeftAlone(t *testing.T) {
	e := setup(t)
	work := e.makeBox("task-gitkeep")
	write(t, filepath.Join(work, ".git", "marker"), "mine")
	_, err := e.svc.Shell.Sh(context.Background(), "task-gitkeep", task.GitBaseline(), nil, 0)
	must(t, err)
	entries, _ := os.ReadDir(filepath.Join(work, ".git"))
	eq(t, len(entries), 1)
}

func TestA1WriteChangesHasNoGitRows(t *testing.T) {
	e := setup(t)
	tdir := e.taskDir("bbbbbbbbbbbb")
	write(t, filepath.Join(tdir, "input", "repo", ".git", "config"), "c") // --repo clone
	write(t, filepath.Join(tdir, "input", "repo", "f.txt"), "f")
	write(t, filepath.Join(tdir, "work", "repo", "f.txt"), "f2")
	write(t, filepath.Join(tdir, "work", ".git", "HEAD"), "h")
	write(t, filepath.Join(tdir, "work", "repo", ".git", "y"), "y")
	counts, _, err := workspace.WriteChanges(tdir)
	must(t, err)
	eq(t, read(t, filepath.Join(tdir, "changes.txt")), "M\trepo/f.txt\n")
	eq(t, counts["M"], 1)
}

func (e *env) srcTar() []byte {
	src := filepath.Join(e.tmp, "in")
	write(e.t, filepath.Join(src, "in.txt"), "data")
	return tarOf(e.t, src, link("abs", "/etc/passwd"))
}

func TestS1StageCLIThenAdopt(t *testing.T) {
	e := setup(t)
	id := randID()
	_, errOut, code := e.cli(e.srcTar(), "stage", "--task-id", id, "--input-tar", "-")
	eq(t, code, 0, errOut)
	contains(t, errOut, "warning: skipped link 'abs'")
	tdir := e.taskDir(id)
	eq(t, read(t, filepath.Join(tdir, "input", "in.txt")), "data")
	eq(t, fsx.IsFile(filepath.Join(tdir, ".staged")), true)
	eq(t, exists(filepath.Join(e.data, "uploads")), false)
	write(t, filepath.Join(tdir, "workspace.path"), "/somewhere\n") // written by the CLI after staging
	e.newTask("", e.opts(""), "chat", id)
	eq(t, exists(filepath.Join(tdir, ".staged")), false)
	st := e.status(id)
	eq(t, st.Str("mode"), "chat")
	warnings, _ := st["upload_warnings"].([]any)
	eq(t, len(warnings), 1, st)
	_, err := e.svc.NewTask("", e.opts(""), "", "", "chat", id)
	contains(t, err.Error(), "already exists")
	_, errOut, code = e.cli(e.srcTar(), "stage", "--task-id", id, "--input-tar", "-")
	if code == 0 {
		t.Fatal("second stage should fail")
	}
	contains(t, errOut, "already exists")
}

func TestS1UnstagedDirAndBadTarRejected(t *testing.T) {
	e := setup(t)
	id := randID()
	must(t, os.MkdirAll(filepath.Join(e.taskDir(id), "input"), 0o755)) // no .staged marker
	_, err := e.svc.NewTask("x", e.opts(""), "", "", "", id)
	contains(t, err.Error(), "already exists")
	id2 := randID()
	_, err = e.svc.StageInput(id2, bytes.NewReader(tarOf(t, "", file("../evil.txt", "x"))))
	eq(t, taskerr.Is(err), true, err)
	eq(t, exists(e.taskDir(id2)), false, "failed stage left a dir")
}

func TestS1RunInputTarStdinGoesStraightToInput(t *testing.T) {
	e := setup(t)
	id := randID()
	t.Setenv("FAKE_PI_SCRIPT", "cat in.txt > out.txt")
	_, errOut, code := e.cli(e.srcTar(), "run", "copy", "--task-id", id, "--input-tar", "-")
	eq(t, code, 0, errOut)
	tdir := e.taskDir(id)
	eq(t, exists(filepath.Join(e.data, "uploads")), false)
	eq(t, exists(filepath.Join(tdir, ".staged")), false)
	eq(t, read(t, filepath.Join(tdir, "work", "out.txt")), "data")
	warnings, _ := e.status(id)["upload_warnings"].([]any)
	eq(t, len(warnings), 1)
}

func TestS1SweepRemovesAbandonedStageOnly(t *testing.T) {
	e := setup(t)
	old := time.Now().Add(-25 * time.Hour)
	stale, fresh := randID(), randID()
	for _, id := range []string{stale, fresh} {
		_, err := e.svc.StageInput(id, bytes.NewReader(e.srcTar()))
		must(t, err)
	}
	must(t, os.Chtimes(filepath.Join(e.taskDir(stale), ".staged"), old, old))
	real := e.newTask("x", e.opts(""), "", "")
	must(t, os.Chtimes(filepath.Join(e.taskDir(real), "status.json"), old, old))
	e.svc.Sweep(time.Now())
	eq(t, exists(e.taskDir(stale)), false)
	eq(t, exists(e.taskDir(fresh)), true)
	eq(t, exists(e.taskDir(real)), true)
}

var _ = openshell.PushChunk
