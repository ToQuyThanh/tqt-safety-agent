"""Orchestrator: one task = one ephemeral OpenShell sandbox running pi.

Usage:
  orchestrator.py serve        HTTP API on :3000 (see docs/api.md)
  orchestrator.py setup        register gateway + LLM providers (keys present in env)
  orchestrator.py config       print available profiles / policies / providers / models
  orchestrator.py run "<prompt>" [--profile P] [--policy P] [--provider P] [--model M]
                  [--thinking L] [--repo URL] [--input-tar -|FILE]
  orchestrator.py chat ["<first prompt>"] [same options; --input-tar FILE]
                  interactive pi TUI in a sandbox (needs a TTY)
  orchestrator.py review <task-id> [--policy P] [--provider P] [--model M] [--thinking L]
                  new task that re-validates a finished task (profile `review`)
"""
from __future__ import annotations

import argparse
import contextlib
import difflib
import fcntl
import json
import os
import hashlib
import re
import shutil
import signal
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import traceback
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import IO
from urllib.parse import parse_qs, urlparse

GATEWAY_URL = os.environ.get("OPENSHELL_GATEWAY_URL", "http://gateway:8080")
SANDBOX_IMAGE = os.environ.get("SANDBOX_IMAGE", "tqt-sandbox:0.2.0")
DATA_DIR = Path(os.environ.get("DATA_DIR", "/data"))
POLICY_DIR = Path(os.environ.get("POLICY_DIR", "/app/policies"))
HARNESS_DIR = Path(os.environ.get("HARNESS_DIR", "/app/harness"))
PROVIDER_DIR = Path(os.environ.get("PROVIDER_DIR", "/app/providers"))
# LLM backends. key: name used by --provider / DEFAULT_PROVIDER.
#   profile   = providers/<profile>.yaml (OpenShell provider type of the same id)
#   openshell = provider instance registered in the gateway (holds the real key)
#   env       = credential env var (real value only in the orchestrator/gateway)
#   pi        = pi provider id (harness/_shared/models.json, or built into pi)
#   models    = model ids accepted by --model for this provider
#   default   = model used when neither the task nor the profile names one
# Every provider with a key is attached to each sandbox, so subagents can use a
# different backend than the main agent (e.g. scout -> deepseek/deepseek-flash).
DEFAULT_MODEL = os.environ.get("DEFAULT_MODEL", "gemini-4-hydrogen")
GEMINI_MODELS = ["gemini-4-hydrogen", "gemini-4-argon", "gemini-4-carbon"]
PROVIDERS = {
    "vertex":   {"profile": "vertex-express",  "openshell": "vertex",
                 "env": "GOOGLE_CLOUD_API_KEY", "pi": "google-vertex",
                 "models": GEMINI_MODELS, "default": DEFAULT_MODEL},
    "aistudio": {"profile": "gemini-aistudio", "openshell": "gemini",
                 "env": "GEMINI_API_KEY", "pi": "google",
                 "models": GEMINI_MODELS, "default": DEFAULT_MODEL},
    # Built-in pi provider (api.deepseek.com, OpenAI-compatible). Ids from
    # `pi --list-models deepseek` (pi 1.5.2).
    "deepseek": {"profile": "deepseek", "openshell": "deepseek",
                 "env": "DEEPSEEK_API_KEY", "pi": "deepseek",
                 "models": ["deepseek-flash", "deepseek-v4-pro"],
                 "default": os.environ.get("DEEPSEEK_DEFAULT_MODEL", "deepseek-flash")},
}
DEFAULT_PROVIDER = os.environ.get("DEFAULT_PROVIDER", "vertex")
# Vertex express routes project-less calls to the project's default region, where
# Gemini 4 may be missing; with a project set, calls target locations/global
# (same host, so policies need no change).
VERTEX_PROJECT = os.environ.get("GOOGLE_CLOUD_PROJECT", "").strip()
DEFAULT_PROFILE = os.environ.get("DEFAULT_PROFILE", "default")
REVIEW_PROFILE = os.environ.get("REVIEW_PROFILE", "review")
THINKING_LEVELS = {"off", "minimal", "low", "medium", "high"}
TIMEOUT = int(os.environ.get("TASK_TIMEOUT_SECONDS", "1800"))
MAX_UPLOAD_BYTES = int(os.environ.get("MAX_UPLOAD_MB", "4096")) * 1024 * 1024
CHAT_SYNC_SECONDS = float(os.environ.get("CHAT_SYNC_SECONDS", "5"))  # 0 = only at exit
# Sandbox slots are flock'd files in DATA_DIR/.slots, shared by the HTTP server and
# every CLI process (`docker compose exec ... run|chat|review`) on the same volume.
MAX_PARALLEL = max(1, int(os.environ.get("MAX_PARALLEL_SANDBOXES", "2")))
SLOT_POLL = 1.0  # seconds between slot checks while a task is queued
# Timeouts for openshell calls: create/delete/one push chunk, and whole-tree transfers.
OP_TIMEOUT = int(os.environ.get("OPENSHELL_OP_TIMEOUT", "120"))
XFER_TIMEOUT = int(os.environ.get("OPENSHELL_XFER_TIMEOUT", "900"))
PI_TIMEOUT_GRACE = 60  # extra seconds before we kill `sandbox exec` ourselves
UPLOAD_TTL = float(os.environ.get("UPLOAD_TTL_HOURS", "24")) * 3600  # serve startup sweep
INTERRUPTED = "orchestrator restarted"

SANDBOX_WORK = "/sandbox/work"
SANDBOX_AGENT_DIR = "/sandbox/.pi/agent"
SANDBOX_SESSION_DIR = "/sandbox/.pi/sessions"
SANDBOX_ARTIFACTS = "/sandbox/artifacts"   # working notes + subagent runs, kept for review
SANDBOX_REVIEW = "/sandbox/review"         # review tasks: material of the task under review
# `sandbox exec` rejects piped stdin over 4 MiB (OpenShell 0.1.8) and `sandbox upload`
# needs ssh plus a passwd entry for our uid, so pushes go in chunks below that cap.
PUSH_CHUNK = 3 * 1024 * 1024
PATCH_MAX_FILE = 2 * 1024 * 1024           # larger files are listed, not diffed, in changes.patch
NAME_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")  # profile / policy names
ID_RE = re.compile(r"^[a-f0-9]{12}$")                # task / upload ids
# Image ENV is not propagated to `sandbox exec`, so pass pi's settings explicitly.
PI_ENV = [a for kv in (f"PI_CODING_AGENT_DIR={SANDBOX_AGENT_DIR}", "PI_OFFLINE=1", "HOME=/sandbox",
                       f"TQT_ARTIFACT_DIR={SANDBOX_ARTIFACTS}")
          for a in ("--env", kv)]


class TaskError(ValueError):
    """Invalid task request (reported as HTTP 400 / CLI error)."""


def sh(*args: str, check: bool = True, **kw) -> subprocess.CompletedProcess:
    print("+", " ".join(args), file=sys.stderr)
    if "stdout" not in kw and not kw.get("capture_output"):
        kw["stdout"] = sys.stderr  # keep our own stdout clean (JSON result)
    return subprocess.run(args, check=check, text=True, **kw)


# --------------------------------------------------------------------------- setup

def ensure_gateway() -> None:
    sh("openshell", "gateway", "add", GATEWAY_URL, "--local", "--name", "compose",
       check=False, capture_output=True)
    sh("openshell", "gateway", "select", "compose", check=False, capture_output=True)


def setup() -> None:
    """Register every provider whose key is set in .env; skip the others."""
    ensure_gateway()
    sh("openshell", "status")
    if DEFAULT_PROVIDER not in PROVIDERS:
        sys.exit(f"DEFAULT_PROVIDER must be one of {sorted(PROVIDERS)}")
    registered = []
    for name, p in PROVIDERS.items():
        profile = str(PROVIDER_DIR / f"{p['profile']}.yaml")
        sh("openshell", "provider", "profile", "lint", "-f", profile)
        sh("openshell", "provider", "profile", "import", "-f", profile, "--global",
           check=False, capture_output=True)  # fails harmlessly when already imported
        if not os.environ.get(p["env"]):
            print(f"skip provider {name}: {p['env']} is empty", file=sys.stderr)
            continue
        # Reads the key from this process env; the value never leaves the gateway.
        existing = sh("openshell", "provider", "get", p["openshell"], check=False, capture_output=True)
        if existing.returncode != 0:
            sh("openshell", "provider", "create", "--name", p["openshell"],
               "--type", p["profile"], "--credential", p["env"])
        else:  # keep the gateway in sync when the key in .env changes
            sh("openshell", "provider", "update", p["openshell"], "--credential", p["env"])
        registered.append(name)
    if not registered:
        sys.exit("no LLM key set; fill GOOGLE_CLOUD_API_KEY (Vertex), GEMINI_API_KEY or DEEPSEEK_API_KEY in .env")
    if DEFAULT_PROVIDER not in registered:
        print(f"warning: DEFAULT_PROVIDER={DEFAULT_PROVIDER} has no key; tasks must pass "
              f"--provider {registered[0]}", file=sys.stderr)


# --------------------------------------------------------------------------- config

def list_policies() -> list[str]:
    return sorted(p.stem for p in POLICY_DIR.glob("*.yaml") if NAME_RE.match(p.stem))


def list_profiles() -> dict[str, dict]:
    out = {}
    for d in sorted(HARNESS_DIR.iterdir()):
        if d.is_dir() and NAME_RE.match(d.name):
            out[d.name] = load_profile(d.name)
    return out


def load_profile(name: str) -> dict:
    if not NAME_RE.match(name) or not (HARNESS_DIR / name).is_dir():
        raise TaskError(f"unknown profile {name!r}; available: {sorted(list_profiles())}")
    f = HARNESS_DIR / name / "profile.json"
    return json.loads(f.read_text()) if f.exists() else {}


def resolve_options(profile: str | None, policy: str | None, model: str | None,
                    thinking: str | None, provider: str | None = None) -> dict:
    """Request value > profile.json > env default."""
    profile = profile or DEFAULT_PROFILE
    prof = load_profile(profile)
    policy = policy or prof.get("policy") or "offline"
    provider = provider or prof.get("provider") or DEFAULT_PROVIDER
    thinking = thinking or prof.get("thinking")
    if policy not in list_policies():
        raise TaskError(f"unknown policy {policy!r}; available: {list_policies()}")
    if provider not in PROVIDERS:
        raise TaskError(f"provider must be one of {sorted(PROVIDERS)}")
    if not os.environ.get(PROVIDERS[provider]["env"]):
        raise TaskError(f"provider {provider!r} has no key ({PROVIDERS[provider]['env']} empty in .env)")
    model = model or prof.get("model") or PROVIDERS[provider]["default"]
    if model not in PROVIDERS[provider]["models"]:
        raise TaskError(f"model for provider {provider!r} must be one of {PROVIDERS[provider]['models']}")
    if thinking is not None and thinking not in THINKING_LEVELS:
        raise TaskError(f"thinking must be one of {sorted(THINKING_LEVELS)}")
    return {"profile": profile, "policy": policy, "provider": provider, "model": model,
            "thinking": thinking}


# --------------------------------------------------------------------------- files

class LimitedReader:
    """Reads at most `limit` bytes from a socket file, then reports EOF.
    Without it, a decompressor asking for a full block would block forever
    waiting on a client that already sent everything."""

    def __init__(self, raw: IO[bytes], limit: int):
        self.raw, self.left = raw, limit

    def read(self, n: int = -1) -> bytes:
        if self.left <= 0:
            return b""
        n = self.left if n is None or n < 0 else min(n, self.left)
        data = self.raw.read(n)
        self.left -= len(data)
        return data


def safe_extract(stream: IO[bytes], dest: Path, warnings: list[str] | None = None) -> int:
    """Extract a (optionally compressed) tar stream with tarfile's `data` filter.
    Links pointing outside `dest` (absolute or via ..) are skipped and noted in
    `warnings`; absolute or .. paths of other members still fail the whole upload.
    Returns total bytes written."""
    dest.mkdir(parents=True, exist_ok=True)
    total = 0
    with tarfile.open(fileobj=stream, mode="r|*") as tar:
        for member in tar:
            total += max(member.size, 0)
            if total > MAX_UPLOAD_BYTES:
                raise TaskError(f"upload exceeds {MAX_UPLOAD_BYTES // 2**20} MB")
            try:
                tar.extract(member, dest, filter="data")
            except (tarfile.AbsoluteLinkError, tarfile.LinkOutsideDestinationError) as exc:
                if warnings is not None:
                    warnings.append(f"skipped link {member.name!r}: {exc}")
    return total


def save_upload(stream: IO[bytes], length: int, filename: str | None,
                warnings: list[str] | None = None) -> str:
    """Store an upload: a tar(.gz) archive, or a single file when filename is given.
    Skipped archive members are appended to `warnings`."""
    if length > MAX_UPLOAD_BYTES:
        raise TaskError(f"upload exceeds {MAX_UPLOAD_BYTES // 2**20} MB")
    upload_id = uuid.uuid4().hex[:12]
    dest = DATA_DIR / "uploads" / upload_id
    try:
        if filename:
            name = Path(filename).name
            if not name or name.startswith("."):
                raise TaskError("invalid filename")
            dest.mkdir(parents=True)
            with open(dest / name, "wb") as f:
                remaining = length
                while remaining > 0:
                    chunk = stream.read(min(1 << 20, remaining))
                    if not chunk:
                        break
                    f.write(chunk)
                    remaining -= len(chunk)
        else:
            safe_extract(stream, dest, warnings)
    except (tarfile.TarError, OSError, TaskError) as exc:
        shutil.rmtree(dest, ignore_errors=True)
        raise TaskError(f"bad upload: {exc}") from exc
    return upload_id


def link_tree(src: Path, dest: Path) -> None:
    """Copy a tree using hard links (same volume: instant, no extra disk), falling
    back to real copies. Safe because no step edits files in place: pull_dir swaps
    in a fresh dir, so input/ (the 3-way merge base) never changes."""
    def link_or_copy(a: str, b: str) -> None:
        if os.path.lexists(b):
            os.unlink(b)  # replace, never write through an existing (linked) file
        try:
            os.link(a, b)
        except OSError:
            shutil.copy2(a, b)
    shutil.copytree(src, dest, copy_function=link_or_copy, dirs_exist_ok=True)


def sandbox_sh(name: str, script: str, data: bytes | None = None, timeout: float | None = None) -> None:
    """Run a shell snippet in the sandbox (quietly), optionally feeding `data` (< 4 MiB)."""
    timeout = OP_TIMEOUT if timeout is None else timeout
    try:  # subprocess.run kills the child on timeout
        proc = subprocess.run(["openshell", "sandbox", "exec", "-n", name, "--no-tty", "--", "sh", "-c", script],
                              input=data if data is not None else b"", capture_output=True, check=False,
                              timeout=timeout)
    except subprocess.TimeoutExpired:
        raise RuntimeError(f"sandbox exec timed out after {timeout}s: {script[:80]}") from None
    if proc.returncode != 0:
        raise RuntimeError(f"sandbox exec failed ({proc.returncode}): {script[:80]}: "
                           f"{proc.stderr.decode(errors='replace')[-500:]}")


def push_dir(name: str, src: Path, dest: str = SANDBOX_WORK, exclude: tuple[str, ...] = ()) -> int:
    """Copy a local dir into the sandbox: gzip'd tar sent in PUSH_CHUNK pieces, each
    appended to a file under /sandbox, then extracted. Works for any size (the
    single-stream version hit the 4 MiB stdin cap). Returns compressed bytes sent."""
    excl = [f"--exclude=./{e}" for e in exclude]
    blob = f"/sandbox/.push-{uuid.uuid4().hex[:8]}.tgz"
    tar = subprocess.Popen(["tar", "-C", str(src), *excl, "-cf", "-", "."], stdout=subprocess.PIPE)
    gz = subprocess.Popen(["gzip", "-1"], stdin=tar.stdout, stdout=subprocess.PIPE)
    tar.stdout.close()  # gzip owns the pipe now
    sent, chunks, streamed = 0, 0, False
    try:
        while True:
            chunk = gz.stdout.read(PUSH_CHUNK)  # BufferedReader: full chunk unless EOF
            if not chunk and chunks:
                break
            sandbox_sh(name, f'cat {">" if not chunks else ">>"} "{blob}"', chunk)
            sent, chunks = sent + len(chunk), chunks + 1
            if len(chunk) < PUSH_CHUNK:
                break
        streamed = True
    finally:
        # Always reap both packers; on failure kill them first so nothing is left behind.
        if not streamed:
            tar.kill()
            gz.kill()
        gz.stdout.close()
        rcs = (tar.wait(), gz.wait())
    # Only here, so a failure above keeps its own message instead of this one.
    if any(rcs):
        raise RuntimeError(f"packing {src} failed (tar rc {rcs[0]}, gzip rc {rcs[1]})")
    sandbox_sh(name, f'mkdir -p "{dest}" && tar -C "{dest}" -xzf "{blob}"; rc=$?; rm -f "{blob}"; exit $rc',
               timeout=XFER_TIMEOUT)
    print(f"+ pushed {src} -> {name}:{dest} ({sent / 2**20:.1f} MiB gz, {chunks} chunk(s))", file=sys.stderr)
    return sent


PULL_EXCLUDES = (".venv", "node_modules", "__pycache__", ".pytest_cache")  # bulky, regenerable


def pull_dir(name: str, dest: Path, src: str = SANDBOX_WORK, log: Path | None = None) -> bool:
    """Mirror a sandbox dir (default /sandbox/work) into `dest` via a tar stream.
    Extracts into a temp dir and swaps it in, so `dest` is never half-written and
    files deleted in the sandbox disappear here too. Unreadable or changing files
    are skipped (tar warnings, appended to `log`), not fatal. Returns False on
    failure (dest is then left untouched)."""
    old = dest.with_name(f".{dest.name}.old")
    if not dest.exists() and old.exists():  # a previous pull died between the two renames
        old.rename(dest)
    tmp = dest.with_name(f".{dest.name}.tmp")
    shutil.rmtree(tmp, ignore_errors=True)
    tmp.mkdir(parents=True)
    excl = " ".join(f"--exclude={d}" for d in PULL_EXCLUDES)
    # GNU tar rc 1 = "some files changed while read": the archive is still complete.
    script = (f'tar -C "{src}" {excl} --ignore-failed-read --warning=no-file-changed -cf - .; '
              'rc=$?; [ $rc -eq 1 ] && rc=0; exit $rc')
    with (open(log, "ab") if log else tempfile.TemporaryFile()) as errf:
        exp = subprocess.Popen(["openshell", "sandbox", "exec", "-n", name, "--no-tty", "--", "sh", "-c", script],
                               stdout=subprocess.PIPE, stderr=errf)
        try:
            untar = subprocess.run(["tar", "-C", str(tmp), "--no-same-owner", "-xf", "-"],
                                   stdin=exp.stdout, stderr=errf, check=False, timeout=XFER_TIMEOUT)
            exp.stdout.close()
            exp.wait(timeout=OP_TIMEOUT)
            ok = exp.returncode == 0 and untar.returncode == 0
        except subprocess.TimeoutExpired:
            errf.write(f"pull {name}:{src} timed out\n".encode())
            ok = False
        finally:
            if exp.poll() is None:
                exp.kill()
            exp.wait()
        if not ok and not log:
            errf.seek(0)
            sys.stderr.write(errf.read()[-2000:].decode(errors="replace"))
    if not ok:
        print(f"+ pull {name}:{src} failed", file=sys.stderr)
        shutil.rmtree(tmp, ignore_errors=True)
        return False
    shutil.rmtree(old, ignore_errors=True)
    if dest.exists():
        dest.rename(old)
    tmp.rename(dest)
    shutil.rmtree(old, ignore_errors=True)
    return True


def tree_files(root: Path) -> dict[str, Path]:
    """{relative posix path: path} for every regular file under root."""
    out = {}
    if root.is_dir():
        for f in root.rglob("*"):
            if f.is_file() and not f.is_symlink():
                out[f.relative_to(root).as_posix()] = f
    return out


def same_file(a: Path, b: Path) -> bool:
    """Same content and executable bits? Always hashes equal-size files: size+mtime
    shortcuts miss `cp -p`, `touch -r` and unarchived edits."""
    sa, sb = a.stat(), b.stat()
    if sa.st_size != sb.st_size or (sa.st_mode & 0o111) != (sb.st_mode & 0o111):
        return False
    if (sa.st_dev, sa.st_ino) == (sb.st_dev, sb.st_ino):
        return True  # hard link (work/ before any pull): identical by definition
    with open(a, "rb") as fa, open(b, "rb") as fb:
        return hashlib.file_digest(fa, "sha256").digest() == hashlib.file_digest(fb, "sha256").digest()


def valid_change_path(p: str) -> bool:
    """changes.txt contract (read line by line by ./agent sync): a relative posix
    path, no leading '/', no empty / '.' / '..' component, no \\n \\r \\t, valid UTF-8.
    Anything else could forge rows or escape the workspace, so it is never written."""
    if not p or p.startswith("/") or any(c in p for c in "\n\r\t"):
        return False
    if any(part in ("", ".", "..") for part in p.split("/")):
        return False
    try:
        p.encode("utf-8")  # names that are not UTF-8 arrive as lone surrogates
    except UnicodeEncodeError:
        return False
    return True


def write_changes(task_dir: Path) -> tuple[dict, list[str]]:
    """Compare input/ (before) with work/ (after). Writes changes.txt as
    'A|M|D<TAB>path' lines (read by the ./agent sync step) and changes.patch
    (unified diff, for review). Returns (counts, skipped paths as repr())."""
    before, after = tree_files(task_dir / "input"), tree_files(task_dir / "work")
    rows = [("A", p) for p in sorted(after.keys() - before.keys())]
    rows += [("M", p) for p in sorted(before.keys() & after.keys()) if not same_file(before[p], after[p])]
    rows += [("D", p) for p in sorted(before.keys() - after.keys())
             if not any(part in PULL_EXCLUDES for part in p.split("/"))]
    skipped = [repr(p) for _, p in rows if not valid_change_path(p)]
    rows = sorted((r for r in rows if valid_change_path(r[1])), key=lambda r: r[1])
    if skipped:
        print(f"+ changes: skipped {len(skipped)} unsafe path(s): {', '.join(skipped[:5])}", file=sys.stderr)
    (task_dir / "changes.txt").write_text("".join(f"{op}\t{p}\n" for op, p in rows), encoding="utf-8")
    write_patch(task_dir / "changes.patch", rows, before, after)
    return {k: sum(1 for op, _ in rows if op == k) for k in ("A", "M", "D")}, skipped


def _text_lines(f: Path | None) -> list[str] | None:
    """File as lines, [] when absent, None when binary or too large to diff."""
    if f is None:
        return []
    if f.stat().st_size > PATCH_MAX_FILE:
        return None
    data = f.read_bytes()
    if b"\0" in data:
        return None
    try:
        lines = data.decode("utf-8").splitlines(keepends=True)
    except UnicodeDecodeError:
        return None
    if lines and not lines[-1].endswith("\n"):
        lines[-1] += "\n"  # keep diff lines separate; a missing final newline is not shown
    return lines


def write_patch(out: Path, rows: list[tuple[str, str]], before: dict, after: dict) -> None:
    with open(out, "w", encoding="utf-8") as f:
        for op, p in rows:
            a, b = before.get(p), after.get(p)
            old, new = _text_lines(a), _text_lines(b)
            if old is None or new is None:
                f.write(f"Binary or large file {'added' if op == 'A' else 'deleted' if op == 'D' else 'changed'}: {p}\n")
                continue
            f.writelines(difflib.unified_diff(old, new, "/dev/null" if a is None else f"a/{p}",
                                              "/dev/null" if b is None else f"b/{p}"))


# --------------------------------------------------------------------------- tasks

def new_task(prompt: str, opts: dict, repo: str | None = None, upload_id: str | None = None,
             mode: str = "run", task_id: str | None = None) -> str:
    """Validate, create the task dir with inputs staged in input/, return task id.
    input/ = workspace before the task, work/ = workspace after (mirrors /sandbox/work)."""
    if mode == "run" and not prompt.strip():
        raise TaskError("prompt is empty")
    if repo and not re.match(r"^https://[\w.-]+/[\w./-]+$", repo):
        raise TaskError("repo must be an https:// git URL")
    if upload_id and not (ID_RE.match(upload_id) and (DATA_DIR / "uploads" / upload_id).is_dir()):
        raise TaskError(f"unknown upload_id {upload_id!r}")
    if task_id is not None and not ID_RE.match(task_id):
        raise TaskError("task id must be 12 lowercase hex chars")
    task_id = task_id or uuid.uuid4().hex[:12]
    task_dir = DATA_DIR / "tasks" / task_id
    if task_dir.exists():
        raise TaskError(f"task {task_id} already exists")
    staged = task_dir / "input"
    staged.mkdir(parents=True)
    if upload_id:
        link_tree(DATA_DIR / "uploads" / upload_id, staged)
    (task_dir / "prompt.txt").write_text(prompt)  # status.json keeps only the first 500 chars
    write_status(task_dir, {"id": task_id, "mode": mode, "status": "queued", "prompt": prompt[:500],
                            "repo": repo, "upload_id": upload_id, **opts, "created": time.time(),
                            "owner": owner_marker()})
    return task_id


def configured_providers() -> list[str]:
    return [n for n, p in PROVIDERS.items() if os.environ.get(p["env"])]


def build_harness(profile: str, dest: Path) -> None:
    """Merged pi config for one sandbox: _shared, then the profile overlay (same
    name wins), then per-host fixups that cannot live in static files."""
    link_tree(HARNESS_DIR / "_shared", dest)
    overlay = HARNESS_DIR / profile
    for item in overlay.iterdir():
        if item.name == "profile.json":
            continue
        target = dest / item.name
        if item.is_dir():
            link_tree(item, target)
        else:
            target.unlink(missing_ok=True)
            shutil.copy2(item, target)
    # pi does not expand $VARS in baseUrl: write the project-scoped Vertex URL.
    models_file = dest / "models.json"
    if VERTEX_PROJECT and "vertex" in configured_providers() and models_file.exists():
        if not re.match(r"^[a-z0-9-]{4,40}$", VERTEX_PROJECT):
            raise TaskError("GOOGLE_CLOUD_PROJECT must be a project id or number")
        models = json.loads(models_file.read_text())
        models["providers"]["google-vertex"]["baseUrl"] = (
            f"https://aiplatform.googleapis.com/v1/projects/{VERTEX_PROJECT}/locations/global")
        models_file.unlink()  # may be a hard link into harness/: never write through it
        models_file.write_text(json.dumps(models, indent=2))
    # Subagents pinned to a backend without a key (e.g. scout -> deepseek when
    # DEEPSEEK_API_KEY is empty) fall back to the main agent's model.
    available = {PROVIDERS[n]["pi"] for n in configured_providers()}
    for f in sorted((dest / "agents").glob("*.md")) if (dest / "agents").is_dir() else []:
        text = f.read_text()
        m = re.search(r"^model:\s*([\w.-]+)/\S+\s*$", text, re.M)
        if m and m.group(1) not in available:
            f.unlink()
            f.write_text(text[:m.start()] + text[m.end() + 1:])
            print(f"+ agent {f.stem}: provider {m.group(1)} has no key, inherits the task model",
                  file=sys.stderr)


def prepare_sandbox(name: str, task_dir: Path, opts: dict, repo: str | None,
                    review_src: Path | None = None) -> None:
    """Create the sandbox and push harness + workspace (+ review material) into it."""
    staged = task_dir / "input"
    if repo:  # clone on the orchestrator side so the sandbox needs no GitHub egress
        sh("git", "clone", "--depth", "1", repo, str(staged / "repo"))
    # Main provider first, then every other backend with a key (for subagents).
    providers = [opts["provider"]] + [n for n in configured_providers() if n != opts["provider"]]
    attach = [a for n in providers for a in ("--provider", PROVIDERS[n]["openshell"])]
    sh("openshell", "sandbox", "create", "--name", name, "--from", SANDBOX_IMAGE,
       "--policy", str(POLICY_DIR / f"{opts['policy']}.yaml"), *attach,
       "--detach", "--", "sleep", "infinity", timeout=OP_TIMEOUT)
    with tempfile.TemporaryDirectory(prefix="harness-") as tmp:
        build_harness(opts["profile"], Path(tmp) / "agent")
        push_dir(name, Path(tmp) / "agent", SANDBOX_AGENT_DIR)
    sandbox_sh(name, f'mkdir -p "{SANDBOX_ARTIFACTS}" "{SANDBOX_SESSION_DIR}"')
    if review_src is not None:
        push_dir(name, review_src, SANDBOX_REVIEW)
    if any(staged.iterdir()):
        push_dir(name, staged)
    link_tree(staged, task_dir / "work")  # work/ starts equal to input/


def pull_results(name: str, task_dir: Path) -> bool:
    """Workspace, working notes/subagent runs and pi session back into task_dir.
    tar warnings (skipped files) go to the task's stderr.log."""
    log = task_dir / "stderr.log"
    synced = pull_dir(name, task_dir / "work", log=log)
    pull_dir(name, task_dir / "artifacts", SANDBOX_ARTIFACTS, log=log)
    pull_dir(name, task_dir / "session", SANDBOX_SESSION_DIR, log=log)
    return synced


def pi_args(opts: dict) -> list[str]:
    args = ["pi", "--provider", PROVIDERS[opts["provider"]]["pi"], "--model", opts["model"]]
    if opts.get("thinking"):
        args += ["--thinking", opts["thinking"]]
    return args


# --------------------------------------------------------------------------- lifecycle

def _proc_start(pid: int) -> str | None:
    """Start time (clock ticks since boot) of a live process, None if it is gone."""
    try:
        stat = Path(f"/proc/{pid}/stat").read_text()
    except OSError:
        return None
    fields = stat.rsplit(")", 1)[1].split()  # comm may contain spaces
    return None if fields[0] == "Z" else fields[19]  # field 22 of proc(5)


def _boot_id() -> str:
    try:
        return Path("/proc/sys/kernel/random/boot_id").read_text().strip()
    except OSError:
        return ""


def owner_marker() -> dict:
    """Identifies this process across PID reuse (container restarts, reboots)."""
    return {"pid": os.getpid(), "start": _proc_start(os.getpid()), "boot": _boot_id()}


def owner_alive(owner) -> bool:
    if not isinstance(owner, dict) or not isinstance(owner.get("pid"), int) or not owner.get("start"):
        return False
    return owner.get("boot") == _boot_id() and _proc_start(owner["pid"]) == owner["start"]


@contextlib.contextmanager
def sandbox_slot(on_wait=None):
    """Hold one of MAX_PARALLEL slots (flock'd files: shared across processes)."""
    slot_dir = DATA_DIR / ".slots"
    slot_dir.mkdir(parents=True, exist_ok=True)
    waited = False
    while True:
        for n in range(MAX_PARALLEL):
            f = open(slot_dir / str(n), "a")
            try:
                fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                f.close()
                continue
            try:
                yield n
            finally:
                f.close()  # releases the lock
            return
        if not waited and on_wait:
            on_wait()
        waited = True
        time.sleep(SLOT_POLL)


ACTIVE: dict[str, Path] = {}  # sandbox name -> task dir, sandboxes this process owns
ACTIVE_LOCK = threading.Lock()


def delete_sandbox(name: str, timeout: float | None = None) -> None:
    """Best effort; never raises (runs in finally blocks)."""
    try:
        sh("openshell", "sandbox", "delete", name, check=False, capture_output=True,
           timeout=OP_TIMEOUT if timeout is None else timeout)
    except (subprocess.TimeoutExpired, OSError) as exc:
        print(f"warning: deleting sandbox {name} failed: {exc}", file=sys.stderr)


@contextlib.contextmanager
def sandbox_session(name: str, task_dir: Path):
    """Registers the sandbox while in use and always deletes it afterwards."""
    with ACTIVE_LOCK:
        ACTIVE[name] = task_dir
    try:
        yield
    finally:
        delete_sandbox(name)
        with ACTIVE_LOCK:
            ACTIVE.pop(name, None)


def run_task(task_id: str, prompt: str, opts: dict, repo: str | None = None,
             review_src: Path | None = None) -> dict:
    task_dir = DATA_DIR / "tasks" / task_id
    name = f"task-{task_id}"
    status = update_status(task_dir, status="queued", owner=owner_marker())
    result: dict = {}
    try:
        with sandbox_slot():
            update_status(task_dir, status="running", started=time.time())
            with sandbox_session(name, task_dir):
                prepare_sandbox(name, task_dir, opts, repo, review_src)
                pi = pi_args(opts) + ["--mode", "json", "--session-dir", SANDBOX_SESSION_DIR]
                t0 = time.monotonic()
                with open(task_dir / "events.jsonl", "w") as events, open(task_dir / "stderr.log", "w") as err:
                    try:
                        rc = sh("openshell", "sandbox", "exec", "-n", name, "--workdir", SANDBOX_WORK,
                                "--timeout", str(TIMEOUT), *PI_ENV, "--", *pi, prompt,
                                check=False, stdin=subprocess.DEVNULL,  # else pi waits on piped stdin
                                stdout=events, stderr=err, timeout=TIMEOUT + PI_TIMEOUT_GRACE).returncode
                    except subprocess.TimeoutExpired:
                        rc = None
                timed_out = rc is None or (rc != 0 and time.monotonic() - t0 >= TIMEOUT)
                synced = pull_results(name, task_dir)  # also after a timeout: keep partial work
        # Sandbox deleted and slot released: the rest is local work.
        summary, llm_error, usage = parse_events(task_dir / "events.jsonl")
        changes, skipped = write_changes(task_dir)
        ok = rc == 0 and not llm_error and synced
        result.update(status="done" if ok else "failed", exit_code=rc, summary=summary,
                      error="timeout" if timed_out else llm_error or (None if synced else "workspace pull failed"),
                      usage=usage, changes=changes, subagents=count_subagent_runs(task_dir))
        if skipped:
            result["skipped_paths"] = skipped
        if status.get("review_of"):
            result["verdict"] = review_verdict(task_dir)
    except Exception as exc:  # noqa: BLE001 - report every failure in status
        result.update(status="error", error=str(exc))
    except BaseException as exc:  # SIGTERM/SIGHUP (SystemExit), Ctrl-C: record, then exit
        result.update(status="error", error=f"interrupted ({type(exc).__name__})")
        update_status(task_dir, **result, finished=time.time())
        raise
    return update_status(task_dir, **result, finished=time.time())


def chat_task(task_id: str, opts: dict, repo: str | None = None, prompt: str = "") -> dict:
    """Interactive pi TUI inside the sandbox, attached to this process's terminal.
    results/tasks/<id>/work mirrors /sandbox/work every CHAT_SYNC_SECONDS and at exit;
    the session JSONL is pulled when pi exits."""
    if not sys.stdin.isatty():
        raise TaskError("chat needs a terminal (use `docker compose exec`, without -T)")
    task_dir = DATA_DIR / "tasks" / task_id
    name = f"chat-{task_id}"
    update_status(task_dir, status="queued", owner=owner_marker())
    result: dict = {}
    try:
        with sandbox_slot(on_wait=lambda: print("Waiting for a free sandbox slot "
                                                f"(MAX_PARALLEL_SANDBOXES={MAX_PARALLEL})...",
                                                file=sys.stderr)):
            update_status(task_dir, status="running", started=time.time())
            with sandbox_session(name, task_dir):
                print(f"Preparing sandbox (profile={opts['profile']} policy={opts['policy']} "
                      f"provider={opts['provider']} model={opts['model']})...", file=sys.stderr)
                prepare_sandbox(name, task_dir, opts, repo)
                pi = pi_args(opts) + ["--session-dir", SANDBOX_SESSION_DIR]
                if prompt:
                    pi.append(prompt)
                term = [a for kv in (f"TERM={os.environ.get('TERM', 'xterm-256color')}",
                                     f"COLORTERM={os.environ.get('COLORTERM', 'truecolor')}")
                        for a in ("--env", kv)]
                # Keep results/tasks/<id>/work mirrored with /sandbox/work while the TUI runs.
                stop = threading.Event()

                def mirror() -> None:
                    # Back off on large workspaces: never spend more than ~1/4 of the time pulling.
                    delay = CHAT_SYNC_SECONDS
                    while not stop.wait(delay):
                        t0 = time.monotonic()
                        pull_dir(name, task_dir / "work", log=task_dir / "stderr.log")
                        delay = max(CHAT_SYNC_SECONDS, 4 * (time.monotonic() - t0))

                syncer = threading.Thread(target=mirror, daemon=True)
                if CHAT_SYNC_SECONDS > 0:
                    syncer.start()
                try:
                    # No stdout redirect: pi draws its TUI straight onto the user's terminal.
                    proc = subprocess.run(["openshell", "sandbox", "exec", "-n", name, "--tty",
                                           "--workdir", SANDBOX_WORK, *PI_ENV, *term, "--", *pi])
                finally:
                    stop.set()
                    if syncer.is_alive():
                        syncer.join()
                print("\nSaving workspace and session...", file=sys.stderr)
                synced = pull_results(name, task_dir)
        changes, skipped = write_changes(task_dir)
        result.update(status="done" if proc.returncode == 0 and synced else "failed",
                      exit_code=proc.returncode, changes=changes,
                      subagents=count_subagent_runs(task_dir),
                      error=None if synced else "workspace pull failed")
        if skipped:
            result["skipped_paths"] = skipped
    except Exception as exc:  # noqa: BLE001 - report every failure in status
        result.update(status="error", error=str(exc))
    except BaseException as exc:  # SIGTERM/SIGHUP (SystemExit), Ctrl-C: record, then exit
        result.update(status="error", error=f"interrupted ({type(exc).__name__})")
        update_status(task_dir, **result, finished=time.time())
        raise
    return update_status(task_dir, **result, finished=time.time())


def count_subagent_runs(task_dir: Path) -> int:
    index = task_dir / "artifacts" / "subagents" / "index.jsonl"
    return sum(1 for _ in index.open()) if index.exists() else 0


VERDICT_RE = re.compile(r"^[#>*\s-]*verdict[*\s]*:[*\s]*(PASS|PARTIAL|FAIL)\b", re.I | re.M)


def review_verdict(task_dir: Path) -> str | None:
    """PASS / PARTIAL / FAIL from artifacts/REVIEW.md, None when missing."""
    report = task_dir / "artifacts" / "REVIEW.md"
    m = VERDICT_RE.search(report.read_text(errors="replace")) if report.exists() else None
    return m.group(1).upper() if m else None


REVIEW_PROMPT = """Validate finished task {task_id}.
Its material is in {review_dir} (read-only): prompt.txt (what was asked),
summary.md (what the agent reported), changes.txt + changes.patch (what actually
changed), artifacts/ (its working notes and subagent runs), transcript.jsonl.
The workspace (current directory) is the task's result. Follow the review
profile instructions and write {artifacts}/REVIEW.md."""


def new_review(parent_id: str, opts: dict, review_id: str | None = None) -> tuple[str, Path, str]:
    """Create a review task for a finished task: workspace = parent's work/, review
    material staged separately. Returns (review task id, material dir, prompt)."""
    if not ID_RE.match(parent_id):
        raise TaskError("task id must be 12 lowercase hex chars")
    parent = DATA_DIR / "tasks" / parent_id
    if not (parent / "status.json").exists():
        raise TaskError(f"unknown task {parent_id}")
    pst = json.loads((parent / "status.json").read_text())
    if pst.get("status") in ("queued", "running"):
        raise TaskError(f"task {parent_id} is still {pst['status']}")
    if not (parent / "work").is_dir() or not (parent / "changes.txt").exists():
        raise TaskError(f"task {parent_id} has no result to review (status {pst.get('status')})")
    prompt = REVIEW_PROMPT.format(task_id=parent_id, review_dir=SANDBOX_REVIEW, artifacts=SANDBOX_ARTIFACTS)
    review_id = new_task(prompt, opts, mode="review", task_id=review_id)
    rdir = DATA_DIR / "tasks" / review_id
    link_tree(parent / "work", rdir / "input")
    material = rdir / "review-input"
    material.mkdir()
    (material / "prompt.txt").write_text(
        (parent / "prompt.txt").read_text() if (parent / "prompt.txt").exists() else pst.get("prompt", ""))
    (material / "summary.md").write_text(pst.get("summary") or "(no summary)")
    (material / "task.json").write_text(json.dumps(pst, indent=2, ensure_ascii=False))
    for f, dst in (("changes.txt", "changes.txt"), ("changes.patch", "changes.patch"),
                   ("events.jsonl", "transcript.jsonl")):
        if (parent / f).exists():
            shutil.copy2(parent / f, material / dst)
    if (parent / "artifacts").is_dir():
        link_tree(parent / "artifacts", material / "artifacts")
    update_status(rdir, review_of=parent_id)
    # Re-read the parent under its lock: another review may have been added meanwhile.
    with status_lock(parent):
        pst = read_status(parent)
        pst.setdefault("reviews", []).append(review_id)
        write_status(parent, pst)
    return review_id, material, prompt


def parse_events(events_file: Path) -> tuple[str, str | None, dict]:
    """(last assistant text, LLM error of the final state, summed token usage) from pi
    JSON events. Only the last assistant message decides the error: pi retries a
    failed call (e.g. 429) itself, so an error followed by a good reply is not one.
    A final stopReason "length" means the answer was cut off: reported as an error.
    Streams the file (events.jsonl can be large: tool updates carry transcripts)."""
    text, error, usage = "", None, {"input": 0, "output": 0, "cost": 0.0}
    if not events_file.exists():
        return text, error, usage
    with open(events_file, encoding="utf-8", errors="replace") as f:
        for line in f:
            if '"message_end"' not in line:  # cheap skip before json.loads
                continue
            try:
                ev = json.loads(line)
            except json.JSONDecodeError:
                continue
            if not isinstance(ev, dict) or ev.get("type") != "message_end":
                continue
            msg = ev.get("message") or {}
            if msg.get("role") != "assistant":
                continue
            u = msg.get("usage") or {}
            usage["input"] += u.get("input", 0)
            usage["output"] += u.get("output", 0)
            usage["cost"] += (u.get("cost") or {}).get("total", 0.0)
            reason = msg.get("stopReason")
            if reason == "error":
                error = (msg.get("errorMessage") or "LLM error")[:2000]
            elif reason == "length":
                error = "output truncated (stopReason length)"
            else:
                error = None  # a later successful reply supersedes earlier failures
            parts = [c.get("text", "") for c in msg.get("content", []) if c.get("type") == "text"]
            text = "".join(parts) or text
    return text, error, usage


def write_status(task_dir: Path, status: dict) -> None:
    """Atomic replace. Read-modify-write callers hold status_lock (update_status)."""
    tmp = task_dir / f"status.json.{os.getpid()}.{threading.get_ident()}.tmp"
    tmp.write_text(json.dumps(status, indent=2, ensure_ascii=False))
    tmp.replace(task_dir / "status.json")


def read_status(task_dir: Path) -> dict:
    return json.loads((task_dir / "status.json").read_text())


@contextlib.contextmanager
def status_lock(task_dir: Path):
    """Per-task exclusive lock (flock: also across CLI processes) for status.json."""
    with open(task_dir / ".status.lock", "a") as f:
        fcntl.flock(f, fcntl.LOCK_EX)
        yield


def update_status(task_dir: Path, **fields) -> dict:
    """Locked read-modify-write of status.json; returns the new status."""
    with status_lock(task_dir):
        status = read_status(task_dir)
        status.update(fields)
        write_status(task_dir, status)
        return status


def reconcile_tasks() -> list[str]:
    """Serve startup: tasks left queued/running by a process that no longer exists
    (restart, crash, kill -9) become errors. Returns their ids."""
    fixed = []
    for f in sorted((DATA_DIR / "tasks").glob("*/status.json")):
        try:
            with status_lock(f.parent):
                st = read_status(f.parent)
                if st.get("status") in ("queued", "running") and not owner_alive(st.get("owner")):
                    st.update(status="error", error=INTERRUPTED, finished=time.time())
                    write_status(f.parent, st)
                    fixed.append(f.parent.name)
        except (OSError, ValueError) as exc:
            print(f"warning: reconcile {f.parent.name}: {exc}", file=sys.stderr)
    if fixed:
        print(f"+ reconcile: {len(fixed)} interrupted task(s) marked error: {' '.join(fixed)}", file=sys.stderr)
    return fixed


SANDBOX_NAME_RE = re.compile(r"^(?:task|chat)-([a-f0-9]{12})$")


def reap_sandboxes() -> list[str]:
    """Delete task-*/chat-* sandboxes no live task owns (left by a dead process).
    Sandboxes of tasks still queued/running in a live process (e.g. a concurrent
    `docker compose exec ... run`) are kept. Returns the deleted names."""
    try:
        out = sh("openshell", "sandbox", "list", "--names", check=False, capture_output=True,
                 timeout=OP_TIMEOUT)
    except (subprocess.TimeoutExpired, OSError) as exc:
        print(f"warning: sandbox list failed: {exc}", file=sys.stderr)
        return []
    if out.returncode != 0:
        print(f"warning: sandbox list failed: {out.stderr.strip()[-300:]}", file=sys.stderr)
        return []
    reaped = []
    for name in out.stdout.split():
        m = SANDBOX_NAME_RE.match(name)
        if not m:
            continue
        try:
            st = read_status(DATA_DIR / "tasks" / m.group(1))
        except (OSError, ValueError):
            st = {}
        if st.get("status") in ("queued", "running") and owner_alive(st.get("owner")):
            continue
        delete_sandbox(name)
        reaped.append(name)
    if reaped:
        print(f"+ reaped orphan sandbox(es): {' '.join(reaped)}", file=sys.stderr)
    return reaped


def sweep_stale(now: float | None = None) -> list[Path]:
    """Serve startup: drop uploads and results/.incoming files older than UPLOAD_TTL."""
    cutoff = (now or time.time()) - UPLOAD_TTL
    removed = []
    for d in (DATA_DIR / "uploads", DATA_DIR / ".incoming"):
        for item in d.glob("*") if d.is_dir() else []:
            try:
                if item.lstat().st_mtime >= cutoff:
                    continue
                if item.is_dir() and not item.is_symlink():
                    shutil.rmtree(item)
                else:
                    item.unlink()
                removed.append(item)
            except OSError as exc:
                print(f"warning: sweep {item}: {exc}", file=sys.stderr)
    return removed


def stop_active() -> None:
    """Serve shutdown: worker threads die with the process, so record their tasks
    as interrupted and delete their sandboxes now (docker stop allows ~10 s)."""
    with ACTIVE_LOCK:
        active = dict(ACTIVE)
    for name, task_dir in active.items():
        try:
            update_status(task_dir, status="error", error=INTERRUPTED, finished=time.time())
        except (OSError, ValueError):
            pass
        delete_sandbox(name, timeout=5)


def config() -> dict:
    return {"profiles": list_profiles(), "policies": list_policies(),
            "providers": {n: {"configured": bool(os.environ.get(p["env"])), "models": p["models"],
                              "default_model": p["default"]} for n, p in PROVIDERS.items()},
            "default_provider": DEFAULT_PROVIDER,
            "default_model": PROVIDERS.get(DEFAULT_PROVIDER, {}).get("default"),
            "default_profile": DEFAULT_PROFILE,
            "max_upload_mb": MAX_UPLOAD_BYTES // 2**20}


# --------------------------------------------------------------------------- HTTP

TASK_FIELDS = ("prompt", "profile", "policy", "model", "thinking", "provider", "repo", "upload_id")


class Handler(BaseHTTPRequestHandler):
    def send_response(self, code: int, message: str | None = None) -> None:
        self._responded = True
        super().send_response(code, message)

    def _json(self, code: int, body: dict | list) -> None:
        data = json.dumps(body, ensure_ascii=False).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def _safely(self, handler) -> None:
        """Bad input -> 400, anything unexpected -> 500 JSON; never just drop the
        connection. An unread request body would desync keep-alive, so close."""
        self._responded = False
        try:
            handler()
        except TaskError as exc:
            self.close_connection = True
            self._reply_error(400, str(exc))
        except Exception as exc:  # noqa: BLE001
            traceback.print_exc(file=sys.stderr)
            self.close_connection = True
            self._reply_error(500, f"internal error: {type(exc).__name__}")

    def _reply_error(self, code: int, message: str) -> None:
        if self._responded:  # headers already sent (streamed download): just close
            return
        try:
            self._json(code, {"error": message})
        except OSError:
            pass  # client went away

    def _length(self) -> int:
        raw = self.headers.get("Content-Length", "0")
        try:
            length = int(raw)
        except ValueError:
            raise TaskError(f"invalid Content-Length {raw[:40]!r}") from None
        if length < 0:
            raise TaskError("invalid Content-Length")
        return length

    def _body(self, length: int) -> dict:
        try:
            body = json.loads(self.rfile.read(length) or b"{}")
        except ValueError as exc:  # JSONDecodeError, UnicodeDecodeError
            raise TaskError(f"invalid JSON body: {exc}") from None
        if not isinstance(body, dict):
            raise TaskError("body must be a JSON object")
        for key in TASK_FIELDS:
            if body.get(key) is not None and not isinstance(body[key], str):
                raise TaskError(f"{key} must be a string")
        return body

    def do_POST(self) -> None:
        self._safely(self._post)

    def do_GET(self) -> None:
        self._safely(self._get)

    def _post(self) -> None:
        url = urlparse(self.path)
        length = self._length()
        if url.path == "/uploads":
            # Body: tar / tar.gz archive, or raw file bytes with ?filename=name
            filename = parse_qs(url.query).get("filename", [None])[0]
            warnings: list[str] = []
            upload_id = save_upload(LimitedReader(self.rfile, length), length, filename, warnings)
            return self._json(201, {"upload_id": upload_id, **({"warnings": warnings} if warnings else {})})
        if url.path == "/tasks":
            body = self._body(length)
            opts = resolve_options(body.get("profile"), body.get("policy"),
                                   body.get("model"), body.get("thinking"),
                                   body.get("provider"))
            prompt = body.get("prompt") or ""
            task_id = new_task(prompt, opts, body.get("repo"), body.get("upload_id"))
            threading.Thread(target=run_task, args=(task_id, prompt, opts, body.get("repo")),
                             daemon=True).start()
            return self._json(202, {"id": task_id, **opts})
        parts = url.path.strip("/").split("/")
        if len(parts) == 3 and parts[0] == "tasks" and parts[2] == "review":
            body = self._body(length)
            opts = resolve_options(body.get("profile") or REVIEW_PROFILE, body.get("policy"),
                                   body.get("model"), body.get("thinking"), body.get("provider"))
            review_id, material, prompt = new_review(parts[1], opts)
            threading.Thread(target=run_task, args=(review_id, prompt, opts, None, material),
                             daemon=True).start()
            return self._json(202, {"id": review_id, "review_of": parts[1], **opts})
        self.close_connection = True  # body not read
        self._json(404, {"error": "not found"})

    def _get(self) -> None:
        parts = urlparse(self.path).path.strip("/").split("/")
        if parts == ["health"]:
            return self._json(200, {"ok": True})
        if parts == ["config"]:
            return self._json(200, config())
        if len(parts) >= 2 and parts[0] == "tasks" and ID_RE.match(parts[1]):
            task_dir = DATA_DIR / "tasks" / parts[1]
            if len(parts) == 2 and (task_dir / "status.json").exists():
                return self._json(200, json.loads((task_dir / "status.json").read_text()))
            if parts[2:] == ["output.tar.gz"]:
                # New layout: input/ (before) + work/ (after). Old tasks: work/ (before) + output/.
                src = task_dir / ("work" if (task_dir / "input").is_dir() else "output")
                if src.is_dir():
                    return self._send_tar(src, f"{parts[1]}-output.tar.gz")
            if parts[2:] == ["changes"] and (task_dir / "changes.txt").exists():
                return self._send_file(task_dir / "changes.txt", "text/plain; charset=utf-8")
            if parts[2:] == ["patch"] and (task_dir / "changes.patch").exists():
                return self._send_file(task_dir / "changes.patch", "text/x-diff; charset=utf-8")
            if parts[2:] == ["artifacts.tar.gz"] and (task_dir / "artifacts").is_dir():
                return self._send_tar(task_dir / "artifacts", f"{parts[1]}-artifacts.tar.gz")
            if parts[2:] == ["events"] and (task_dir / "events.jsonl").exists():
                return self._send_file(task_dir / "events.jsonl", "application/x-ndjson")
        self._json(404, {"error": "not found"})

    def _send_file(self, path: Path, ctype: str) -> None:
        self.send_response(200)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(path.stat().st_size))
        self.end_headers()
        with open(path, "rb") as f:
            shutil.copyfileobj(f, self.wfile)

    def _send_tar(self, src: Path, filename: str) -> None:
        self.send_response(200)
        self.send_header("Content-Type", "application/gzip")
        self.send_header("Content-Disposition", f'attachment; filename="{filename}"')
        self.end_headers()  # streamed; connection closes at the end
        self.close_connection = True
        with tarfile.open(fileobj=self.wfile, mode="w|gz") as tar:
            tar.add(src, arcname=".")


# --------------------------------------------------------------------------- CLI

def _exit_on_signal(signum: int, _frame) -> None:
    # SystemExit unwinds the stack, so finally blocks record status and delete sandboxes.
    raise SystemExit(128 + signum)


def main() -> None:
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("serve")
    sub.add_parser("setup")
    sub.add_parser("config")
    for cmd_name in ("run", "chat"):
        r = sub.add_parser(cmd_name)
        r.add_argument("prompt", nargs="?" if cmd_name == "chat" else None, default="")
        r.add_argument("--profile")
        r.add_argument("--policy")
        r.add_argument("--provider", help=f"LLM backend: {' | '.join(PROVIDERS)} (default {DEFAULT_PROVIDER})")
        r.add_argument("--model")
        r.add_argument("--thinking")
        r.add_argument("--repo")
        r.add_argument("--input-tar", help="tar of input files: a path, or '-' for stdin (run only)")
        r.add_argument("--task-id", help="12 hex chars; lets the CLI wrapper find the task afterwards")
    r = sub.add_parser("review", help="re-validate a finished task in a new sandbox")
    r.add_argument("task", help="id of the task to review")
    r.add_argument("--profile", default=REVIEW_PROFILE)
    r.add_argument("--policy")
    r.add_argument("--provider")
    r.add_argument("--model")
    r.add_argument("--thinking")
    r.add_argument("--task-id", help="12 hex chars for the review task")
    a = p.parse_args()
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, _exit_on_signal)
    ensure_gateway()  # CLI registration is cheap and idempotent; not persisted

    if a.cmd == "setup":
        setup()
    elif a.cmd == "config":
        print(json.dumps(config(), indent=2, ensure_ascii=False))
    elif a.cmd == "review":
        try:
            opts = resolve_options(a.profile, a.policy, a.model, a.thinking, a.provider)
            review_id, material, prompt = new_review(a.task, opts, a.task_id)
        except TaskError as exc:
            sys.exit(f"error: {exc}")
        print(f"review {review_id} of task {a.task}: profile={opts['profile']} policy={opts['policy']} "
              f"provider={opts['provider']} model={opts['model']}", file=sys.stderr)
        st = run_task(review_id, prompt, opts, None, material)
        print(json.dumps(st, indent=2, ensure_ascii=False))
        sys.exit(0 if st["status"] == "done" and st.get("verdict") == "PASS" else 1)
    elif a.cmd in ("run", "chat"):
        try:
            opts = resolve_options(a.profile, a.policy, a.model, a.thinking, a.provider)
            upload_id, warnings = None, []
            if a.input_tar:
                if a.input_tar == "-" and a.cmd == "chat":
                    raise TaskError("chat needs the terminal on stdin; pass --input-tar <path>")
                src = sys.stdin.buffer if a.input_tar == "-" else open(a.input_tar, "rb")
                with src:
                    upload_id = save_upload(src, 0, None, warnings)
            try:
                task_id = new_task(a.prompt, opts, a.repo, upload_id, mode=a.cmd, task_id=a.task_id)
            finally:
                # Staged into input/ by hard links: this upload copy is never reused.
                if upload_id:
                    shutil.rmtree(DATA_DIR / "uploads" / upload_id, ignore_errors=True)
            if warnings:
                for w in warnings:
                    print(f"warning: {w}", file=sys.stderr)
                update_status(DATA_DIR / "tasks" / task_id, upload_warnings=warnings)
        except TaskError as exc:
            sys.exit(f"error: {exc}")
        if a.cmd == "chat":
            try:
                st = chat_task(task_id, opts, a.repo, a.prompt)
            except TaskError as exc:
                sys.exit(f"error: {exc}")
            print(f"\nchat {task_id}: {st['status']} - workspace: results/tasks/{task_id}/work/ "
                  f"session: results/tasks/{task_id}/session/", file=sys.stderr)
            sys.exit(0 if st["status"] == "done" else 1)
        print(f"task {task_id}: profile={opts['profile']} policy={opts['policy']} "
              f"provider={opts['provider']} model={opts['model']}", file=sys.stderr)
        st = run_task(task_id, a.prompt, opts, a.repo)
        print(json.dumps(st, indent=2, ensure_ascii=False))
        sys.exit(0 if st["status"] == "done" else 1)
    else:
        reconcile_tasks()
        for item in sweep_stale():
            print(f"+ swept stale {item}", file=sys.stderr)
        server = ThreadingHTTPServer(("0.0.0.0", 3000), Handler)
        threading.Thread(target=reap_sandboxes, daemon=True).start()
        print("orchestrator listening on :3000", file=sys.stderr)
        try:
            server.serve_forever()
        finally:
            stop_active()


if __name__ == "__main__":
    main()
