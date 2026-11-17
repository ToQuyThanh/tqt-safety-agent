"""Stability tests for orchestrator/orchestrator.py, without Docker.

A fake `openshell` (written to a temp dir, first on PATH) emulates sandbox
create/exec/list/delete: each sandbox is a local dir and "/sandbox" in exec
arguments is rewritten to <dir>/sandbox. `pi` is emulated by $FAKE_PI_SCRIPT
(a shell snippet run in the workdir) followed by one assistant message_end event.

Run: python3 -m unittest -v tests/test_orchestrator.py
"""
from __future__ import annotations

import contextlib
import fcntl
import http.client
import io
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import unittest
import unittest.mock
from http.server import ThreadingHTTPServer
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
ORCH = REPO / "orchestrator" / "orchestrator.py"
_BASE = Path(tempfile.mkdtemp(prefix="orch-test-"))

FAKE_OPENSHELL = r'''#!/usr/bin/env python3
import json, os, shutil, signal, subprocess, sys, time
ROOT = os.environ["FAKE_OS_ROOT"]
argv = sys.argv[1:]
with open(os.path.join(ROOT, "calls.log"), "a") as f:
    f.write(" ".join(argv).replace("\n", "\\n")[:400] + "\n")
def hang(op):
    if os.environ.get("FAKE_HANG") == op:
        time.sleep(3600)
if argv[:1] != ["sandbox"]:
    sys.exit(0)  # gateway add/select, status, provider ...
cmd, rest = argv[1], argv[2:]
boxes = os.path.join(ROOT, "boxes")
os.makedirs(boxes, exist_ok=True)
box = lambda n: os.path.join(boxes, n)
if cmd == "create":
    hang("create")
    os.makedirs(os.path.join(box(rest[rest.index("--name") + 1]), "sandbox", "work"), exist_ok=True)
    sys.exit(0)
if cmd == "delete":
    hang("delete")
    shutil.rmtree(box(rest[0]), ignore_errors=True)
    sys.exit(0)
if cmd == "list":
    print("\n".join(sorted(os.listdir(boxes))))
    sys.exit(0)
if cmd != "exec":
    sys.exit(2)
i, name, workdir, timeout, env = 0, None, None, 0, dict(os.environ)
while rest[i] != "--":
    a = rest[i]
    if a == "-n": name = rest[i + 1]; i += 2
    elif a == "--workdir": workdir = rest[i + 1]; i += 2
    elif a == "--timeout": timeout = int(rest[i + 1]); i += 2
    elif a == "--env":
        k, v = rest[i + 1].split("=", 1); env[k] = v; i += 2
    else: i += 1  # --tty / --no-tty
cmdv = rest[i + 1:]
if not os.path.isdir(box(name)):
    print(f"sandbox {name} not found", file=sys.stderr)
    sys.exit(1)
root = box(name)
fix = lambda s: s.replace("/sandbox", root + "/sandbox")
cmdv = [fix(a) for a in cmdv]
env = {k: fix(v) for k, v in env.items()}
fail = os.environ.get("FAKE_FAIL")
if fail and any(fail in a for a in cmdv):
    print("injected failure", file=sys.stderr)
    sys.exit(255)
if cmdv[0] == "pi":
    with open(os.path.join(ROOT, "pi-args.jsonl"), "a") as f:
        f.write(json.dumps(cmdv) + "\n")
    env["FAKE_PI_EVENT"] = json.dumps({"type": "message_end", "message": {
        "role": "assistant", "stopReason": "stop", "content": [{"type": "text", "text": "fake done"}],
        "usage": {"input": 1, "output": 2, "cost": {"total": 0}}}})
    cmdv = ["sh", "-c", os.environ.get("FAKE_PI_SCRIPT", "") + '\nprintf "%s\\n" "$FAKE_PI_EVENT"; exit ${FAKE_PI_RC:-0}']
cwd = fix(workdir) if workdir else root
os.makedirs(cwd, exist_ok=True)
if not timeout:
    os.chdir(cwd)
    os.execvpe(cmdv[0], cmdv, env)
p = subprocess.Popen(cmdv, cwd=cwd, env=env, start_new_session=True)
try:
    sys.exit(p.wait(timeout=timeout))
except subprocess.TimeoutExpired:
    os.killpg(p.pid, signal.SIGKILL)
    p.wait()
    sys.exit(124)
'''

# Environment for the module import and for CLI subprocesses.
FAKE_BIN = _BASE / "bin"
FAKE_BIN.mkdir()
(FAKE_BIN / "openshell").write_text(FAKE_OPENSHELL)
(FAKE_BIN / "openshell").chmod(0o755)
os.environ.update(PATH=f"{FAKE_BIN}:{os.environ['PATH']}", DATA_DIR=str(_BASE / "data0"),
                  HARNESS_DIR=str(REPO / "harness"), POLICY_DIR=str(REPO / "policies"),
                  PROVIDER_DIR=str(REPO / "providers"), DEFAULT_PROVIDER="vertex",
                  GOOGLE_CLOUD_API_KEY="fake-test-value", FAKE_OS_ROOT=str(_BASE / "os0"))
# git in the fake sandbox must not see the developer's global config (signing, hooks).
os.environ.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
for _k in ("GEMINI_API_KEY", "DEEPSEEK_API_KEY", "GOOGLE_CLOUD_PROJECT", "DEFAULT_MODEL"):
    os.environ.pop(_k, None)
sys.path.insert(0, str(ORCH.parent))
import orchestrator as o  # noqa: E402


class Base(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = Path(tempfile.mkdtemp(dir=_BASE))
        self.data = self.tmp / "data"
        self.data.mkdir()
        self.fake = self.tmp / "os"
        (self.fake / "boxes").mkdir(parents=True)
        self.saved = {k: getattr(o, k) for k in ("DATA_DIR", "MAX_PARALLEL", "SLOT_POLL", "OP_TIMEOUT",
                                                   "XFER_TIMEOUT", "TIMEOUT", "PI_TIMEOUT_GRACE",
                                                   "UPLOAD_TTL", "CHAT_SYNC_SECONDS")}
        o.DATA_DIR = self.data
        o.SLOT_POLL = 0.05
        self.env_keys = ("FAKE_PI_SCRIPT", "FAKE_HANG", "FAKE_FAIL", "FAKE_PI_RC", "FAKE_TASK_DIR")
        for k in self.env_keys:
            os.environ.pop(k, None)
        os.environ["FAKE_OS_ROOT"] = str(self.fake)
        os.environ["DATA_DIR"] = str(self.data)
        # Orchestrator chatter (+ commands, HTTP log) goes to a per-test file, not the report.
        self.err = open(self.tmp / "orchestrator-stderr.log", "w")
        self.redirect = contextlib.redirect_stderr(self.err)
        self.redirect.__enter__()

    def tearDown(self) -> None:
        self.redirect.__exit__(None, None, None)
        self.err.close()
        for k, v in self.saved.items():
            setattr(o, k, v)
        for k in self.env_keys:
            os.environ.pop(k, None)

    # helpers
    def box(self, name: str) -> Path:
        return self.fake / "boxes" / name

    def make_box(self, name: str) -> Path:
        work = self.box(name) / "sandbox" / "work"
        work.mkdir(parents=True)
        return work

    def opts(self, profile: str | None = None) -> dict:
        return o.resolve_options(profile, None, None, None)

    def status(self, task_id: str) -> dict:
        return json.loads((self.data / "tasks" / task_id / "status.json").read_text())

    def cli(self, *args: str, **kw) -> subprocess.Popen:
        return subprocess.Popen([sys.executable, str(ORCH), *args], env=dict(os.environ),
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, **kw)


class EndToEnd(Base):
    def test_e2e_run_task_creates_file(self):
        os.environ["FAKE_PI_SCRIPT"] = "printf 'print(\"hi\")\\n' > hello.py"
        opts = self.opts()
        tid = o.new_task("Create hello.py", opts)
        st = o.run_task(tid, "Create hello.py", opts)
        self.assertEqual(st["status"], "done", st)
        self.assertEqual(st["changes"], {"A": 1, "M": 0, "D": 0})
        self.assertEqual((self.data / "tasks" / tid / "changes.txt").read_text(), "A\thello.py\n")
        self.assertFalse(self.box(f"task-{tid}").exists(), "sandbox not deleted")


class O1Restart(Base):
    def _dead_pid(self) -> int:
        p = subprocess.Popen(["true"])
        p.wait()
        return p.pid

    def _task(self, status: str, owner) -> str:
        tid = o.new_task("x", self.opts())
        st = self.status(tid)
        st["status"] = status
        if owner is None:
            st.pop("owner", None)
        else:
            st["owner"] = owner
        o.write_status(self.data / "tasks" / tid, st)
        return tid

    def test_O1_reconcile_marks_dead_tasks_and_reaps_orphans(self):
        dead = {"pid": self._dead_pid(), "start": "1", "boot": o._boot_id()}
        t_dead = self._task("running", dead)
        t_legacy = self._task("queued", None)
        t_live = self._task("running", o.owner_marker())
        t_done = self._task("done", dead)
        for t in (t_dead, t_live, t_done):
            self.make_box(f"task-{t}")
        self.make_box("chat-0123456789ab")       # no task dir at all
        self.make_box("fixer-orch-keep")          # not ours: never touched
        fixed = o.reconcile_tasks()
        self.assertEqual(sorted(fixed), sorted([t_dead, t_legacy]))
        for t in (t_dead, t_legacy):
            st = self.status(t)
            self.assertEqual((st["status"], st["error"]), ("error", "orchestrator restarted"))
            self.assertIn("finished", st)
        self.assertEqual(self.status(t_live)["status"], "running")
        reaped = o.reap_sandboxes()
        self.assertEqual(sorted(reaped), sorted([f"task-{t_dead}", f"task-{t_done}", "chat-0123456789ab"]))
        self.assertTrue(self.box(f"task-{t_live}").exists(), "live task's sandbox was deleted")
        self.assertTrue(self.box("fixer-orch-keep").exists())

    def test_O1_owner_alive_rejects_pid_reuse(self):
        me = o.owner_marker()
        self.assertTrue(o.owner_alive(me))
        self.assertFalse(o.owner_alive({**me, "start": str(int(me["start"]) + 1)}))  # same pid, other process
        self.assertFalse(o.owner_alive({**me, "boot": "other-boot"}))
        self.assertFalse(o.owner_alive(None))

    def test_O1_sigterm_sighup_record_status_and_delete_sandbox(self):
        for sig in (signal.SIGTERM, signal.SIGHUP):
            with self.subTest(sig=sig.name):
                tid = os.urandom(6).hex()
                os.environ["FAKE_PI_SCRIPT"] = "echo started > started.txt; sleep 30"
                proc = self.cli("run", "long task", "--task-id", tid)
                started = self.box(f"task-{tid}") / "sandbox" / "work" / "started.txt"
                deadline = time.time() + 30
                while not started.exists() and time.time() < deadline:
                    time.sleep(0.05)
                self.assertTrue(started.exists(), proc.stderr.read1().decode() if proc.poll() else "no start")
                proc.send_signal(sig)
                rc = proc.wait(timeout=30)
                proc.stdout.close()
                proc.stderr.close()
                self.assertEqual(rc, 128 + sig)
                st = self.status(tid)
                self.assertEqual((st["status"], st["error"]), ("error", "interrupted (SystemExit)"))
                self.assertIn("finished", st)
                self.assertFalse(self.box(f"task-{tid}").exists(), "sandbox left behind")

    def test_O1_serve_shutdown_stops_active_tasks(self):
        tid = self._task("running", o.owner_marker())
        self.make_box(f"task-{tid}")
        o.ACTIVE[f"task-{tid}"] = self.data / "tasks" / tid
        try:
            o.stop_active()
        finally:
            o.ACTIVE.clear()
        self.assertEqual(self.status(tid)["error"], "orchestrator restarted")
        self.assertFalse(self.box(f"task-{tid}").exists())

    def test_O1_compose_runs_init(self):
        text = (REPO / "docker-compose.yml").read_text()
        orch = text[text.index("  orchestrator:"):text.index("  sandbox-image:")]
        self.assertRegex(orch, r"\n    init: true\n")


class O2Pull(Base):
    def test_O2_pull_tolerates_unreadable_file(self):
        if os.geteuid() == 0:
            self.skipTest("root reads mode-000 files")
        work = self.make_box("task-pull")
        (work / "ok.txt").write_text("ok")
        secret = work / "secret.txt"
        secret.write_text("no")
        secret.chmod(0)
        dest, log = self.tmp / "work", self.tmp / "stderr.log"
        try:
            self.assertTrue(o.pull_dir("task-pull", dest, log=log))
        finally:
            secret.chmod(0o600)
        self.assertEqual((dest / "ok.txt").read_text(), "ok")
        self.assertFalse((dest / "secret.txt").exists())
        self.assertIn("secret.txt", log.read_text())  # tar's warning is kept, not discarded

    def test_O2_pull_fails_cleanly_when_sandbox_missing(self):
        dest = self.tmp / "work"
        dest.mkdir()
        (dest / "keep.txt").write_text("keep")
        self.assertFalse(o.pull_dir("task-missing", dest, log=self.tmp / "log"))
        self.assertEqual((dest / "keep.txt").read_text(), "keep")
        self.assertIn("not found", (self.tmp / "log").read_text())


class O3Slots(Base):
    def test_O3_slot_shared_via_flock_task_waits_queued(self):
        o.MAX_PARALLEL = 1
        slots = self.data / ".slots"
        slots.mkdir()
        holder = open(slots / "0", "a")  # another process holding the only slot
        fcntl.flock(holder, fcntl.LOCK_EX | fcntl.LOCK_NB)
        opts = self.opts()
        tid = o.new_task("x", opts)
        out = {}
        t = threading.Thread(target=lambda: out.update(st=o.run_task(tid, "x", opts)))
        t.start()
        time.sleep(0.6)
        self.assertEqual(self.status(tid)["status"], "queued")
        self.assertFalse(self.box(f"task-{tid}").exists(), "sandbox created without a slot")
        holder.close()  # release
        t.join(30)
        self.assertEqual(out["st"]["status"], "done", out)

    def test_O3_slots_limit_concurrency(self):
        o.MAX_PARALLEL = 2
        inside, peak, lock = [0], [0], threading.Lock()

        def worker():
            with o.sandbox_slot():
                with lock:
                    inside[0] += 1
                    peak[0] = max(peak[0], inside[0])
                time.sleep(0.2)
                with lock:
                    inside[0] -= 1
        ts = [threading.Thread(target=worker) for _ in range(5)]
        for t in ts:
            t.start()
        for t in ts:
            t.join()
        self.assertEqual(peak[0], 2)


class O4Timeouts(Base):
    def test_O4_create_hang_times_out(self):
        o.OP_TIMEOUT = 1
        os.environ["FAKE_HANG"] = "create"
        opts = self.opts()
        tid = o.new_task("x", opts)
        t0 = time.monotonic()
        st = o.run_task(tid, "x", opts)
        self.assertLess(time.monotonic() - t0, 15)
        self.assertEqual(st["status"], "error")
        self.assertIn("timed out", st["error"])

    def test_O4_pi_timeout_keeps_partial_work(self):
        o.TIMEOUT = 1
        os.environ["FAKE_PI_SCRIPT"] = "echo partial > partial.txt; sleep 20"
        for grace, label in ((60, "openshell --timeout fires"), (-0.5, "our subprocess timeout fires")):
            with self.subTest(label):
                o.PI_TIMEOUT_GRACE = grace
                opts = self.opts()
                tid = o.new_task("x", opts)
                st = o.run_task(tid, "x", opts)
                self.assertEqual((st["status"], st["error"]), ("failed", "timeout"), st)
                self.assertEqual((self.data / "tasks" / tid / "work" / "partial.txt").read_text(), "partial\n")
                self.assertFalse(self.box(f"task-{tid}").exists())


class O5Http(Base):
    def setUp(self) -> None:
        super().setUp()
        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), o.Handler)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def tearDown(self) -> None:
        self.srv.shutdown()
        self.srv.server_close()
        super().tearDown()

    def post(self, path: str, body: bytes, headers: dict | None = None) -> tuple[int, dict]:
        c = http.client.HTTPConnection("127.0.0.1", self.srv.server_port, timeout=10)
        c.request("POST", path, body=body, headers={"Content-Length": str(len(body)), **(headers or {})})
        r = c.getresponse()
        data = json.loads(r.read() or b"{}")
        c.close()
        return r.status, data

    def test_O5_bad_input_returns_400(self):
        cases = [
            (b"", {"Content-Length": "abc"}),
            (b"", {"Content-Length": "-5"}),
            (b"[1]", None),
            (b'"str"', None),
            (b"\xff\xfe", None),
            (b"{bad json", None),
            (b'{"prompt": 5}', None),
            (b'{"prompt": "x", "profile": 7}', None),
            (b'{"prompt": "x", "upload_id": ["a"]}', None),
            (b'{"prompt": ""}', None),
        ]
        for body, headers in cases:
            with self.subTest(body=body, headers=headers):
                code, data = self.post("/tasks", body, headers)
                self.assertEqual(code, 400, data)
                self.assertIn("error", data)
        code, _ = self.post("/tasks/zzz/review", b"[]")
        self.assertEqual(code, 400)

    def test_O5_unexpected_error_returns_500_json(self):
        orig = o.new_task
        o.new_task = lambda *a, **k: (_ for _ in ()).throw(OSError("disk full"))
        try:
            code, data = self.post("/tasks", b'{"prompt": "x"}')
        finally:
            o.new_task = orig
        self.assertEqual(code, 500)
        self.assertEqual(data, {"error": "internal error: OSError"})
        c = http.client.HTTPConnection("127.0.0.1", self.srv.server_port, timeout=5)
        c.request("GET", "/health")
        self.assertEqual(c.getresponse().status, 200)  # server still serving
        c.close()


class O6Push(Base):
    def test_O6_push_keeps_original_error_and_reaps_packers(self):
        src = self.tmp / "src"
        src.mkdir()
        (src / "big").write_bytes(os.urandom(8 * 2**20))  # > 2 chunks
        procs, calls = [], []
        real_popen = o.subprocess.Popen

        class Recording(real_popen):
            def __init__(self, *a, **k):
                super().__init__(*a, **k)
                procs.append(self)

        def fake_sh(name, script, data=None, timeout=None):
            calls.append(script)
            if len(calls) == 2:
                raise RuntimeError("ORIGINAL: sandbox exec failed (255)")
        orig_sh = o.sandbox_sh
        o.subprocess.Popen, o.sandbox_sh = Recording, fake_sh
        try:
            with self.assertRaises(RuntimeError) as cm:
                o.push_dir("task-x", src)
        finally:
            o.subprocess.Popen, o.sandbox_sh = real_popen, orig_sh
        self.assertTrue(str(cm.exception).startswith("ORIGINAL"), cm.exception)
        self.assertEqual(len(procs), 2)
        self.assertTrue(all(p.returncode is not None for p in procs), "tar/gzip not reaped")

    def test_O6_push_roundtrip(self):
        self.make_box("task-push")
        src = self.tmp / "src"
        (src / "d").mkdir(parents=True)
        (src / "d" / "f.txt").write_text("hello")
        o.push_dir("task-push", src)
        self.assertEqual((self.box("task-push") / "sandbox" / "work" / "d" / "f.txt").read_text(), "hello")


class O7Reviews(Base):
    def test_O7_concurrent_reviews_keep_both_ids(self):
        opts = self.opts()
        parent = o.new_task("x", opts)
        pdir = self.data / "tasks" / parent
        o.update_status(pdir, status="done")
        (pdir / "work").mkdir()
        (pdir / "work" / "a.txt").write_text("a")
        (pdir / "changes.txt").write_text("A\ta.txt\n")
        real_link = o.link_tree

        def slow_link(src, dest):
            time.sleep(0.3)  # widen the read -> append window
            real_link(src, dest)
        o.link_tree = slow_link
        ids, errs = [], []
        try:
            def go():
                try:
                    ids.append(o.new_review(parent, self.opts("review"))[0])
                except Exception as exc:  # noqa: BLE001
                    errs.append(exc)
            ts = [threading.Thread(target=go) for _ in range(3)]
            for t in ts:
                t.start()
            for t in ts:
                t.join()
        finally:
            o.link_tree = real_link
        self.assertEqual(errs, [])
        self.assertEqual(sorted(self.status(parent)["reviews"]), sorted(ids))
        self.assertEqual(len(ids), 3)

    def test_O7_review_never_follows_workspace_symlinks(self):
        # A symlink the agent left in work/ (e.g. to /proc/self/environ) must stay a
        # link in the review input, never become a copy of an orchestrator-side file.
        secret = self.tmp / "orchestrator-secret"
        secret.write_text("KEY=real")
        parent = o.new_task("x", self.opts())
        pdir = self.data / "tasks" / parent
        o.update_status(pdir, status="done")
        (pdir / "work").mkdir()
        (pdir / "work" / "leak").symlink_to(secret)
        (pdir / "artifacts").mkdir()
        (pdir / "artifacts" / "leak").symlink_to(secret)
        (pdir / "changes.txt").write_text("")
        review_id = o.new_review(parent, self.opts("review"))[0]
        rdir = self.data / "tasks" / review_id
        for p in (rdir / "input" / "leak", rdir / "review-input" / "artifacts" / "leak"):
            self.assertTrue(p.is_symlink(), p)


class O8Recover(Base):
    def test_O8_pull_restores_old_dir_left_by_crash(self):
        dest = self.tmp / "work"
        old = self.tmp / ".work.old"
        old.mkdir()
        (old / "precious.txt").write_text("v1")
        self.assertFalse(o.pull_dir("task-missing", dest, log=self.tmp / "log"))  # pull fails
        self.assertEqual((dest / "precious.txt").read_text(), "v1")
        self.assertFalse(old.exists())


class O9Uploads(Base):
    def test_O9_cli_input_tar_upload_removed_after_staging(self):
        src = self.tmp / "in"
        src.mkdir()
        (src / "in.txt").write_text("data")
        tar_path = self.tmp / "in.tar"
        with tarfile.open(tar_path, "w") as t:
            t.add(src, arcname=".")
        os.environ["FAKE_PI_SCRIPT"] = "cat in.txt > out.txt"
        tid = os.urandom(6).hex()
        proc = self.cli("run", "copy", "--task-id", tid, "--input-tar", str(tar_path))
        out, err = proc.communicate(timeout=60)
        self.assertEqual(proc.returncode, 0, err.decode()[-2000:])
        self.assertFalse((self.data / "uploads").exists(), "CLI input went through uploads/")
        tdir = self.data / "tasks" / tid
        self.assertEqual((tdir / "input" / "in.txt").read_text(), "data")
        self.assertEqual((tdir / "work" / "out.txt").read_text(), "data")

    def test_O9_C12_startup_sweep_removes_stale_uploads_and_incoming(self):
        old_t = time.time() - 25 * 3600
        up_old, up_new = self.data / "uploads" / "aaaaaaaaaaaa", self.data / "uploads" / "bbbbbbbbbbbb"
        for d in (up_old, up_new):
            d.mkdir(parents=True)
            (d / "f").write_text("x")
        inc = self.data / ".incoming"
        inc.mkdir()
        (inc / "old.tar").write_text("x")
        (inc / "new.tar").write_text("x")
        os.utime(up_old, (old_t, old_t))
        os.utime(inc / "old.tar", (old_t, old_t))
        o.sweep_stale()
        self.assertFalse(up_old.exists())
        self.assertTrue(up_new.exists())
        self.assertFalse((inc / "old.tar").exists())
        self.assertTrue((inc / "new.tar").exists())


class O10Changes(Base):
    def test_O10_C7_same_file_detects_chmod_and_same_size_edits(self):
        a, b = self.tmp / "a", self.tmp / "b"
        a.write_text("same")
        b.write_text("same")
        self.assertTrue(o.same_file(a, b))
        b.chmod(0o755)
        self.assertFalse(o.same_file(a, b), "chmod +x not detected")
        b.chmod(a.stat().st_mode & 0o777)
        b.write_text("diff")  # same size
        st = a.stat()
        os.utime(b, ns=(st.st_atime_ns, st.st_mtime_ns))  # touch -r / cp -p
        self.assertFalse(o.same_file(a, b), "same-size same-mtime edit not detected")

    def test_O10_write_changes_after_sandbox_deleted_and_slot_free(self):
        o.MAX_PARALLEL = 1
        os.environ["FAKE_PI_SCRIPT"] = "echo x > new.txt"
        seen = {}
        real = o.write_changes

        def spy(task_dir):
            seen["box"] = self.box(f"task-{task_dir.name}").exists()
            with open(self.data / ".slots" / "0", "a") as f:
                try:
                    fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    seen["slot_free"] = True
                except BlockingIOError:
                    seen["slot_free"] = False
            return real(task_dir)
        o.write_changes = spy
        try:
            opts = self.opts()
            tid = o.new_task("x", opts)
            st = o.run_task(tid, "x", opts)
        finally:
            o.write_changes = real
        self.assertEqual(st["status"], "done", st)
        self.assertEqual(seen, {"box": False, "slot_free": True})


ROW_RE = re.compile(r"^[AMD]\t[^\t\r\n]+$")


class C1C4Paths(Base):
    def test_C1_C4_valid_change_path_contract(self):
        good = ["a.txt", "d/e/f.py", "sp ace.txt", "ünï.txt", ".hidden", "a..b"]
        bad = ["", "/abs", "a/../b", "..", ".", "./a", "a//b", "a/", "x\ny", "x\ry", "x\ty",
               "bad\udcff.txt"]
        for p in good:
            self.assertTrue(o.valid_change_path(p), p)
        for p in bad:
            self.assertFalse(o.valid_change_path(p), repr(p))

    def test_C1_C4_write_changes_skips_forging_and_non_utf8_names(self):
        tdir = self.data / "tasks" / "aaaaaaaaaaaa"
        (tdir / "input").mkdir(parents=True)
        (tdir / "work").mkdir()
        (tdir / "input" / "README.md").write_text("keep")
        (tdir / "work" / "README.md").write_text("keep")
        (tdir / "work" / "evil\nD\tREADME.md").write_text("x")
        (tdir / "work" / "tab\tname").write_text("x")
        with open(os.path.join(os.fsencode(tdir / "work"), b"bad\xff.txt"), "wb") as f:
            f.write(b"x")
        (tdir / "work" / "ok.txt").write_text("x")
        counts, skipped = o.write_changes(tdir)
        raw = (tdir / "changes.txt").read_bytes()
        text = raw.decode("utf-8")  # strict: valid UTF-8
        self.assertEqual(text, "A\tok.txt\n")
        for line in text.splitlines():
            self.assertRegex(line, ROW_RE)
        self.assertEqual(counts, {"A": 1, "M": 0, "D": 0})
        self.assertEqual(len(skipped), 3)
        self.assertIn(repr("evil\nD\tREADME.md"), skipped)

    def test_C1_run_task_reports_skipped_paths_in_status(self):
        os.environ["FAKE_PI_SCRIPT"] = r'printf x > "$(printf "evil\nD\tREADME.md")"; echo ok > ok.txt'
        opts = self.opts()
        tid = o.new_task("x", opts)
        st = o.run_task(tid, "x", opts)
        self.assertEqual(st["status"], "done", st)
        self.assertEqual(st["skipped_paths"], [repr("evil\nD\tREADME.md")])
        self.assertEqual((self.data / "tasks" / tid / "changes.txt").read_text(), "A\tok.txt\n")


def _ev(reason: str, text: str = "", err: str | None = None) -> str:
    msg = {"role": "assistant", "stopReason": reason, "content": [{"type": "text", "text": text}] if text else [],
           "usage": {"input": 10, "output": 5, "cost": {"total": 0.5}}}
    if err:
        msg["errorMessage"] = err
    return json.dumps({"type": "message_end", "message": msg}) + "\n"


class HParseEvents(Base):
    def events(self, *lines: str) -> Path:
        f = self.tmp / "events.jsonl"
        f.write_text("".join(lines))
        return f

    def test_H2_error_then_retry_success_is_not_an_error(self):
        text, err, usage = o.parse_events(self.events(_ev("error", err="429 RESOURCE_EXHAUSTED"),
                                                      _ev("stop", "final answer")))
        self.assertEqual((text, err), ("final answer", None))
        self.assertEqual(usage, {"input": 20, "output": 10, "cost": 1.0})

    def test_H2_success_then_error_keeps_error(self):
        _, err, _ = o.parse_events(self.events(_ev("stop", "partial"), _ev("error", err="429 quota")))
        self.assertEqual(err, "429 quota")

    def test_H6_final_length_is_failure_unless_superseded(self):
        _, err, _ = o.parse_events(self.events(_ev("stop", "a"), _ev("length", "cut off")))
        self.assertEqual(err, o.TRUNCATED_ERROR)
        _, err, _ = o.parse_events(self.events(_ev("length", "cut off"), _ev("stop", "done")))
        self.assertIsNone(err)

    def test_H6_run_task_marks_truncated_answer_failed(self):
        ev = _ev("length", "cut").strip().replace("'", "'\\''")
        os.environ["FAKE_PI_SCRIPT"] = f"printf '%s\\n' '{ev}'"
        opts = self.opts()
        tid = o.new_task("x", opts)
        st = o.run_task(tid, "x", opts)  # fake pi then emits its own "stop": superseded
        self.assertEqual(st["status"], "done", st)
        os.environ["FAKE_PI_SCRIPT"] = f"printf '%s\\n' '{ev}'; exec >/dev/null"  # drop the later "stop"
        tid = o.new_task("x", opts)
        st = o.run_task(tid, "x", opts)
        self.assertEqual((st["status"], st["error"]), ("failed", o.TRUNCATED_ERROR))

    def test_H5_streams_large_file_and_skips_other_events(self):
        big = json.dumps({"type": "tool_execution_update", "details": "x" * 200_000}) + "\n"
        f = self.events(*([big] * 200), "not json\n", '{"type": "message_end", broken\n',
                        _ev("stop", "ok"), "[1, 2]\n")  # ~40 MB
        real_loads, calls = o.json.loads, []
        o.json.loads = lambda s, *a, **k: (calls.append(1), real_loads(s, *a, **k))[1]
        orig_read_text = Path.read_text
        Path.read_text = lambda *a, **k: self.fail("parse_events must not read the whole file")
        try:
            text, err, _ = o.parse_events(f)
        finally:
            o.json.loads, Path.read_text = real_loads, orig_read_text
        self.assertEqual((text, err), ("ok", None))
        self.assertEqual(len(calls), 2)  # only lines mentioning "message_end" are parsed


def _pe(type_: str, **fields) -> dict:
    """One pi 1.5.2 JSON-mode event (docs/json.md of the package)."""
    return {"type": type_, **fields}


class GProgress(Base):
    """Issue #14: pi event stream -> live progress / state in status.json."""

    def feed(self, *events: dict) -> o.ProgressTracker:
        t = o.ProgressTracker()
        for ev in events:
            t.feed(ev)
        return t

    def test_G1_turns_tools_tokens(self):
        t = self.feed(_pe("session", version=3), _pe("agent_start"), _pe("turn_start"),
                      _pe("message_start", message={"role": "assistant", "content": []}))
        self.assertEqual((t.state, t.step, t.turns), ("running", "turn 1: model responding", 1))
        t.feed(_pe("message_end", message={"role": "assistant", "stopReason": "toolUse", "content": [],
                                           "usage": {"input": 1500, "output": 20, "cost": {"total": 0.01}}}))
        t.feed(_pe("tool_execution_start", toolCallId="c1", toolName="bash", args={"command": "ls"}))
        t.feed(_pe("tool_execution_start", toolCallId="c2", toolName="read", args={}))
        p = t.snapshot(12.34)
        self.assertEqual((p["step"], p["phase"], p["tools_running"]), ("turn 1: running bash, read", "tool",
                                                                       ["bash", "read"]))
        self.assertEqual(p["tokens"], {"input": 1500, "output": 20, "cost": 0.01, "total": 1520})
        self.assertEqual((p["tool_calls"], p["elapsed_s"]), (2, 12.3))
        t.feed(_pe("tool_execution_end", toolCallId="c1", toolName="bash", isError=True))
        self.assertEqual(t.step, "turn 1: running read")
        t.feed(_pe("tool_execution_end", toolCallId="c2", toolName="read", isError=False))
        self.assertEqual((t.step, t.tool_errors), ("turn 1: waiting for model", 1))
        t.feed(_pe("turn_end", message={}, toolResults=[]))
        t.feed(_pe("turn_start"))
        self.assertEqual((t.turns, t.step), (2, "turn 2: waiting for model"))
        self.assertIn("turns 2, tool calls 2, tokens 1.5k in / 20 out", t.snapshot(0)["line"])

    def test_G2_retry_429_is_retrying_then_running(self):
        t = self.feed(_pe("agent_start"), _pe("turn_start"),
                      _pe("message_end", message={"role": "assistant", "stopReason": "error",
                                                  "errorMessage": '429 "RESOURCE_EXHAUSTED"'}),
                      _pe("turn_end"), _pe("agent_end", messages=[], willRetry=True),
                      _pe("auto_retry_start", attempt=1, maxAttempts=3, delayMs=2000,
                          errorMessage='429 "RESOURCE_EXHAUSTED"'))
        p = t.snapshot(0)
        self.assertEqual((t.state, p["retries"]), ("retrying", 1))
        self.assertEqual(p["retry"], {"attempt": 1, "max_attempts": 3, "delay_ms": 2000,
                                      "error": "429  RESOURCE_EXHAUSTED"})
        self.assertTrue(p["step"].startswith("retrying (1/3) in 2s: 429"), p["step"])
        self.assertNotIn('"', p["line"])  # the CLI wrappers read it with grep/sed
        # pi re-runs the same turn: still retrying, turn count unchanged
        t.feed(_pe("agent_start"))
        t.feed(_pe("turn_start"))
        self.assertEqual((t.state, t.turns, t.step), ("retrying", 1, "retry 1/3: waiting for model"))
        t.feed(_pe("message_end", message={"role": "assistant", "stopReason": "stop", "content": []}))
        t.feed(_pe("auto_retry_end", success=True, attempt=1))
        self.assertEqual((t.state, t.snapshot(0)["retry"], t.last_error), ("running", None, None))

    def test_G3_agent_end_is_not_final_agent_settled_is(self):
        t = self.feed(_pe("agent_start"), _pe("turn_start"), _pe("turn_end"),
                      _pe("agent_end", messages=[], willRetry=False))
        self.assertFalse(t.settled)
        self.assertEqual(t.step, "finishing")
        t.feed(_pe("agent_settled", aborted=False))
        self.assertTrue(t.settled)
        self.assertEqual((t.phase, t.step), ("settled", "agent finished"))
        t = self.feed(_pe("agent_settled", aborted=True))
        self.assertEqual((t.step, t.snapshot(0)["aborted"]), ("aborted", True))

    def test_G4_retries_exhausted_and_compaction(self):
        t = self.feed(_pe("auto_retry_start", attempt=3, maxAttempts=3, delayMs=8000, errorMessage="429"),
                      _pe("auto_retry_end", success=False, attempt=3, finalError="429 quota"))
        self.assertEqual((t.state, t.step, t.last_error), ("running", "retries exhausted: 429 quota", "429 quota"))
        t.feed(_pe("compaction_start", reason="overflow"))
        self.assertEqual(t.step, "compacting context (overflow)")

    def test_G5_line_filter_skips_irrelevant_events(self):
        t = o.ProgressTracker()
        big = json.dumps({"type": "tool_execution_update", "toolCallId": "c", "partialResult": "x" * 10_000})
        self.assertFalse(o.feed_event_line(t, big.encode()))
        self.assertFalse(o.feed_event_line(t, b'{"type":"turn_start", broken'))
        self.assertFalse(o.feed_event_line(t, b"not json"))
        self.assertTrue(o.feed_event_line(t, b'{"type":"turn_start"}'))
        self.assertEqual(t.turns, 1)

    def test_G6_tail_reads_only_complete_lines(self):
        f = self.tmp / "ev.jsonl"
        f.write_bytes(b'{"type":"a"}\n{"type":')
        tail = o.EventTail(f)
        self.assertEqual(tail.lines(), [b'{"type":"a"}'])
        with open(f, "ab") as fh:
            fh.write(b'"b"}\n')
        self.assertEqual(tail.lines(), [b'{"type":"b"}'])
        self.assertEqual(tail.lines(final=True), [])

    def test_G7_run_task_shows_progress_while_running(self):
        saved = o.PROGRESS_POLL
        o.PROGRESS_POLL = 0.05
        self.addCleanup(setattr, o, "PROGRESS_POLL", saved)
        flag = self.tmp / "go"
        evs = [_pe("agent_start"), _pe("turn_start"),
               _pe("tool_execution_start", toolCallId="c1", toolName="bash", args={})]
        retry = [_pe("tool_execution_end", toolCallId="c1", toolName="bash", isError=False),
                 _pe("auto_retry_start", attempt=1, maxAttempts=3, delayMs=1000, errorMessage="429 quota")]
        done = [_pe("auto_retry_end", success=True, attempt=1), _pe("agent_end", messages=[], willRetry=False),
                _pe("agent_settled", aborted=False)]
        emit = lambda evs: "".join(f"printf '%s\\n' '{json.dumps(e)}'\n" for e in evs)
        wait = lambda n: f"while [ ! -e {flag}{n} ]; do sleep 0.05; done\n"
        os.environ["FAKE_PI_SCRIPT"] = emit(evs) + wait(1) + emit(retry) + wait(2) + emit(done)
        opts = self.opts()
        tid = o.new_task("x", opts)
        self.assertEqual(self.status(tid)["state"], "queued")
        th = threading.Thread(target=o.run_task, args=(tid, "x", opts))
        th.start()

        def until(pred, what):
            end = time.monotonic() + 20
            while time.monotonic() < end:
                try:
                    st = self.status(tid)
                except (OSError, ValueError):
                    st = {}
                if pred(st):
                    return st
                time.sleep(0.05)
            self.fail(f"timed out waiting for {what}: {st}")

        st = until(lambda s: (s.get("progress") or {}).get("step") == "turn 1: running bash", "tool step")
        self.assertEqual((st["status"], st["state"]), ("running", "running"))
        self.assertEqual(st["progress"]["tools_running"], ["bash"])
        Path(f"{flag}1").touch()
        st = until(lambda s: s.get("state") == "retrying", "retrying")
        self.assertEqual(st["status"], "running")  # old vocabulary for existing pollers
        self.assertEqual(st["progress"]["retry"]["error"], "429 quota")
        Path(f"{flag}2").touch()
        th.join(30)
        st = self.status(tid)
        self.assertEqual((st["status"], st["state"]), ("done", "done"), st)
        self.assertEqual((st["progress"]["step"], st["progress"]["turns"], st["progress"]["tool_calls"]),
                         ("done", 1, 1))
        self.assertTrue(st["progress"]["settled"])


def _tar(members: list[tuple[tarfile.TarInfo, bytes | None]]) -> io.BytesIO:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as t:
        for info, data in members:
            t.addfile(info, io.BytesIO(data) if data is not None else None)
    buf.seek(0)
    return buf


def _file(name: str, data: bytes) -> tuple[tarfile.TarInfo, bytes]:
    info = tarfile.TarInfo(name)
    info.size = len(data)
    return info, data


def _link(name: str, target: str) -> tuple[tarfile.TarInfo, None]:
    info = tarfile.TarInfo(name)
    info.type, info.linkname = tarfile.SYMTYPE, target
    return info, None


class C10Links(Base):
    def test_C10_outside_links_skipped_with_warning(self):
        buf = _tar([_file("ok.txt", b"ok"), _link("abs", "/etc/passwd"),
                    _link("out", "../../outside"), _link("in", "ok.txt")])
        warnings: list[str] = []
        uid = o.save_upload(buf, 0, None, warnings)
        dest = self.data / "uploads" / uid
        self.assertEqual((dest / "ok.txt").read_text(), "ok")
        self.assertTrue((dest / "in").is_symlink())
        self.assertFalse(os.path.lexists(dest / "abs"))
        self.assertFalse(os.path.lexists(dest / "out"))
        self.assertEqual(len(warnings), 2, warnings)

    def test_C10_path_traversal_still_rejected(self):
        with self.assertRaises(o.TaskError):
            o.save_upload(_tar([_file("../evil.txt", b"x")]), 0, None, [])
        self.assertFalse((self.data / "evil.txt").exists())
        self.assertEqual(list((self.data / "uploads").iterdir()), [])  # failed upload removed
        # The data filter strips a leading '/' from regular members: lands inside dest.
        uid = o.save_upload(_tar([_file("/abs.txt", b"x")]), 0, None, [])
        self.assertTrue((self.data / "uploads" / uid / "abs.txt").is_file())


class I3Compose(Base):
    def test_I3_orchestrator_healthcheck_and_depends_on(self):
        text = (REPO / "docker-compose.yml").read_text()
        orch = text[text.index("  orchestrator:"):text.index("  sandbox-image:")]
        self.assertIn("http://127.0.0.1:3000/health", orch)
        self.assertRegex(orch, r"depends_on:\n      gateway:\n        condition: service_started")


def _tar_bytes(src: Path, extra: list[tuple[tarfile.TarInfo, bytes | None]] = ()) -> bytes:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as t:
        t.add(src, arcname=".")
        for info, data in extra:
            t.addfile(info, io.BytesIO(data) if data is not None else None)
    return buf.getvalue()


def _ino(p: Path) -> tuple[int, int]:
    st = os.lstat(p)
    return st.st_dev, st.st_ino


class P2LivePush(Base):
    """Issue #8: the user's edits during `chat --live` reach /sandbox/work (3-way, safe)."""

    def setUp(self) -> None:
        super().setUp()
        self.name = "chat-push"
        self.work = self.make_box(self.name)
        self.tdir = self.tmp / "task"
        (self.tdir / "input").mkdir(parents=True)
        self.log = self.tdir / "stderr.log"
        for rel, text in (("a.txt", "a0"), ("d/b.txt", "b0"), ("gone.txt", "g0")):
            for root in (self.tdir / "input", self.work):
                (root / rel).parent.mkdir(parents=True, exist_ok=True)
                (root / rel).write_text(text)
        self.snaps = o.LiveSnapshots(self.tdir)
        self.snaps.start(self.tdir / "input")
        self.n = 0

    def batch(self, rows: list[tuple[str, str, str | None, str | None]]) -> Path:
        """rows: (op, path, new content, base content) -> push/<n>/ as ./agent writes it."""
        self.n += 1
        b = self.tdir / "push" / f".tmp-{self.n:06d}"
        for op, rel, new, base in rows:
            for sub, text in (("new", new), ("base", base)):
                if text is not None:
                    (b / sub / rel).parent.mkdir(parents=True, exist_ok=True)
                    (b / sub / rel).write_text(text)
        b.mkdir(parents=True, exist_ok=True)
        (b / "rows").write_text("".join(f"{op}\t{rel}\n" for op, rel, _, _ in rows))
        final = b.with_name(f"{self.n:06d}")
        b.rename(final)
        return final

    def result(self) -> dict[str, str]:
        f = self.tdir / "push" / f"{self.n:06d}.result"
        return {line.split("\t", 1)[1]: line.split("\t", 1)[0] for line in f.read_text().splitlines()}

    def test_P2_push_applies_merges_and_marks_echo(self):
        (self.work / "d" / "b.txt").write_text("agent")  # the agent edited b meanwhile
        b = self.batch([("M", "a.txt", "mine", "a0"), ("A", "new/n.txt", "n", None),
                        ("M", "d/b.txt", "mine-b", "b0"), ("D", "gone.txt", None, "g0"),
                        ("M", "same.txt", "s", "s")])
        self.assertEqual(o.apply_pushes(self.name, self.tdir, self.snaps, self.log), 1)
        self.assertFalse(b.exists(), "batch not removed")
        self.assertEqual(self.result(), {"a.txt": "ok", "new/n.txt": "ok", "d/b.txt": "conflict",
                                         "gone.txt": "ok", "same.txt": "same"})
        self.assertEqual((self.work / "a.txt").read_text(), "mine")
        self.assertEqual((self.work / "new" / "n.txt").read_text(), "n")
        self.assertEqual((self.work / "d" / "b.txt").read_text(), "agent", "agent edit overwritten")
        self.assertFalse((self.work / "gone.txt").exists())
        self.assertEqual(sorted(p.name for p in self.work.iterdir()), ["a.txt", "d", "new"])
        self.assertFalse(list(self.box(self.name).glob("sandbox/.push-*")), "blob left in sandbox")

        # Second edit of a.txt while the wrapper's base is still the old one: the sandbox
        # holds the first push, which counts as an accepted state.
        self.batch([("M", "a.txt", "mine2", "a0")])
        o.apply_pushes(self.name, self.tdir, self.snaps, self.log)
        self.assertEqual(self.result(), {"a.txt": "ok"})
        self.assertEqual((self.work / "a.txt").read_text(), "mine2")

        # The next snapshot carries the user's own edits back: they are listed as echo,
        # the agent's b.txt edit is not.
        self.assertTrue(o.pull_work(self.name, self.tdir, log=self.log, quiet=True))
        self.assertTrue(self.snaps.snapshot(self.tdir / "work"))
        live = self.tdir / "live"
        echo = (live / "000001.echo").read_text().splitlines()
        self.assertEqual(sorted(echo), ["a.txt", "gone.txt", "new/n.txt"])
        self.assertIn("M\td/b.txt", (live / "000001.changes").read_text())

        # The agent then edits a.txt: a real change again, no longer an echo.
        (self.work / "a.txt").write_text("agent-a")
        self.assertTrue(o.pull_work(self.name, self.tdir, log=self.log, quiet=True))
        self.assertTrue(self.snaps.snapshot(self.tdir / "work"))
        self.assertFalse((live / "000002.echo").exists())
        self.assertNotIn("a.txt", self.snaps.pushed)
        self.assertIn("push chat-push batch 000001: 3 written, 1 conflicts", self.log.read_text())

    def test_P2_unsafe_rows_refused_and_sandbox_links_not_followed(self):
        outside = self.tmp / "outside"
        outside.mkdir()
        (self.work / "ln").symlink_to(outside)
        (self.work / "sub").mkdir()
        (self.work / "sub" / "f").symlink_to(outside / "x")
        b = self.batch([("A", ".git/config", "x", None), ("A", "../esc", "x", None),
                        ("A", "ln/x", "x", None), ("A", "sub/f", "x", None), ("D", "a.txt", None, None)])
        (b / "new" / "lnk").symlink_to(outside / "secret")
        with open(b / "rows", "a") as f:
            f.write("A\tlnk\nX\tbad-op\n")
        o.apply_pushes(self.name, self.tdir, self.snaps, self.log)
        res = self.result()
        for p in (".git/config", "../esc", "a.txt", "lnk", "bad-op"):
            self.assertEqual(res.get(p), "refused", (p, res))
        self.assertEqual(res.get("ln/x"), "conflict")
        self.assertEqual(res.get("sub/f"), "conflict")
        self.assertEqual(list(outside.iterdir()), [], "wrote through a sandbox symlink")
        self.assertEqual((self.work / "a.txt").read_text(), "a0")

    def test_P2_sandbox_failure_answers_batch(self):
        self.batch([("M", "a.txt", "mine", "a0")])
        os.environ["FAKE_FAIL"] = "PUSH"  # any exec whose arguments contain the blob path
        with unittest.mock.patch.object(o, "PUSH_APPLY", o.PUSH_APPLY + "\n# PUSH\n"):
            o.apply_pushes(self.name, self.tdir, self.snaps, self.log)
        os.environ.pop("FAKE_FAIL")
        self.assertEqual(self.result(), {"a.txt": "error"})
        self.assertEqual((self.work / "a.txt").read_text(), "a0")
        self.assertFalse((self.tdir / "push" / "000001").exists())


class P3LivePushRoundTrip(Base):
    """Issue #8 end to end: the real ./agent live loop and the real orchestrator side."""

    def test_P3_user_edit_reaches_sandbox_and_agent_edit_reaches_workspace(self):
        task_id = "0123456789ab"
        name = f"chat-{task_id}"
        work = self.make_box(name)
        tdir = self.data / "tasks" / task_id
        ws = self.tmp / "ws"
        for root in (tdir / "input", work, ws):
            root.mkdir(parents=True, exist_ok=True)
            (root / "a.txt").write_text("a0")
            (root / "b.txt").write_text("b0")
        snaps = o.LiveSnapshots(tdir)
        snaps.start(tdir / "input")
        env = dict(os.environ, AGENT_RESULTS_DIR=str(self.data), AGENT_LIVE_INTERVAL="0.1",
                   AGENT_LIVE_DRAIN="30")
        loop = subprocess.Popen([str(REPO / "agent"), "_live-sync", task_id, str(ws)], env=env,
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL)

        def tick() -> None:  # one mirror round of the orchestrator
            o.apply_pushes(name, tdir, snaps, tdir / "stderr.log")
            if o.pull_work(name, tdir, log=tdir / "stderr.log", quiet=True):
                snaps.snapshot(tdir / "work")

        def until(cond, what: str) -> None:
            for _ in range(100):
                tick()
                if cond():
                    return
                time.sleep(0.1)
            self.fail(f"timed out waiting for {what}; log: {(tdir / 'live-sync.log').read_text()}")

        try:
            until(lambda: (tdir / ".push-scan" / "prev").exists(), "the first push round")
            time.sleep(0.2)
            (ws / "a.txt").write_text("user")              # the user edits a.txt ...
            (work / "b.txt").write_text("agent")           # ... while the agent edits b.txt
            until(lambda: (work / "a.txt").read_text() == "user" and (ws / "b.txt").read_text() == "agent",
                  "both edits to cross over")
            (ws / "a.txt").write_text("user2")             # edited again: never clobbered by the echo
            until(lambda: (work / "a.txt").read_text() == "user2", "the second edit")
            for _ in range(5):
                tick()
                time.sleep(0.1)
        finally:
            snaps.done()
            out = loop.communicate(timeout=60)[0].decode()
        self.assertEqual(loop.returncode, 0, out)
        self.assertEqual((ws / "a.txt").read_text(), "user2")
        self.assertEqual((ws / "b.txt").read_text(), "agent")
        self.assertEqual(sorted(p.name for p in ws.iterdir()), ["a.txt", "b.txt"], "conflict copies written")
        self.assertIn("0 conflicts, 0 failed; 2 of your edits sent to the agent", out)


class QPreflight(Base):
    SPEC = {"refined_prompt": "Goal: create hello.py that prints hi.", "scope": "hello.py only",
            "out_of_scope": "", "done_criteria": ["python3 hello.py prints hi"], "limits": "2 fix rounds",
            "assumptions": ["python 3"], "questions": [
                {"question": "Python or shell?", "default": "Python"},
                {"question": "Add a test?", "default": "no"},
                "Commit?", {"question": "fourth (dropped)", "default": "x"}]}

    def reply(self, text: str) -> None:
        """Fake pi answers `text` as its only (last) assistant message."""
        ev = self.tmp / "reply.jsonl"
        ev.write_text(_ev("stop", text))
        os.environ["FAKE_PI_SCRIPT"] = f"cat '{ev}'; exec >/dev/null"  # drop the fake's own reply

    def run_preflight(self, tid: str, answers: str, prompt: str = "make hello"):
        out = io.StringIO()
        return o.preflight(tid, prompt, self.opts(), inp=io.StringIO(answers), out=out), out.getvalue()

    def test_Q1_parse_tolerates_fence_and_caps_questions(self):
        spec = o.parse_preflight("Sure:\n```json\n" + json.dumps(self.SPEC) + "\n```")
        self.assertEqual(len(spec["questions"]), o.PREFLIGHT_MAX_QUESTIONS)
        self.assertEqual(spec["questions"][2], {"question": "Commit?", "default": ""})
        self.assertEqual(spec["done_criteria"], ["python3 hello.py prints hi"])
        for bad in ("no json here", "[1, 2]", json.dumps({"scope": "x"})):
            with self.assertRaises(o.TaskError):
                o.parse_preflight(bad)

    def test_Q2_confirmed_preflight_becomes_run_prompt(self):
        tid = os.urandom(6).hex()
        src = self.tmp / "in"
        (src / "pkg").mkdir(parents=True)
        (src / "pkg" / "a.py").write_text("x")
        with tarfile.open(self.tmp / "in.tar", "w") as t:
            t.add(src, arcname=".")
        with open(self.tmp / "in.tar", "rb") as f:
            o.stage_input(tid, f)
        self.reply(json.dumps(self.SPEC))
        # Q1: Enter = default, Q2: own answer, Q3: Enter (no default), then a note, then yes.
        d, shown = self.run_preflight(tid, "\nyes please\n\ne\nkeep it tiny\ny\n")
        self.assertIn("Goal: create hello.py", shown)
        self.assertFalse(self.box(f"pre-{tid}").exists(), "preflight sandbox not deleted")
        req = json.loads((self.fake / "pi-args.jsonl").read_text().splitlines()[-1])[-1]
        self.assertIn("PREFLIGHT MODE", req)
        self.assertIn("pkg/a.py", req)
        data = json.loads((d / "preflight.json").read_text())
        self.assertEqual([a["answer"] for a in data["answers"]], ["Python", "yes please", "(no answer)"])
        self.assertEqual(data["note"], "keep it tiny")
        final = data["prompt"]
        for part in (o.PREFLIGHT_HEADING, "Goal: create hello.py", "<<<\nmake hello\n>>>",
                     "A: yes please", "Note from the user: keep it tiny", "python3 hello.py prints hi"):
            self.assertIn(part, final)
        # `run --task-id` adopts it: the task prompt is the confirmed one, the dir moves along.
        os.environ["FAKE_PI_SCRIPT"] = "true"
        proc = self.cli("run", "make hello", "--task-id", tid)
        out, err = proc.communicate(timeout=60)
        self.assertEqual(proc.returncode, 0, err.decode()[-2000:])
        tdir = self.data / "tasks" / tid
        self.assertEqual((tdir / "prompt.txt").read_text(), final)
        self.assertTrue((tdir / "preflight" / "preflight.json").is_file())
        self.assertFalse(o.preflight_dir(tid).exists())
        self.assertTrue(self.status(tid).get("preflight"))
        self.assertEqual(json.loads((self.fake / "pi-args.jsonl").read_text().splitlines()[-1])[-1], final)

    def test_Q3_cancel_and_mismatched_prompt(self):
        tid = os.urandom(6).hex()
        self.reply(json.dumps(self.SPEC))
        with self.assertRaises(o.PreflightCancelled):
            self.run_preflight(tid, "\n\n\nn\n")
        with self.assertRaises(o.PreflightCancelled):  # input closed mid-way
            self.run_preflight(tid, "\n")
        self.run_preflight(tid, "\n\n\ny\n")
        with self.assertRaises(o.TaskError):
            o.adopt_preflight(tid, "a different prompt")
        self.assertIsNone(o.adopt_preflight(os.urandom(6).hex(), "make hello"))

    def test_Q4_failed_pass_offers_original_prompt(self):
        tid = os.urandom(6).hex()
        self.reply("not json")
        d, shown = self.run_preflight(tid, "\n")
        self.assertIsNone(d)
        self.assertIn("not a JSON object", shown)
        self.assertFalse(o.preflight_dir(tid).exists())
        with self.assertRaises(o.PreflightCancelled):
            self.run_preflight(tid, "n\n")
        self.reply(json.dumps(self.SPEC))  # a good reply, but the sandbox setup fails
        os.environ["FAKE_FAIL"] = "mkdir"
        d, shown = self.run_preflight(tid, "y\n")
        self.assertIsNone(d)
        self.assertIn("Run with the original prompt", shown)

    def test_Q5_reaper_keeps_live_preflight_and_reaps_dead_one(self):
        live, dead = os.urandom(6).hex(), os.urandom(6).hex()
        for tid, owner in ((live, o.owner_marker()), (dead, {"pid": 1, "start": "0", "boot": "x"})):
            self.make_box(f"pre-{tid}")
            o.preflight_dir(tid).mkdir(parents=True)
            (o.preflight_dir(tid) / "owner.json").write_text(json.dumps(owner))
        self.assertEqual(o.reap_sandboxes(), [f"pre-{dead}"])
        self.assertTrue(self.box(f"pre-{live}").exists())

    def test_Q6_non_utf8_input_is_refused_not_a_crash(self):
        # Issue #21: a non-UTF-8 console leaves lone surrogates ("\udcc3" for byte 0xC3) in
        # argv / TTY input; writing them as UTF-8 crashed preflight after all the questions.
        bad = "s\udcc3a"
        self.assertFalse(o.is_utf8(bad))
        with self.assertRaises(o.TaskError):
            o.new_task(bad, self.opts())
        # A bad answer is asked again, the good one is kept and preflight.json is written.
        tid = os.urandom(6).hex()
        self.reply(json.dumps(self.SPEC))
        d, shown = self.run_preflight(tid, f"{bad}\nsửa\n\n\ny\n", prompt="sửa hello")
        self.assertIn("not valid UTF-8", shown)
        data = json.loads((d / "preflight.json").read_text(encoding="utf-8"))
        self.assertEqual(data["answers"][0]["answer"], "sửa")
        # CLI: the bad argv byte gives a short error, no traceback, nothing created.
        for cmd in ("run", "preflight"):
            tid = os.urandom(6).hex()
            proc = self.cli(cmd, bad, "--task-id", tid)
            _, err = proc.communicate(timeout=60)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("not valid UTF-8", err.decode())
            self.assertNotIn("Traceback", err.decode())
            self.assertFalse((self.data / "tasks" / tid).exists())


class RTextOutput(Base):
    def test_R1_text_format_is_readable_and_quiet(self):
        os.environ["FAKE_PI_SCRIPT"] = "echo hi > hello.py"
        tid = os.urandom(6).hex()
        proc = self.cli("run", "make hello", "--task-id", tid, "--format", "text", "--no-color")
        out, err = proc.communicate(timeout=60)
        out, err = out.decode(), err.decode()
        self.assertEqual(proc.returncode, 0, err[-2000:])
        self.assertNotIn("+ openshell", err, "command traces should go to orchestrator.log")
        self.assertIn(f"task {tid} · default profile", err)
        self.assertFalse(out.lstrip().startswith("{"), out)
        for part in ("✓ done", "fake done", "Files changed in the workspace (1)", "  A  hello.py",
                     f"results/tasks/{tid}/work/"):
            self.assertIn(part, out)
        self.assertNotIn("\033[", out)
        log = (self.data / "tasks" / tid / "orchestrator.log").read_text()
        self.assertIn("+ openshell sandbox create", log)
        # default stays JSON for scripts
        proc = self.cli("run", "make hello", "--task-id", os.urandom(6).hex())
        out, _ = proc.communicate(timeout=60)
        self.assertEqual(json.loads(out)["status"], "done")

    def test_R2_render_failed_result(self):
        tdir = self.data / "tasks" / "abcabcabcabc"
        tdir.mkdir(parents=True)
        st = {"id": "abcabcabcabc", "status": "failed", "error": "LLM error: 429 quota",
              "summary": "## Result\nNot done.", "progress": {"elapsed_s": 75, "turns": 2},
              "usage": {"input": 12345, "output": 67}}
        text = o.render_result(st, tdir, o.Style(False))
        for part in ("✗ failed · 1m 15s · 2 turns · 12.3k tokens in / 67 out", "error: LLM error: 429 quota",
                     "\nResult\nNot done."):
            self.assertIn(part, text)
        self.assertNotIn("Files changed", text)  # no changes.txt: the run failed early
        self.assertIn("\033[1;31m", o.render_result(st, tdir, o.Style(True)))


class FakeTTY:
    def isatty(self) -> bool:
        return True


class P1IncrementalPull(Base):
    """C: incremental pull with hard-link dedup, A: .git never pulled."""

    def setUp(self) -> None:
        super().setUp()
        self.name = "chat-incr"
        self.work = self.make_box(self.name)
        self.tdir = self.tmp / "task"
        self.tdir.mkdir()

    def pull(self) -> None:
        self.assertTrue(o.pull_work(self.name, self.tdir, log=self.tdir / "stderr.log"),
                        (self.tdir / "stderr.log").read_text() if (self.tdir / "stderr.log").exists() else "")

    def gen(self) -> int:
        return json.loads((self.tdir / ".pull-gen").read_text())["gen"]

    def files(self, root: Path) -> dict[str, str]:
        return {p: f.read_text() for p, f in o.tree_files(root).items()}

    def seed(self) -> None:
        w = self.work
        (w / "d").mkdir()
        (w / "sub" / "x").mkdir(parents=True)
        (w / "empty").mkdir()
        (w / ".git").mkdir()
        (w / "node_modules").mkdir()
        (w / "a.txt").write_text("a1")
        (w / "d" / "b.txt").write_text("b")
        (w / "keep.txt").write_text("keep")
        (w / "sub" / "x" / "y.txt").write_text("y")
        (w / ".git" / "HEAD").write_text("ref")
        (w / "node_modules" / "m.js").write_text("m")
        (w / "ln").symlink_to("a.txt")

    def test_P1_incremental_reuses_inodes_and_applies_changes(self):
        self.seed()
        self.pull()  # no state yet: full pull, gen 0
        work = self.tdir / "work"
        self.assertEqual(self.gen(), 0)
        self.assertEqual(self.files(work), {"a.txt": "a1", "d/b.txt": "b", "keep.txt": "keep", "sub/x/y.txt": "y"})
        self.assertFalse((work / ".git").exists(), ".git pulled back")
        self.assertFalse((work / "node_modules").exists())
        b_ino = _ino(work / "d" / "b.txt")
        old_a = self.tmp / "old-a"
        os.link(work / "a.txt", old_a)  # another name for the pulled inode: must never change

        w = self.work
        (w / "a.txt").write_text("a2")
        (w / "new.txt").write_text("new")
        (w / "keep.txt").unlink()
        (w / "sub").rename(w / "moved")  # files inside keep their ctime
        (w / ".git" / "HEAD").write_text("changed")
        self.pull()
        self.assertEqual(self.gen(), 1)
        self.assertEqual(self.files(work), {"a.txt": "a2", "d/b.txt": "b", "new.txt": "new",
                                            "moved/x/y.txt": "y"})
        self.assertEqual(_ino(work / "d" / "b.txt"), b_ino, "unchanged file re-transferred")
        self.assertEqual(old_a.read_text(), "a1", "wrote through a hard link")
        self.assertTrue((work / "ln").is_symlink())
        self.assertEqual(os.readlink(work / "ln"), "a.txt")
        self.assertTrue((work / "empty").is_dir())
        self.assertFalse((work / ".git").exists())
        changed = (self.box(self.name) / "sandbox" / ".pull" / "1.changed").read_bytes().split(b"\0")
        self.assertIn(b"./a.txt", changed)
        self.assertIn(b"./new.txt", changed)
        self.assertIn(b"./moved/x/y.txt", changed)
        self.assertNotIn(b"./d/b.txt", changed)
        self.assertFalse(any(b".git" in c or b"node_modules" in c for c in changed), changed)
        state = sorted(p.name for p in (self.box(self.name) / "sandbox" / ".pull").iterdir())
        self.assertEqual(state, ["0.list", "0.stamp", "1.changed", "1.list", "1.stamp"])

        a_ino = _ino(work / "a.txt")
        self.pull()  # nothing changed: everything reused
        self.assertEqual(self.gen(), 2)
        self.assertEqual(_ino(work / "a.txt"), a_ino)
        self.assertEqual((self.box(self.name) / "sandbox" / ".pull" / "2.changed").read_bytes(), b"")
        self.assertEqual(self.files(work), {"a.txt": "a2", "d/b.txt": "b", "new.txt": "new",
                                            "moved/x/y.txt": "y"})

    def test_P1_falls_back_to_full_pull(self):
        self.seed()
        self.pull()
        work = self.tdir / "work"
        expect = self.files(work)
        with self.subTest("local file missing"):
            (work / "d" / "b.txt").unlink()  # local state no longer matches gen 0
            self.pull()
            self.assertEqual(self.files(work), expect)
            self.err.flush()
            self.assertIn("falling back to a full pull", (self.tmp / "orchestrator-stderr.log").read_text())
        with self.subTest("sandbox state missing"):
            shutil.rmtree(self.box(self.name) / "sandbox" / ".pull")
            (self.work / "z.txt").write_text("z")
            self.pull()
            self.assertEqual(self.files(work), {**expect, "z.txt": "z"})
        with self.subTest("state of another sandbox"):
            (self.tdir / ".pull-gen").write_text(json.dumps({"sandbox": "chat-other", "gen": 5}))
            self.pull()
            self.assertEqual(self.files(work), {**expect, "z.txt": "z"})
            self.assertEqual(self.gen(), 0)

    def test_P1_quiet_pull_logs_only_and_never_reads_stdin(self):
        """Issue #6: the chat mirror must not print over pi's TUI nor share its stdin."""
        log = self.tdir / "stderr.log"
        calls = []
        real_popen = o.subprocess.Popen

        def spy(args, *a, **kw):
            if args and args[0] == "openshell":
                calls.append(kw.get("stdin"))
            return real_popen(args, *a, **kw)

        self.seed()
        with unittest.mock.patch.object(o.subprocess, "Popen", spy):
            self.assertTrue(o.pull_work(self.name, self.tdir, log=log, quiet=True))
            (self.work / "a.txt").write_text("a2")
            self.assertTrue(o.pull_work(self.name, self.tdir, log=log, quiet=True))  # incremental
            (self.tdir / "work" / "d" / "b.txt").unlink()  # forces the full-pull fallback
            self.assertTrue(o.pull_work(self.name, self.tdir, log=log, quiet=True))
            self.assertTrue(o.pull_dir(self.name, self.tmp / "sess", log=log, quiet=True))
            self.assertFalse(o.pull_dir("chat-missing", self.tmp / "gone", log=log, quiet=True))
        self.err.flush()
        self.assertNotIn("+ pull", (self.tmp / "orchestrator-stderr.log").read_text())
        text = log.read_text()
        self.assertIn("changed path(s)", text)
        self.assertIn("falling back to a full pull", text)
        self.assertIn("+ pull chat-missing:/sandbox/work failed", text)
        self.assertTrue(calls)
        self.assertTrue(all(c == subprocess.DEVNULL for c in calls), calls)

    def test_P1_symlinked_dir_in_previous_pull_is_not_followed(self):
        self.seed()
        self.pull()
        work = self.tdir / "work"
        outside = self.tmp / "outside"
        outside.mkdir()
        (outside / "b.txt").write_text("secret")
        shutil.rmtree(work / "d")
        (work / "d").symlink_to(outside)  # tampered previous pull: d -> outside
        self.pull()  # incremental refuses (d is not a real dir), full pull restores
        self.assertFalse((work / "d").is_symlink())
        self.assertEqual((work / "d" / "b.txt").read_text(), "b")

    def test_P1_failed_pull_keeps_work(self):
        self.seed()
        self.pull()
        os.environ["FAKE_FAIL"] = "sort -z"  # every pull script fails in the sandbox
        self.assertFalse(o.pull_work(self.name, self.tdir, log=self.tdir / "stderr.log"))
        self.assertEqual(self.files(self.tdir / "work")["a.txt"], "a1")
        self.assertEqual(self.gen(), 0)


class A1GitBaseline(Base):
    def setUp(self) -> None:
        super().setUp()
        if not shutil.which("git"):
            self.skipTest("git not installed")

    def test_A1_workspace_is_a_repo_and_git_never_returns(self):
        src = self.tmp / "in"
        src.mkdir()
        (src / "in.txt").write_text("data")
        tid = os.urandom(6).hex()
        o.stage_input(tid, io.BytesIO(_tar_bytes(src)))
        os.environ["FAKE_PI_SCRIPT"] = (
            'echo new > new.txt; git log --format=%s > "$HOME/artifacts/gitlog.txt"; '
            'git status --porcelain > "$HOME/artifacts/status.txt"; '
            'mkdir sub && git -C sub init -q && echo s > sub/s.txt')
        opts = self.opts()
        o.new_task("x", opts, task_id=tid)
        st = o.run_task(tid, "x", opts)
        self.assertEqual(st["status"], "done", st)
        tdir = self.data / "tasks" / tid
        self.assertEqual((tdir / "artifacts" / "gitlog.txt").read_text(), "workspace snapshot (before task)\n")
        self.assertEqual((tdir / "artifacts" / "status.txt").read_text(), "?? new.txt\n")
        self.assertEqual((tdir / "changes.txt").read_text(), "A\tnew.txt\nA\tsub/s.txt\n")
        self.assertFalse((tdir / "work" / ".git").exists())
        self.assertFalse((tdir / "work" / "sub" / ".git").exists())
        # Generation 0 = input/: the unchanged file was never transferred back.
        self.assertEqual(_ino(tdir / "work" / "in.txt"), _ino(tdir / "input" / "in.txt"))
        self.err.flush()
        log = (self.tmp / "orchestrator-stderr.log").read_text()
        self.assertNotIn("falling back", log)
        self.assertNotIn("warning:", log)

    def test_A1_existing_git_dir_left_alone(self):
        name = "task-gitkeep"
        work = self.make_box(name)
        (work / ".git").mkdir()
        (work / ".git" / "marker").write_text("mine")
        o.sandbox_sh(name, o.GIT_BASELINE)
        self.assertEqual(sorted(p.name for p in (work / ".git").iterdir()), ["marker"])

    def test_A1_write_changes_has_no_git_rows(self):
        tdir = self.data / "tasks" / "bbbbbbbbbbbb"
        for sub in ("input/repo/.git", "work/.git", "work/repo/.git"):
            (tdir / sub).mkdir(parents=True)
        (tdir / "input" / "repo" / ".git" / "config").write_text("c")  # --repo clone
        (tdir / "input" / "repo" / "f.txt").write_text("f")
        (tdir / "work" / "repo" / "f.txt").write_text("f2")
        (tdir / "work" / ".git" / "HEAD").write_text("h")
        (tdir / "work" / "repo" / ".git" / "y").write_text("y")
        counts, _ = o.write_changes(tdir)
        self.assertEqual((tdir / "changes.txt").read_text(), "M\trepo/f.txt\n")
        self.assertEqual(counts, {"A": 0, "M": 1, "D": 0})


class S1Stage(Base):
    def src_tar(self) -> bytes:
        src = self.tmp / "in"
        src.mkdir(exist_ok=True)
        (src / "in.txt").write_text("data")
        return _tar_bytes(src, [_link("abs", "/etc/passwd")])

    def test_S1_stage_cli_then_adopt(self):
        tid = os.urandom(6).hex()
        proc = self.cli("stage", "--task-id", tid, "--input-tar", "-", stdin=subprocess.PIPE)
        _, err = proc.communicate(self.src_tar(), timeout=60)
        self.assertEqual(proc.returncode, 0, err.decode()[-2000:])
        self.assertIn("warning: skipped link 'abs'", err.decode())
        tdir = self.data / "tasks" / tid
        self.assertEqual((tdir / "input" / "in.txt").read_text(), "data")
        self.assertTrue((tdir / ".staged").is_file())
        self.assertFalse((self.data / "uploads").exists())
        self.assertFalse((self.data / ".incoming").exists())
        (tdir / "workspace.path").write_text("/somewhere\n")  # written by ./agent after staging
        o.new_task("", self.opts(), mode="chat", task_id=tid)
        self.assertFalse((tdir / ".staged").exists())
        st = self.status(tid)
        self.assertEqual(st["mode"], "chat")
        self.assertEqual(len(st["upload_warnings"]), 1, st)
        self.assertEqual((tdir / "input" / "in.txt").read_text(), "data")
        with self.assertRaisesRegex(o.TaskError, "already exists"):
            o.new_task("", self.opts(), mode="chat", task_id=tid)
        proc = self.cli("stage", "--task-id", tid, "--input-tar", "-", stdin=subprocess.PIPE)
        _, err = proc.communicate(self.src_tar(), timeout=60)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("already exists", err.decode())

    def test_S1_unstaged_dir_and_bad_tar_rejected(self):
        tid = os.urandom(6).hex()
        (self.data / "tasks" / tid / "input").mkdir(parents=True)  # no .staged marker
        with self.assertRaisesRegex(o.TaskError, "already exists"):
            o.new_task("x", self.opts(), task_id=tid)
        tid2 = os.urandom(6).hex()
        with self.assertRaises(o.TaskError):
            o.stage_input(tid2, _tar([_file("../evil.txt", b"x")]))
        self.assertFalse((self.data / "tasks" / tid2).exists(), "failed stage left a dir")

    def test_S1_run_input_tar_stdin_goes_straight_to_input(self):
        tid = os.urandom(6).hex()
        os.environ["FAKE_PI_SCRIPT"] = "cat in.txt > out.txt"
        proc = self.cli("run", "copy", "--task-id", tid, "--input-tar", "-", stdin=subprocess.PIPE)
        _, err = proc.communicate(self.src_tar(), timeout=60)
        self.assertEqual(proc.returncode, 0, err.decode()[-2000:])
        tdir = self.data / "tasks" / tid
        self.assertFalse((self.data / "uploads").exists())
        self.assertFalse((tdir / ".staged").exists())
        self.assertEqual((tdir / "work" / "out.txt").read_text(), "data")
        self.assertEqual(len(self.status(tid)["upload_warnings"]), 1)

    def test_S1_sweep_removes_abandoned_stage_only(self):
        old_t = time.time() - 25 * 3600
        stale, fresh = os.urandom(6).hex(), os.urandom(6).hex()
        for t in (stale, fresh):
            o.stage_input(t, io.BytesIO(self.src_tar()))
        os.utime(self.data / "tasks" / stale / ".staged", (old_t, old_t))
        real = o.new_task("x", self.opts())
        os.utime(self.data / "tasks" / real / "status.json", (old_t, old_t))
        o.sweep_stale()
        self.assertFalse((self.data / "tasks" / stale).exists())
        self.assertTrue((self.data / "tasks" / fresh).exists())
        self.assertTrue((self.data / "tasks" / real).exists())


class L1LiveChat(Base):
    def chat(self, tid: str, opts: dict, **kw) -> dict:
        with unittest.mock.patch.object(sys, "stdin", FakeTTY()):
            return o.chat_task(tid, opts, **kw)

    def test_L1_live_snapshots_changes_done_and_session_mirror(self):
        o.CHAT_SYNC_SECONDS = 0.2
        src = self.tmp / "in"
        src.mkdir()
        (src / "in.txt").write_text("in")
        (src / "keep.txt").write_text("keep")
        tid = os.urandom(6).hex()
        o.stage_input(tid, io.BytesIO(_tar_bytes(src)))
        tdir = self.data / "tasks" / tid
        os.environ["FAKE_TASK_DIR"] = str(tdir)
        os.environ["FAKE_PI_SCRIPT"] = (
            'exec >/dev/null 2>&1\n'
            'echo s > "$HOME/.pi/sessions/s.jsonl"\n'
            'echo 1 > a.txt; sleep 2\n'
            'echo 2 > a.txt; echo b > b.txt; sleep 2\n'
            'rm in.txt\n'
            'i=0; while [ $i -lt 100 ]; do\n'
            '  if [ -f "$FAKE_TASK_DIR/session/s.jsonl" ]; then echo seen > seen.txt; break; fi\n'
            '  sleep 0.1; i=$((i + 1)); done\n')
        opts = self.opts()
        o.new_task("", opts, mode="chat", task_id=tid)
        st = self.chat(tid, opts, live=True)
        self.assertEqual(st["status"], "done", st)
        live = tdir / "live"
        final = int((live / "DONE").read_text())
        self.assertGreaterEqual(final, 2, sorted(p.name for p in live.iterdir()))
        self.assertEqual(sorted(p.name for p in live.iterdir()),
                         sorted(["DONE", "000000"] + [f"{k:06d}" for k in range(1, final + 1)]
                                + [f"{k:06d}.changes" for k in range(1, final + 1)]))
        self.assertEqual(o.tree_files(live / "000000").keys(), {"in.txt", "keep.txt"})
        for k in range(1, final + 1):
            rows, _, _, _ = o.change_rows(live / f"{k - 1:06d}", live / f"{k:06d}")
            self.assertTrue(rows)
            self.assertEqual((live / f"{k:06d}.changes").read_text(), o.format_rows(rows), k)
        last = live / f"{final:06d}"
        self.assertEqual({p: f.read_text() for p, f in o.tree_files(last).items()},
                         {"a.txt": "2\n", "b.txt": "b\n", "keep.txt": "keep", "seen.txt": "seen\n"})
        self.assertEqual(o.tree_files(last).keys(), o.tree_files(tdir / "work").keys())
        self.assertEqual(_ino(last / "keep.txt"), _ino(tdir / "input" / "keep.txt"), "snapshot copied data")
        self.assertTrue((tdir / "session" / "s.jsonl").exists())
        self.err.flush()
        log = (self.tmp / "orchestrator-stderr.log").read_text()
        self.assertNotIn("falling back", log)
        self.assertRegex(log, r"changed path\(s\), \d+ reused")

    def test_L1_done_written_when_chat_fails_early(self):
        o.OP_TIMEOUT = 1
        os.environ["FAKE_HANG"] = "create"
        opts = self.opts()
        tid = o.new_task("", opts, mode="chat")
        st = self.chat(tid, opts, live=True)
        self.assertEqual(st["status"], "error")
        self.assertEqual(int((self.data / "tasks" / tid / "live" / "DONE").read_text()), 0)


class R1Resume(Base):
    def finished_chat(self) -> str:
        opts = o.resolve_options(None, None, "gemini-4-argon", "high")
        os.environ["FAKE_PI_SCRIPT"] = 'echo v1 > x.txt; echo old > "$HOME/.pi/sessions/old.jsonl"'
        tid = o.new_task("first", opts, mode="chat")
        st = o.run_task(tid, "first", opts)  # stands in for the interactive run
        self.assertEqual(st["status"], "done", st)
        return tid

    def main(self, *argv: str) -> int | str | None:
        saved = {s: signal.getsignal(s) for s in (signal.SIGTERM, signal.SIGHUP)}
        try:
            with unittest.mock.patch.object(sys, "argv", ["orchestrator.py", *argv]), \
                    unittest.mock.patch.object(sys, "stdin", FakeTTY()):
                with self.assertRaises(SystemExit) as cm:
                    o.main()
        finally:
            for s, h in saved.items():
                signal.signal(s, h)
        return cm.exception.code

    def test_R1_inherit_options(self):
        prev = {"profile": "review", "policy": "offline", "provider": "vertex",
                "model": "gemini-4-argon", "thinking": "high"}
        none = dict.fromkeys(o.RESUME_OPTIONS)
        self.assertEqual(o.inherit_options(none, prev), prev)
        self.assertEqual(o.inherit_options({**none, "thinking": "low"}, prev)["thinking"], "low")
        other = o.inherit_options({**none, "provider": "deepseek"}, prev)
        self.assertIsNone(other["model"], "gemini model carried to another provider")

    def test_R1_resume_continues_session_with_previous_files_and_options(self):
        x = self.finished_chat()
        y = os.urandom(6).hex()
        os.environ["FAKE_PI_SCRIPT"] = ('exec >/dev/null 2>&1; ls "$HOME/.pi/sessions" > sess.txt; '
                                        'cat x.txt > seen-x.txt; echo v2 > x.txt')
        self.assertEqual(self.main("chat", "--resume", x, "--task-id", y), 0)
        st = self.status(y)
        self.assertEqual((st["resumed_from"], st["mode"], st["model"], st["thinking"], st["status"]),
                         (x, "chat", "gemini-4-argon", "high", "done"), st)
        ydir = self.data / "tasks" / y
        self.assertEqual((ydir / "work" / "sess.txt").read_text(), "old.jsonl\n")
        self.assertEqual((ydir / "work" / "seen-x.txt").read_text(), "v1\n")
        self.assertEqual((ydir / "input" / "x.txt").read_text(), "v1\n")
        self.assertEqual((ydir / "changes.txt").read_text(), "A\tseen-x.txt\nA\tsess.txt\nM\tx.txt\n")
        self.assertEqual((self.data / "tasks" / x / "work" / "x.txt").read_text(), "v1\n", "X's work changed")
        pi = [json.loads(line) for line in (self.fake / "pi-args.jsonl").read_text().splitlines()][-1]
        self.assertIn("--continue", pi)
        self.assertEqual(pi[pi.index("--model") + 1], "gemini-4-argon")
        self.assertIn("--session-dir", pi)

    def test_R1_resume_uses_staged_workspace_and_explicit_options(self):
        x = self.finished_chat()
        y = os.urandom(6).hex()
        src = self.tmp / "ws"
        src.mkdir()
        (src / "x.txt").write_text("from workspace\n")
        o.stage_input(y, io.BytesIO(_tar_bytes(src)))
        os.environ["FAKE_PI_SCRIPT"] = "exec >/dev/null 2>&1; cat x.txt > seen-x.txt"
        self.assertEqual(self.main("chat", "--resume", x, "--task-id", y, "--model", "gemini-4-hydrogen"), 0)
        st = self.status(y)
        self.assertEqual((st["model"], st["thinking"]), ("gemini-4-hydrogen", "high"))
        self.assertEqual((self.data / "tasks" / y / "work" / "seen-x.txt").read_text(), "from workspace\n")

    def test_R1_resume_rejects_bad_sources(self):
        opts = self.opts()
        review = o.new_task("x", opts, mode="review")
        o.update_status(self.data / "tasks" / review, status="done")
        running = o.new_task("x", opts, mode="chat")
        o.update_status(self.data / "tasks" / running, status="running")
        nosession = o.new_task("x", opts, mode="chat")
        o.update_status(self.data / "tasks" / nosession, status="done")
        for tid, msg in (("0123456789ab", "unknown task"), (review, "only chat/run"),
                         (running, "still running"), (nosession, "no saved session"), ("zz", "12 lowercase")):
            with self.subTest(tid=tid):
                with self.assertRaisesRegex(o.TaskError, msg):
                    o.resume_source(tid)
        y = os.urandom(6).hex()
        code = self.main("chat", "--resume", nosession, "--task-id", y)
        self.assertIn("no saved session", str(code))
        self.assertFalse((self.data / "tasks" / y).exists())


def tearDownModule() -> None:
    shutil.rmtree(_BASE, ignore_errors=True)


if __name__ == "__main__":
    unittest.main()
