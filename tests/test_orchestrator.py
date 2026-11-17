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
                                                   "UPLOAD_TTL")}
        o.DATA_DIR = self.data
        o.SLOT_POLL = 0.05
        self.env_keys = ("FAKE_PI_SCRIPT", "FAKE_HANG", "FAKE_FAIL", "FAKE_PI_RC")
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
        self.assertEqual(list((self.data / "uploads").iterdir()), [])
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
        self.assertEqual(err, "output truncated (stopReason length)")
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
        self.assertEqual((st["status"], st["error"]), ("failed", "output truncated (stopReason length)"))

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


def tearDownModule() -> None:
    shutil.rmtree(_BASE, ignore_errors=True)


if __name__ == "__main__":
    unittest.main()
