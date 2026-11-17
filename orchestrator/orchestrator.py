"""Orchestrator: one task = one ephemeral OpenShell sandbox running pi.

Usage:
  orchestrator.py serve        HTTP API on :3000 (see docs/api.md)
  orchestrator.py setup        register gateway + LLM providers (keys present in env)
  orchestrator.py config       print available profiles / policies / providers / models
  orchestrator.py run "<prompt>" [--profile P] [--policy P] [--provider P] [--model M]
                  [--thinking L] [--repo URL] [--input-tar -|FILE]
  orchestrator.py chat ["<first prompt>"] [same options; --input-tar FILE] [--live]
                  [--resume TASK-ID]
                  interactive pi TUI in a sandbox (needs a TTY)
  orchestrator.py stage --task-id ID --input-tar -|FILE
                  extract a tar straight into tasks/<ID>/input/ for a later run/chat --task-id ID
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
import io
import re
import shutil
import signal
import stat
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
SANDBOX_PULL = "/sandbox/.pull"            # incremental pull state: <gen>.stamp / <gen>.list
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


NOT_UTF8_HINT = ("contains bytes that are not valid UTF-8 (usually a console that is not "
                 "UTF-8, e.g. Windows cp1252/cp1258); switch it to UTF-8 (`chcp 65001`) and try again")


def is_utf8(text: str) -> bool:
    """False if `text` holds lone surrogates: bytes Python decoded with surrogateescape
    (argv, a TTY) because they were not UTF-8. Writing them out as UTF-8 would crash."""
    try:
        text.encode("utf-8")
    except UnicodeEncodeError:
        return False
    return True


def check_utf8(text: str, what: str) -> None:
    if not is_utf8(text):
        raise TaskError(f"{what} {NOT_UTF8_HINT}")


# Command traces ("+ ...") and the output of openshell itself. None = stderr. A CLI
# `run`/`preflight` with --format text points it at the task's orchestrator.log, so
# the terminal shows only progress and the result.
TRACE: IO[str] | None = None


def trace_stream() -> IO[str]:
    return TRACE or sys.stderr


def set_trace_log(path: Path | str | None) -> None:
    global TRACE
    if TRACE is not None:
        TRACE.close()
    TRACE = open(path, "a", buffering=1, encoding="utf-8", errors="replace") if path else None


def sh(*args: str, check: bool = True, **kw) -> subprocess.CompletedProcess:
    out = trace_stream()
    print("+", " ".join(args), file=out)
    if "stdout" not in kw and not kw.get("capture_output"):
        kw["stdout"] = out  # keep our own stdout clean (JSON result)
        if TRACE is not None:
            kw.setdefault("stderr", out)  # openshell's spinners and notes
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


def link_tree(src: Path, dest: Path, symlinks: bool = True) -> None:
    """Copy a tree using hard links (same volume: instant, no extra disk), falling
    back to real copies. Safe because no step edits files in place: pull_dir swaps
    in a fresh dir, so input/ (the 3-way merge base) never changes.
    symlinks=True (default) keeps symlinks as symlinks. Never follow them for trees
    that came from a sandbox: a link to e.g. /proc/self/environ would copy the
    orchestrator's secrets into the next sandbox."""
    def link_or_copy(a: str, b: str) -> None:
        if os.path.lexists(b):
            os.unlink(b)  # replace, never write through an existing (linked) file
        try:
            os.link(a, b)
        except OSError:
            shutil.copy2(a, b)
    shutil.copytree(src, dest, symlinks=symlinks, copy_function=link_or_copy, dirs_exist_ok=True)


STAGED = ".staged"  # tasks/<id>/.staged: input/ extracted by `stage`, not yet a task


def is_staged(task_dir: Path) -> bool:
    """A dir made by stage_input (or stage_from_dir) that no task has adopted yet."""
    return ((task_dir / STAGED).is_file() and (task_dir / "input").is_dir()
            and not (task_dir / "status.json").exists())


def _new_stage_dir(task_id: str) -> Path:
    if not ID_RE.match(task_id or ""):
        raise TaskError("task id must be 12 lowercase hex chars")
    task_dir = DATA_DIR / "tasks" / task_id
    try:
        task_dir.mkdir(parents=True)
    except FileExistsError:
        raise TaskError(f"task {task_id} already exists") from None
    return task_dir


def stage_input(task_id: str, stream: IO[bytes]) -> list[str]:
    """Extract a tar stream straight into tasks/<id>/input/ (no uploads/ copy) and
    mark it staged; run/chat --task-id <id> adopt it. Returns the warnings."""
    task_dir = _new_stage_dir(task_id)
    warnings: list[str] = []
    try:
        safe_extract(stream, task_dir / "input", warnings)
        (task_dir / STAGED).write_text(json.dumps({"warnings": warnings}))
    except (tarfile.TarError, OSError, TaskError) as exc:
        shutil.rmtree(task_dir, ignore_errors=True)
        raise TaskError(f"bad upload: {exc}") from exc
    except BaseException:
        shutil.rmtree(task_dir, ignore_errors=True)
        raise
    return warnings


def stage_from_dir(task_id: str, src: Path) -> None:
    """Stage input/ as hard links of a local dir (chat --resume: the previous work/)."""
    task_dir = _new_stage_dir(task_id)
    try:
        if src.is_dir():
            link_tree(src, task_dir / "input", symlinks=True)
        else:
            (task_dir / "input").mkdir()
        (task_dir / STAGED).write_text(json.dumps({"warnings": []}))
    except BaseException:
        shutil.rmtree(task_dir, ignore_errors=True)
        raise


def claim_staged(task_dir: Path) -> list[str] | None:
    """Adopt a staged dir: returns its warnings, None when it is not (or no longer)
    staged. Unlinking .staged is the claim, so two adopters cannot both win."""
    if not is_staged(task_dir):
        return None
    try:
        meta = json.loads((task_dir / STAGED).read_text())
        (task_dir / STAGED).unlink()
    except (OSError, ValueError):
        return None
    warnings = meta.get("warnings") if isinstance(meta, dict) else None
    return [str(w) for w in warnings] if isinstance(warnings, list) else []


def sandbox_sh(name: str, script: str, data: bytes | None = None, timeout: float | None = None) -> bytes:
    """Run a shell snippet in the sandbox (quietly), optionally feeding `data` (< 4 MiB).
    Returns its stdout."""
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
    return proc.stdout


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
    print(f"+ pushed {src} -> {name}:{dest} ({sent / 2**20:.1f} MiB gz, {chunks} chunk(s))",
          file=trace_stream())
    return sent


# Bulky, regenerable dirs, and .git (the sandbox's own baseline repo, or a --repo clone's):
# never pulled back, never a changes.txt row at any depth.
PULL_EXCLUDES = (".venv", "node_modules", "__pycache__", ".pytest_cache", ".git")


def excluded_path(p: str) -> bool:
    return any(part in PULL_EXCLUDES for part in p.split("/"))


def _pull_note(msg: str, log: Path | None, quiet: bool) -> None:
    """Pull progress/failure line: to the terminal, or only to `log` when quiet (chat
    mirror thread: pi's TUI owns the terminal, any print lands in its input box)."""
    if quiet and log:
        with open(log, "a", encoding="utf-8", errors="replace") as f:
            f.write(msg + "\n")
    else:
        print(msg, file=trace_stream())


def pull_dir(name: str, dest: Path, src: str = SANDBOX_WORK, log: Path | None = None,
             quiet: bool = False) -> bool:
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
        # stdin=DEVNULL: never read the user's TTY (the chat mirror runs beside pi's TUI).
        exp = subprocess.Popen(["openshell", "sandbox", "exec", "-n", name, "--no-tty", "--", "sh", "-c", script],
                               stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=errf)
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
        _pull_note(f"+ pull {name}:{src} failed", log, quiet)
        shutil.rmtree(tmp, ignore_errors=True)
        return False
    _swap_in(tmp, dest, old)
    return True


def _swap_in(tmp: Path, dest: Path, old: Path) -> None:
    shutil.rmtree(old, ignore_errors=True)
    if dest.exists():
        dest.rename(old)
    tmp.rename(dest)
    shutil.rmtree(old, ignore_errors=True)


# ---- incremental workspace pull
# Sandbox side: generation <gen> = /sandbox/.pull/<gen>.stamp (touched before scanning)
# + <gen>.list (NUL-separated, sorted ./paths of files, symlinks and dirs, PULL_EXCLUDES
# pruned). A pull "since S" sends only paths whose ctime is newer than S.stamp (ctime
# cannot be set by touch / cp -p) or that are missing from S.list (renamed dirs keep
# their files' ctime). Stdout: "<mode> <list bytes> <changed bytes>\n", the new list,
# the changed list, then a tar of the changed paths. mode=full when S's state is
# missing (or S < 0): everything is sent. Only S's and the new gen's files are kept.

def _find_select() -> str:
    names = " -o ".join(f"-name '{d}'" for d in PULL_EXCLUDES)
    return f"\\( {names} \\) -prune -o \\( -type f -o -type l -o -type d \\)"


def pull_script(src: str, state: str, since: int, emit: bool = True) -> str:
    sel = _find_select()
    script = f'''set -u
W="{src}"; S="{state}"; since={int(since)}; new={int(since) + 1}
mkdir -p "$S" && cd "$W" || exit 90
for f in "$S"/*; do
  case "${{f##*/}}" in "$since.stamp"|"$since.list") ;; *) rm -f "$f" ;; esac
done
# Timestamps are coarse (one clock tick): wait a tick so that every change made after
# the scan below has a ctime strictly newer than this stamp.
touch "$S/$new.stamp" && sleep 0.05 || exit 91
find . -mindepth 1 {sel} -print0 | LC_ALL=C sort -z > "$S/$new.list" || exit 92
'''
    if not emit:
        return script
    return script + f'''mode=full
if [ "$since" -ge 0 ] && [ -f "$S/$since.stamp" ] && [ -f "$S/$since.list" ]; then
  mode=incr
  {{ find . -mindepth 1 {sel} -cnewer "$S/$since.stamp" -print0
     LC_ALL=C comm -z -13 "$S/$since.list" "$S/$new.list"; }} | LC_ALL=C sort -z -u > "$S/$new.changed" || exit 93
else
  cp "$S/$new.list" "$S/$new.changed" || exit 93
fi
printf '%s %s %s\\n' "$mode" "$(wc -c < "$S/$new.list")" "$(wc -c < "$S/$new.changed")" || exit 94
cat "$S/$new.list" "$S/$new.changed" || exit 94
# GNU tar rc 1 = "some files changed while read": the archive is still complete.
tar -C "$W" --ignore-failed-read --warning=no-file-changed --no-recursion --null -T "$S/$new.changed" -cf -
rc=$?; [ $rc -eq 1 ] && rc=0; exit $rc
'''


PULL_LIST_MAX = 256 * 1024 * 1024  # sanity cap on the path lists read into memory


class _PullError(Exception):
    """Incremental pull cannot be applied (bad stream, local state out of sync)."""


def _read_exact(f, n: int) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        chunk = f.read(min(n - len(buf), 1 << 20))
        if not chunk:
            raise _PullError("stream ended early")
        buf += chunk
    return bytes(buf)


def _read_header(f) -> tuple[str, int, int]:
    line = bytearray()
    while not line.endswith(b"\n"):
        c = f.read(1)
        if not c or len(line) > 200:
            raise _PullError("no pull header")
        line += c
    parts = line.decode("ascii", errors="replace").split()
    if len(parts) != 3 or parts[0] not in ("incr", "full") or not all(x.isdigit() for x in parts[1:]):
        raise _PullError(f"bad pull header {bytes(line)[:80]!r}")
    nlist, nchanged = int(parts[1]), int(parts[2])
    if nlist > PULL_LIST_MAX or nchanged > PULL_LIST_MAX:
        raise _PullError("pull lists too large")
    return parts[0], nlist, nchanged


def _list_path(raw: bytes) -> str:
    """'./a/b' from the sandbox list -> 'a/b'; anything that could escape -> error."""
    if not raw.startswith(b"./"):
        raise _PullError(f"bad list entry {raw[:80]!r}")
    rel = os.fsdecode(raw[2:])
    if not rel or any(part in ("", ".", "..") for part in rel.split("/")):
        raise _PullError(f"bad list entry {raw[:80]!r}")
    return rel


def _real_dir(root: Path, rel: str, ok: set[str], create: bool) -> None:
    """Make sure root/rel is a real directory (no symlink on the way), creating it when
    `create`; `ok` caches the dirs already checked."""
    if rel in ok:
        return
    _real_dir(root, os.path.dirname(rel), ok, create)
    p = root / rel
    try:
        st = os.lstat(p)
    except FileNotFoundError:
        if not create:
            raise _PullError(f"{rel}: missing in the previous pull") from None
        os.mkdir(p)
    else:
        if not stat.S_ISDIR(st.st_mode):
            raise _PullError(f"{rel}: not a directory")
    ok.add(rel)


def _link_unchanged(prev: Path, tmp: Path, listing: bytes, changed: bytes) -> int:
    """Fill tmp (which holds the extracted changed paths) with hard links of every
    listed path that did not change, taken from the previous pull. Returns the number
    of paths reused. Raises _PullError when prev does not match the sandbox's state."""
    changed_set = set(changed.split(b"\0"))
    tmp_ok, prev_ok = {""}, {""}
    reused = 0
    for raw in listing.split(b"\0"):
        if not raw or raw in changed_set:
            continue  # changed: extracted from the tar (or unreadable there: skipped, as in a full pull)
        rel = _list_path(raw)
        parent = os.path.dirname(rel)
        _real_dir(tmp, parent, tmp_ok, create=True)
        _real_dir(prev, parent, prev_ok, create=False)
        src, dst = prev / rel, tmp / rel
        try:
            st = os.lstat(src)
        except FileNotFoundError:
            raise _PullError(f"{rel}: missing in the previous pull") from None
        if os.path.lexists(dst):
            continue
        if stat.S_ISDIR(st.st_mode):
            os.mkdir(dst)
            tmp_ok.add(rel)
        elif stat.S_ISREG(st.st_mode) or stat.S_ISLNK(st.st_mode):
            try:
                os.link(src, dst, follow_symlinks=False)  # new name for the same inode, no write
            except OSError:
                if stat.S_ISLNK(st.st_mode):
                    os.symlink(os.readlink(src), dst)
                else:
                    shutil.copy2(src, dst, follow_symlinks=False)
        else:
            continue
        reused += 1
    return reused


def _pull_gen(name: str, dest: Path, since: int, log: Path | None, quiet: bool = False) -> int | None:
    """One pull since generation `since` (-1 = full). Returns the new generation, or
    None on failure (dest untouched)."""
    old = dest.with_name(f".{dest.name}.old")
    if not dest.exists() and old.exists():  # a previous pull died between the two renames
        old.rename(dest)
    tmp = dest.with_name(f".{dest.name}.tmp")
    shutil.rmtree(tmp, ignore_errors=True)
    tmp.mkdir(parents=True)
    script = pull_script(SANDBOX_WORK, SANDBOX_PULL, since)
    ok, mode, listing, changed, why, note = False, "full", b"", b"", "", ""
    with (open(log, "ab") if log else tempfile.TemporaryFile()) as errf:
        # bufsize=0: no read-ahead, so tar gets the stream right after the lists.
        exp = subprocess.Popen(["openshell", "sandbox", "exec", "-n", name, "--no-tty", "--", "sh", "-c", script],
                               stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=errf, bufsize=0)
        watchdog = threading.Timer(XFER_TIMEOUT, exp.kill)  # bounds the header/list reads too
        watchdog.start()
        try:
            mode, nlist, nchanged = _read_header(exp.stdout)
            listing, changed = _read_exact(exp.stdout, nlist), _read_exact(exp.stdout, nchanged)
            untar = subprocess.run(["tar", "-C", str(tmp), "--no-same-owner", "-xf", "-"],
                                   stdin=exp.stdout, stderr=errf, check=False, timeout=XFER_TIMEOUT)
            exp.stdout.close()
            exp.wait(timeout=OP_TIMEOUT)
            ok = exp.returncode == 0 and untar.returncode == 0
            if ok and mode == "incr":
                n = _link_unchanged(dest, tmp, listing, changed)
                note = f"+ pull {name}: {changed.count(0)} changed path(s), {n} reused"
        except subprocess.TimeoutExpired:
            why = f"pull {name}:{SANDBOX_WORK} timed out\n"
            ok = False
        except (_PullError, OSError) as exc:
            why = f"pull {name}:{SANDBOX_WORK} (since {since}): {exc}\n"
            ok = False
        finally:
            watchdog.cancel()
            if exp.poll() is None:
                exp.kill()
            exp.wait()
            if not exp.stdout.closed:
                exp.stdout.close()
        if why:
            errf.write(why.encode(errors="replace"))
        if not ok and not log:
            errf.seek(0)
            sys.stderr.write(errf.read()[-2000:].decode(errors="replace"))
    if not ok:
        _pull_note(f"+ pull {name}:{SANDBOX_WORK} (since {since}) failed", log, quiet)
        shutil.rmtree(tmp, ignore_errors=True)
        return None
    if note:  # after errf is closed, so the log keeps its order
        _pull_note(note, log, quiet)
    _swap_in(tmp, dest, old)
    return since + 1


PULL_STATE = ".pull-gen"  # tasks/<id>/.pull-gen: {"sandbox": name, "gen": last applied gen}


def _read_pull_gen(state: Path, name: str) -> int:
    try:
        st = json.loads(state.read_text())
        gen = st.get("gen") if isinstance(st, dict) and st.get("sandbox") == name else None
        return gen if isinstance(gen, int) and gen >= 0 else -1
    except (OSError, ValueError):
        return -1


def _write_pull_gen(state: Path, name: str, gen: int) -> None:
    tmp = state.with_name(f"{state.name}.{os.getpid()}.{threading.get_ident()}.tmp")
    tmp.write_text(json.dumps({"sandbox": name, "gen": gen}))
    tmp.replace(state)


def pull_work(name: str, task_dir: Path, log: Path | None = None, quiet: bool = False) -> bool:
    """Mirror /sandbox/work into task_dir/work, transferring only what changed since
    the last applied generation; unchanged files are hard links of the previous pull
    (so they keep sharing inodes with input/). Any problem falls back to a full pull.
    Returns False when even that failed (work/ then left untouched)."""
    dest, state = task_dir / "work", task_dir / PULL_STATE
    since = _read_pull_gen(state, name) if dest.is_dir() else -1
    gen = _pull_gen(name, dest, since, log, quiet) if since >= 0 else None
    if gen is None:
        if since >= 0:
            _pull_note(f"+ pull {name}: incremental pull failed, falling back to a full pull", log, quiet)
        gen = _pull_gen(name, dest, -1, log, quiet)
    if gen is None:
        return False
    _write_pull_gen(state, name, gen)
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


def change_rows(before_dir: Path, after_dir: Path) -> tuple[list[tuple[str, str]], list[str], dict, dict]:
    """Rows ('A'|'M'|'D', path) turning before_dir into after_dir, sorted by path.
    Paths under PULL_EXCLUDES (.git, caches) are never rows; paths failing
    valid_change_path are dropped and returned as repr() in `skipped`.
    Returns (rows, skipped, before files, after files)."""
    before, after = tree_files(before_dir), tree_files(after_dir)
    rows = [("A", p) for p in sorted(after.keys() - before.keys())]
    rows += [("M", p) for p in sorted(before.keys() & after.keys()) if not same_file(before[p], after[p])]
    rows += [("D", p) for p in sorted(before.keys() - after.keys())]
    rows = [r for r in rows if not excluded_path(r[1])]
    skipped = [repr(p) for _, p in rows if not valid_change_path(p)]
    rows = sorted((r for r in rows if valid_change_path(r[1])), key=lambda r: r[1])
    return rows, skipped, before, after


def format_rows(rows: list[tuple[str, str]]) -> str:
    return "".join(f"{op}\t{p}\n" for op, p in rows)


def write_changes(task_dir: Path) -> tuple[dict, list[str]]:
    """Compare input/ (before) with work/ (after). Writes changes.txt as
    'A|M|D<TAB>path' lines (read by the ./agent sync step) and changes.patch
    (unified diff, for review). Returns (counts, skipped paths as repr())."""
    rows, skipped, before, after = change_rows(task_dir / "input", task_dir / "work")
    if skipped:
        print(f"+ changes: skipped {len(skipped)} unsafe path(s): {', '.join(skipped[:5])}",
              file=trace_stream())
    (task_dir / "changes.txt").write_text(format_rows(rows), encoding="utf-8")
    write_patch(task_dir / "changes.patch", rows, before, after)
    return {k: sum(1 for op, _ in rows if op == k) for k in ("A", "M", "D")}, skipped


class LiveSnapshots:
    """tasks/<id>/live/ for `chat --live` (applied to --workspace by ./agent while the
    chat runs): 000000/ = input/, then <seq>.changes (rows from snapshot seq-1 to
    work/) followed by <seq>/ = hard-link snapshot of work/ (a dir's existence means
    its .changes is complete), and DONE = the final seq at chat end. Snapshots are
    never deleted here: the wrapper removes the ones it applied.
    `pushed` = {path: sha256 or "-" (deleted)} of the user's edits written into the
    sandbox by apply_pushes(). A snapshot row that only reflects such an edit is listed
    in <seq>.echo, so the wrapper does not write the user's own change back over a newer
    local edit (or report it as a conflict)."""

    def __init__(self, task_dir: Path):
        self.dir = task_dir / "live"
        self.seq = 0
        self.started = False
        self.pushed: dict[str, str] = {}

    def _publish(self, seq: int, src: Path, rows: list[tuple[str, str]] | None,
                 echo: list[str] | None = None) -> None:
        name = f"{seq:06d}"
        if echo:
            tmpe = self.dir / f".tmp-{name}.echo"
            tmpe.write_text("".join(f"{p}\n" for p in echo), encoding="utf-8")
            tmpe.replace(self.dir / f"{name}.echo")
        if rows is not None:
            tmpc = self.dir / f".tmp-{name}.changes"
            tmpc.write_text(format_rows(rows), encoding="utf-8")
            tmpc.replace(self.dir / f"{name}.changes")
        tmpd = self.dir / f".tmp-{name}"
        shutil.rmtree(tmpd, ignore_errors=True)
        link_tree(src, tmpd, symlinks=True)
        tmpd.rename(self.dir / name)

    def start(self, input_dir: Path) -> None:
        self.dir.mkdir(parents=True, exist_ok=True)
        if not (self.dir / "000000").is_dir():
            self._publish(0, input_dir, None)
        self.started = True

    def snapshot(self, work: Path) -> bool:
        """New snapshot when work/ differs from the latest one. Returns True if made."""
        if not self.started or not work.is_dir():
            return False
        rows, _, _, _ = change_rows(self.dir / f"{self.seq:06d}", work)
        if not rows:
            return False
        echo = []
        for op, p in rows:
            want = self.pushed.get(p)
            if want is None:
                continue
            if want == ("-" if op == "D" else _sha256(work / p)):
                echo.append(p)  # the sandbox still holds exactly what the user pushed
            else:
                del self.pushed[p]  # the agent changed it since: a real change again
        self._publish(self.seq + 1, work, rows, echo)
        self.seq += 1
        return True

    def done(self) -> None:
        """Best effort, never raises (also runs on failure/interrupt)."""
        try:
            self.dir.mkdir(parents=True, exist_ok=True)
            tmp = self.dir / ".tmp-DONE"
            tmp.write_text(f"{self.seq:06d}\n")
            tmp.replace(self.dir / "DONE")
        except OSError as exc:
            print(f"warning: writing {self.dir}/DONE failed: {exc}", file=sys.stderr)


def _sha256(f: Path) -> str:
    h = hashlib.sha256()
    with open(f, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _regular_under(root: Path, rel: str) -> Path | None:
    """root/rel when it is a regular file reached through real directories only (no
    symlink at any level), else None."""
    cur = root
    parts = rel.split("/")
    for i, part in enumerate(parts):
        cur = cur / part
        try:
            st = os.lstat(cur)
        except OSError:
            return None
        if i < len(parts) - 1:
            if not stat.S_ISDIR(st.st_mode):
                return None
        elif not stat.S_ISREG(st.st_mode):
            return None
    return cur


# Runs in the sandbox: python3 -c PUSH_APPLY <blob.tar> <work dir>. The tar holds `m`
# (manifest: [{p: path, n: new sha256 or "-" for a delete, ok: [accepted current
# states], x: mode for new files}]) and f/<i> (content of entry i). An entry is written
# only when the sandbox file is currently in one of the `ok` states ("-" = absent), so
# an edit the agent made since the user's base is never overwritten. Prints one status
# per entry as JSON: ok | same (already the new state) | conflict | error.
PUSH_APPLY = r"""
import hashlib, json, os, sys, tarfile
blob, root = sys.argv[1], sys.argv[2]
def sha(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()
def state(p):  # "-" absent, sha256 of a regular file, None = dir / symlink / bad parent
    cur = root
    for c in p.split("/")[:-1]:
        cur = os.path.join(cur, c)
        if os.path.islink(cur):
            return None
        if not os.path.lexists(cur):
            return "-"
        if not os.path.isdir(cur):
            return None
    dst = os.path.join(root, p)
    if not os.path.lexists(dst):
        return "-"
    if os.path.islink(dst) or not os.path.isfile(dst):
        return None
    return sha(dst)
out = []
try:
    with tarfile.open(blob) as t:
        for i, e in enumerate(json.load(t.extractfile("m"))):
            dst = os.path.join(root, e["p"])
            try:
                cur = state(e["p"])
                if cur is not None and cur == e["n"]:
                    out.append("same")
                    continue
                if cur is None or cur not in e["ok"]:
                    out.append("conflict")
                    continue
                if e["n"] == "-":
                    os.unlink(dst)
                else:
                    mode = os.stat(dst).st_mode & 0o7777 if cur != "-" else e["x"]
                    os.makedirs(os.path.dirname(dst), exist_ok=True)
                    tmp = os.path.join(os.path.dirname(dst), ".agent-push.tmp")
                    with t.extractfile("f/%d" % i) as src, open(tmp, "wb") as f:
                        for b in iter(lambda: src.read(1 << 20), b""):
                            f.write(b)
                    os.chmod(tmp, mode)
                    os.replace(tmp, dst)
                out.append("ok")
            except OSError:
                out.append("error")
finally:
    os.unlink(blob)
print(json.dumps(out))
"""

PUSH_DIR = "push"  # tasks/<id>/push/<seq>/: the user's edits during `chat --live`, from ./agent


def _push_batch(name: str, batch: Path, snaps: LiveSnapshots) -> list[tuple[str, str]]:
    """Apply one batch written by ./agent (rows = changes.txt rows from the wrapper's
    base snapshot to the user's workspace; new/<path> = the user's file, base/<path> =
    the base's file) to the sandbox. Returns [(status, path)]."""
    rows = (batch / "rows").read_text(encoding="utf-8", errors="surrogateescape").split("\n")
    results: list[tuple[str, str]] = []
    entries: list[dict] = []
    files: list[Path | None] = []
    for line in rows:
        if not line:
            continue
        op, _, p = line.partition("\t")
        if op not in ("A", "M", "D") or not valid_change_path(p) or excluded_path(p):
            results.append(("refused", p or line))
            continue
        base = _regular_under(batch / "base", p)
        if op == "D":
            if base is None:
                results.append(("refused", p))
                continue
            new, new_sha = None, "-"
        else:
            new = _regular_under(batch / "new", p)
            if new is None:
                results.append(("refused", p))
                continue
            new_sha = _sha256(new)
        base_sha = _sha256(base) if base is not None else "-"
        if new_sha == base_sha:
            results.append(("same", p))
            continue
        ok = sorted({base_sha} | ({snaps.pushed[p]} if p in snaps.pushed else set()))
        mode = 0o755 if new is not None and os.stat(new).st_mode & 0o111 else 0o644
        entries.append({"p": p, "n": new_sha, "ok": ok, "x": mode})
        files.append(new)
    if not entries:
        return results
    with tempfile.TemporaryFile() as tf:
        with tarfile.open(fileobj=tf, mode="w") as t:
            man = json.dumps(entries).encode()
            info = tarfile.TarInfo("m")
            info.size = len(man)
            t.addfile(info, io.BytesIO(man))
            for i, f in enumerate(files):
                if f is not None:
                    t.add(str(f), arcname=f"f/{i}", recursive=False)
        tf.seek(0)
        blob = f"/sandbox/.push-{uuid.uuid4().hex[:8]}.tar"
        first = True
        while True:
            chunk = tf.read(PUSH_CHUNK)
            if not chunk and not first:
                break
            sandbox_sh(name, f'cat {">" if first else ">>"} "{blob}"', chunk)
            first = False
            if len(chunk) < PUSH_CHUNK:
                break
    try:
        out = sandbox_sh(name, f'exec python3 -c \'{PUSH_APPLY}\' "{blob}" "{SANDBOX_WORK}"',
                         timeout=XFER_TIMEOUT)
        states = json.loads(out.decode().strip().splitlines()[-1])
        if not isinstance(states, list) or len(states) != len(entries):
            raise ValueError("bad reply")
    except (RuntimeError, ValueError, IndexError) as exc:
        with contextlib.suppress(RuntimeError):
            sandbox_sh(name, f'rm -f "{blob}"')
        results += [("error", e["p"]) for e in entries]
        raise _PushError(results, str(exc)) from None
    for e, st in zip(entries, states):
        if st in ("ok", "same"):
            snaps.pushed[e["p"]] = e["n"]
        results.append((st if st in ("ok", "same", "conflict") else "error", e["p"]))
    return results


class _PushError(Exception):
    def __init__(self, results: list[tuple[str, str]], why: str):
        super().__init__(why)
        self.results = results


def apply_pushes(name: str, task_dir: Path, snaps: LiveSnapshots, log: Path | None) -> int:
    """Apply every pending tasks/<id>/push/<seq>/ batch in order: each one is answered
    with <seq>.result ('status<TAB>path' lines) and then removed, so the wrapper can
    send the next one. Returns the number of batches handled. Never prints (it runs
    next to pi's TUI); notes go to `log`."""
    push = task_dir / PUSH_DIR
    if not push.is_dir():
        return 0
    done = 0
    for batch in sorted(push.iterdir()):
        if not re.fullmatch(r"\d{6}", batch.name) or batch.is_symlink() or not batch.is_dir():
            continue
        try:
            results = _push_batch(name, batch, snaps)
            why = ""
        except _PushError as exc:
            results, why = exc.results, str(exc)
        except (OSError, UnicodeError) as exc:
            results, why = [], f"{type(exc).__name__}: {exc}"
        tmp = push / f".tmp-{batch.name}.result"
        tmp.write_text("".join(f"{st}\t{p}\n" for st, p in results), encoding="utf-8",
                       errors="surrogateescape")
        tmp.replace(push / f"{batch.name}.result")
        shutil.rmtree(batch, ignore_errors=True)
        n = {k: sum(1 for st, _ in results if st == k) for k in ("ok", "conflict")}
        _pull_note(f"+ push {name} batch {batch.name}: {n['ok']} written, {n['conflict']} conflicts"
                   f"{', failed: ' + why if why else ''}", log, quiet=True)
        done += 1
    return done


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
    check_utf8(prompt, "prompt")
    task_id = task_id or uuid.uuid4().hex[:12]
    task_dir = DATA_DIR / "tasks" / task_id
    staged = task_dir / "input"
    warnings = None
    if task_dir.exists():
        # A dir made by `stage` (input/ already extracted) is adopted, anything else is taken.
        if upload_id and is_staged(task_dir):
            raise TaskError(f"task {task_id} already has staged input; upload_id not allowed")
        warnings = claim_staged(task_dir)
        if warnings is None:
            raise TaskError(f"task {task_id} already exists")
    else:
        staged.mkdir(parents=True)
    if upload_id:
        link_tree(DATA_DIR / "uploads" / upload_id, staged)
    (task_dir / "prompt.txt").write_text(prompt)  # status.json keeps only the first 500 chars
    write_status(task_dir, {"id": task_id, "mode": mode, "status": "queued", "prompt": prompt[:500],
                            "repo": repo, "upload_id": upload_id, **opts, "created": time.time(),
                            "owner": owner_marker(),
                            **({"upload_warnings": warnings} if warnings else {})})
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
                  file=trace_stream())


GIT_BASELINE = (
    f'mkdir -p "{SANDBOX_WORK}" && cd "{SANDBOX_WORK}" || exit 1\n'
    '[ -e .git ] && exit 0  # the workspace brought its own repo: leave it alone\n'
    'git init -q && git config user.name tqt-agent && git config user.email agent@sandbox.invalid &&\n'
    'git -c core.hooksPath=/dev/null add -A -f &&\n'
    'git -c core.hooksPath=/dev/null -c commit.gpgsign=false commit -q --no-verify --allow-empty'
    ' -m "workspace snapshot (before task)"\n')


def _warn(task_dir: Path, msg: str) -> None:
    print(f"warning: {msg}", file=sys.stderr)
    with open(task_dir / "stderr.log", "a") as f:
        f.write(f"warning: {msg}\n")


def create_sandbox(name: str, opts: dict) -> None:
    """Create the sandbox (policy + provider credentials) and push the merged harness."""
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


def prepare_sandbox(name: str, task_dir: Path, opts: dict, repo: str | None,
                    review_src: Path | None = None, session_src: Path | None = None) -> None:
    """Create the sandbox and push harness + workspace (+ review material, + the pi
    session to continue) into it. The workspace becomes a git repo whose first commit
    is the uploaded snapshot, and pull generation 0 (= input/) is recorded so the
    first pull already transfers only what the agent changed."""
    staged = task_dir / "input"
    if repo:  # clone on the orchestrator side so the sandbox needs no GitHub egress
        sh("git", "clone", "--depth", "1", repo, str(staged / "repo"))
    create_sandbox(name, opts)
    if review_src is not None:
        push_dir(name, review_src, SANDBOX_REVIEW)
    if session_src is not None and session_src.is_dir() and any(session_src.iterdir()):
        push_dir(name, session_src, SANDBOX_SESSION_DIR)
    if any(staged.iterdir()):
        push_dir(name, staged)
    try:  # agents use git status / git diff; never fatal
        sandbox_sh(name, GIT_BASELINE, timeout=XFER_TIMEOUT)
    except RuntimeError as exc:
        _warn(task_dir, f"git baseline of the workspace failed: {exc}")
    (task_dir / PULL_STATE).unlink(missing_ok=True)
    try:
        sandbox_sh(name, pull_script(SANDBOX_WORK, SANDBOX_PULL, -1, emit=False), timeout=XFER_TIMEOUT)
        baseline = True
    except RuntimeError as exc:
        _warn(task_dir, f"pull baseline failed (first pull will be a full one): {exc}")
        baseline = False
    link_tree(staged, task_dir / "work", symlinks=True)  # work/ starts equal to input/
    if baseline:
        _write_pull_gen(task_dir / PULL_STATE, name, 0)


def pull_results(name: str, task_dir: Path) -> bool:
    """Workspace, working notes/subagent runs and pi session back into task_dir.
    tar warnings (skipped files) go to the task's stderr.log."""
    log = task_dir / "stderr.log"
    synced = pull_work(name, task_dir, log=log)
    pull_dir(name, task_dir / "artifacts", SANDBOX_ARTIFACTS, log=log)
    pull_dir(name, task_dir / "session", SANDBOX_SESSION_DIR, log=log)
    return synced


def pi_args(opts: dict, resume: bool = False) -> list[str]:
    args = ["pi", "--provider", PROVIDERS[opts["provider"]]["pi"], "--model", opts["model"]]
    if opts.get("thinking"):
        args += ["--thinking", opts["thinking"]]
    if resume:  # pi 1.5.2: "Continue the most recent session for the current directory"
        args.append("--continue")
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
    set_progress(task_dir, "queued")
    result: dict = {}
    try:
        with sandbox_slot(on_wait=lambda: set_progress(
                task_dir, f"queued: waiting for a free sandbox slot (MAX_PARALLEL_SANDBOXES={MAX_PARALLEL})")):
            started = time.time()
            update_status(task_dir, status="running", started=started)
            with sandbox_session(name, task_dir):
                set_progress(task_dir, "preparing sandbox")
                prepare_sandbox(name, task_dir, opts, repo, review_src)
                pi = pi_args(opts) + ["--mode", "json", "--session-dir", SANDBOX_SESSION_DIR]
                t0 = time.monotonic()
                events_file = task_dir / "events.jsonl"
                with open(events_file, "w") as events, \
                        open(task_dir / "stderr.log", "a") as err:  # keeps prepare_sandbox warnings
                    stop = threading.Event()
                    watcher = threading.Thread(target=watch_progress, daemon=True,
                                               args=(task_dir, events_file, stop, started))
                    watcher.start()
                    try:
                        rc = sh("openshell", "sandbox", "exec", "-n", name, "--workdir", SANDBOX_WORK,
                                "--timeout", str(TIMEOUT), *PI_ENV, "--", *pi, prompt,
                                check=False, stdin=subprocess.DEVNULL,  # else pi waits on piped stdin
                                stdout=events, stderr=err, timeout=TIMEOUT + PI_TIMEOUT_GRACE).returncode
                    except subprocess.TimeoutExpired:
                        rc = None
                    finally:
                        stop.set()
                        watcher.join()
                timed_out = rc is None or (rc != 0 and time.monotonic() - t0 >= TIMEOUT)
                set_progress(task_dir, "saving workspace and session", state="running")
                synced = pull_results(name, task_dir)  # also after a timeout: keep partial work
        # Sandbox deleted and slot released: the rest is local work.
        set_progress(task_dir, "computing changes")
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
        finish_status(task_dir, result)
        raise
    return finish_status(task_dir, result)


def chat_task(task_id: str, opts: dict, repo: str | None = None, prompt: str = "",
              live: bool = False, resume_from: Path | None = None) -> dict:
    """Interactive pi TUI inside the sandbox, attached to this process's terminal.
    results/tasks/<id>/work and session/ mirror the sandbox every CHAT_SYNC_SECONDS
    and at exit. live=True also keeps live/ snapshots (LiveSnapshots) for the
    wrapper. resume_from = a previous task dir whose pi session is continued."""
    if not sys.stdin.isatty():
        raise TaskError("chat needs a terminal (use `docker compose exec`, without -T)")
    task_dir = DATA_DIR / "tasks" / task_id
    name = f"chat-{task_id}"
    log = task_dir / "stderr.log"
    snaps = LiveSnapshots(task_dir) if live else None
    try:
        return _chat(task_dir, name, log, opts, repo, prompt, snaps, resume_from)
    finally:
        if snaps is not None:
            snaps.done()  # also on failure / interrupt, so the wrapper's loop ends


def _chat(task_dir: Path, name: str, log: Path, opts: dict, repo: str | None, prompt: str,
          snaps: LiveSnapshots | None, resume_from: Path | None) -> dict:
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
                prepare_sandbox(name, task_dir, opts, repo,
                                session_src=resume_from / "session" if resume_from else None)
                if snaps is not None:
                    snaps.start(task_dir / "input")  # after a --repo clone: it is part of the base
                pi = pi_args(opts, resume=resume_from is not None) + ["--session-dir", SANDBOX_SESSION_DIR]
                if prompt:
                    pi.append(prompt)
                term = [a for kv in (f"TERM={os.environ.get('TERM', 'xterm-256color')}",
                                     f"COLORTERM={os.environ.get('COLORTERM', 'truecolor')}")
                        for a in ("--env", kv)]
                # Keep results/tasks/<id>/work + session mirrored while the TUI runs.
                stop = threading.Event()

                def mirror() -> None:
                    # Back off on large workspaces: never spend more than ~1/4 of the time pulling.
                    delay = CHAT_SYNC_SECONDS
                    while not stop.wait(delay):
                        t0 = time.monotonic()
                        try:  # never print here: pi's TUI owns the terminal
                            if snaps is not None and snaps.started:
                                apply_pushes(name, task_dir, snaps, log)  # the user's edits first
                            if pull_work(name, task_dir, log=log, quiet=True) and snaps is not None:
                                snaps.snapshot(task_dir / "work")
                            pull_dir(name, task_dir / "session", SANDBOX_SESSION_DIR, log=log, quiet=True)
                        except Exception as exc:  # noqa: BLE001 - keep mirroring
                            with open(log, "a") as f:
                                f.write(f"mirror: {type(exc).__name__}: {exc}\n")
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
        if snaps is not None:
            try:
                snaps.snapshot(task_dir / "work")
            except Exception as exc:  # noqa: BLE001 - the chat result still counts
                _warn(task_dir, f"final live snapshot failed: {exc}")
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


RESUME_OPTIONS = ("profile", "policy", "provider", "model", "thinking")


def resume_source(task_id: str) -> tuple[Path, dict]:
    """(task dir, status) of a finished chat/run whose pi session can be continued."""
    if not ID_RE.match(task_id or ""):
        raise TaskError("task id must be 12 lowercase hex chars")
    src = DATA_DIR / "tasks" / task_id
    if not (src / "status.json").exists():
        raise TaskError(f"unknown task {task_id}")
    st = read_status(src)
    if st.get("mode") not in ("chat", "run"):
        raise TaskError(f"task {task_id} is a {st.get('mode')} task; only chat/run can be resumed")
    if st.get("status") in ("queued", "running"):
        raise TaskError(f"task {task_id} is still {st['status']}")
    if not (src / "session").is_dir():
        raise TaskError(f"task {task_id} has no saved session to continue")
    return src, st


def inherit_options(given: dict, prev: dict) -> dict:
    """Options not given (None) default to the resumed task's. The model is inherited
    only while the provider stays the same (another backend has other model ids)."""
    out = {k: given.get(k) if given.get(k) is not None else prev.get(k) for k in RESUME_OPTIONS}
    if given.get("model") is None and out["provider"] != prev.get("provider"):
        out["model"] = None
    return out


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


# stopReason "length": Gemini 4 thinking shares the output budget (maxTokens in
# harness/_shared/models.json), so a long reasoning turn can stop before the answer.
TRUNCATED_ERROR = ("output truncated (stopReason length): the model hit its output limit; "
                   "retry with a lower --thinking level or split the request")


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
                error = TRUNCATED_ERROR
            else:
                error = None  # a later successful reply supersedes earlier failures
            parts = [c.get("text", "") for c in msg.get("content", []) if c.get("type") == "text"]
            text = "".join(parts) or text
    return text, error, usage


# --------------------------------------------------------------------------- preflight
#
# `./agent run` on a terminal asks its questions BEFORE the run, so the run itself never
# has to: a short sandbox pass (skills prompt-refiner + autorun-preflight in preflight
# mode; only the workspace file names, not its contents) turns the request into a
# refined prompt, scope, done criteria, limits and at most PREFLIGHT_MAX_QUESTIONS
# questions with default answers (JSON). The user answers on the terminal and confirms;
# the confirmed contract lands in preflight/<task id>/preflight.json and
# `run --task-id <id>` adopts it as the task prompt (the dir moves to tasks/<id>/preflight/).

PREFLIGHT_TIMEOUT = int(os.environ.get("PREFLIGHT_TIMEOUT_SECONDS", "300"))
PREFLIGHT_MAX_QUESTIONS = 3
PREFLIGHT_MAX_FILES = 200
PREFLIGHT_HEADING = "## Preflight (confirmed by the user before the run)"
PREFLIGHT_SHAPE = ('{"refined_prompt": "...", "scope": "...", "out_of_scope": "...", '
                   '"done_criteria": ["..."], "limits": "...", "assumptions": ["..."], '
                   '"questions": [{"question": "...", "default": "..."}]}')


class PreflightCancelled(Exception):
    """The user declined to start the run (or closed the terminal)."""


def preflight_dir(task_id: str) -> Path:
    return DATA_DIR / "preflight" / task_id


def staged_files(task_id: str) -> tuple[list[str], int]:
    """First PREFLIGHT_MAX_FILES file names of the staged workspace, and the total count."""
    staged = DATA_DIR / "tasks" / task_id / "input"
    names: list[str] = []
    total = 0
    for root, dirs, files in os.walk(staged) if staged.is_dir() else []:
        dirs.sort()
        for f in sorted(files):
            total += 1
            if len(names) < PREFLIGHT_MAX_FILES:
                names.append(str((Path(root) / f).relative_to(staged)))
    return names, total


def preflight_request(prompt: str, files: list[str], total: int) -> str:
    listing = "\n".join(files) or "(no files)"
    if total > len(files):
        listing += f"\n... and {total - len(files)} more"
    return (
        "PREFLIGHT MODE. Do not do the task, do not create or change files, do not delegate. "
        "This pass only prepares what the orchestrator shows the user before the real run; "
        "the run itself will not be able to ask anything.\n"
        "Apply the `prompt-refiner` skill, then the `autorun-preflight` skill (preflight mode) "
        "to the user request below. Reply with ONLY one JSON object (no code fence, no other "
        f"text) of this shape:\n{PREFLIGHT_SHAPE}\n"
        f"At most {PREFLIGHT_MAX_QUESTIONS} questions, each with a sensible default answer; "
        "[] when the request is already clear. Write every value in the language of the "
        "user request.\n\n"
        f"Workspace files uploaded for the run ({total}; contents are not available in this "
        f"pass):\n{listing}\n\n"
        f"User request:\n<<<\n{prompt}\n>>>"
    )


def parse_preflight(text: str) -> dict:
    """Validate the preflight reply (prose or a code fence around the JSON is tolerated)."""
    start, end = text.find("{"), text.rfind("}")
    try:
        raw = json.loads(text[start:end + 1]) if 0 <= start < end else None
    except json.JSONDecodeError:
        raw = None
    if not isinstance(raw, dict):
        raise TaskError("preflight reply is not a JSON object")

    def txt(v, cap: int = 4000) -> str:
        return v.strip()[:cap] if isinstance(v, str) else ""

    def items(v) -> list[str]:
        vals = v if isinstance(v, list) else [v]
        return [t for t in (txt(x, 1000) for x in vals) if t][:10]

    questions = []
    for q in raw.get("questions") if isinstance(raw.get("questions"), list) else []:
        if isinstance(q, str):
            q = {"question": q}
        if isinstance(q, dict) and txt(q.get("question")):
            questions.append({"question": txt(q["question"], 1000), "default": txt(q.get("default"), 1000)})
    spec = {"refined_prompt": txt(raw.get("refined_prompt"), 20000), "scope": txt(raw.get("scope")),
            "out_of_scope": txt(raw.get("out_of_scope")), "done_criteria": items(raw.get("done_criteria")),
            "limits": txt(raw.get("limits")), "assumptions": items(raw.get("assumptions")),
            "questions": questions[:PREFLIGHT_MAX_QUESTIONS]}
    if not spec["refined_prompt"]:
        raise TaskError("preflight reply has no refined_prompt")
    return spec


def compose_preflight_prompt(original: str, spec: dict, answers: list[dict], note: str) -> str:
    """The run's prompt: refined request + the contract the user confirmed."""
    lines = [spec["refined_prompt"], "", PREFLIGHT_HEADING,
             "The user confirmed this before the run. It is the task contract: follow it and do "
             "not ask questions during the run.", "",
             "Original request (it wins if the refined text above conflicts with it):",
             "<<<", original, ">>>", ""]
    for label, key in (("Scope", "scope"), ("Out of scope", "out_of_scope"), ("Limits", "limits")):
        if spec[key]:
            lines.append(f"- {label}: {spec[key]}")
    for label, key in (("Done when", "done_criteria"), ("Assumptions", "assumptions")):
        if spec[key]:
            lines.append(f"- {label}:")
            lines += [f"  - {v}" for v in spec[key]]
    if answers:
        lines.append("- Answers from the user:")
        for a in answers:
            lines += [f"  - Q: {a['question']}", f"    A: {a['answer']}"]
    if note:
        lines.append(f"- Note from the user: {note}")
    return "\n".join(lines).rstrip() + "\n"


def run_preflight_pass(task_id: str, prompt: str, opts: dict, work: Path) -> dict:
    """One short pi call in a throwaway sandbox; returns the validated spec."""
    files, total = staged_files(task_id)
    name = f"pre-{task_id}"  # OpenShell 0.1.8: sandbox names are at most 19 chars
    events_file = work / "events.jsonl"
    with sandbox_slot(on_wait=lambda: print("preflight: waiting for a free sandbox slot...", file=sys.stderr)), \
            sandbox_session(name, work):
        create_sandbox(name, opts)
        sandbox_sh(name, f'mkdir -p "{SANDBOX_WORK}"')
        pi = pi_args(opts) + ["--mode", "json", "--session-dir", SANDBOX_SESSION_DIR]
        with open(events_file, "w") as events, open(work / "stderr.log", "a") as err:
            try:
                rc = sh("openshell", "sandbox", "exec", "-n", name, "--workdir", SANDBOX_WORK,
                        "--timeout", str(PREFLIGHT_TIMEOUT), *PI_ENV, "--", *pi,
                        preflight_request(prompt, files, total),
                        check=False, stdin=subprocess.DEVNULL, stdout=events, stderr=err,
                        timeout=PREFLIGHT_TIMEOUT + PI_TIMEOUT_GRACE).returncode
            except subprocess.TimeoutExpired:
                raise TaskError(f"preflight timed out after {PREFLIGHT_TIMEOUT}s") from None
    text, llm_error, _ = parse_events(events_file)
    if llm_error or rc != 0:
        raise TaskError(f"preflight failed: {llm_error or f'pi exit code {rc}'}")
    return parse_preflight(text)


def _show_spec(spec: dict, out: IO[str]) -> None:
    w = out.write
    w("\n== Refined task ==\n" + spec["refined_prompt"] + "\n")
    for label, key in (("Scope", "scope"), ("Out of scope", "out_of_scope"), ("Limits", "limits")):
        if spec[key]:
            w(f"\n{label}: {spec[key]}\n")
    for label, key in (("Done when", "done_criteria"), ("Assumptions", "assumptions")):
        if spec[key]:
            w(f"\n{label}:\n" + "".join(f"  - {v}\n" for v in spec[key]))


def preflight(task_id: str, prompt: str, opts: dict, inp: IO[str] = sys.stdin,
              out: IO[str] = sys.stderr) -> Path | None:
    """Ask the user before the run. Returns preflight/<id>/ holding preflight.json, or
    None when the user chose to run the original prompt after a failed pass.
    Raises PreflightCancelled when the user says no."""
    work = preflight_dir(task_id)
    shutil.rmtree(work, ignore_errors=True)
    work.mkdir(parents=True)
    (work / "owner.json").write_text(json.dumps(owner_marker()))  # for reap_sandboxes
    if TRACE is not None:  # quiet CLI: command traces stay with the preflight
        set_trace_log(work / "orchestrator.log")

    def ask(question: str) -> str:
        out.write(question)
        out.flush()
        while True:
            line = inp.readline()
            if not line:
                raise PreflightCancelled("no answer (input closed)")
            if is_utf8(line):
                return line.strip()
            out.write(f"preflight: that answer {NOT_UTF8_HINT}\n{question}")
            out.flush()

    out.write("preflight: refining the request and preparing questions (Ctrl-C cancels)...\n")
    out.flush()
    try:
        spec = run_preflight_pass(task_id, prompt, opts, work)
    except (TaskError, RuntimeError, OSError, subprocess.SubprocessError) as exc:  # sandbox or LLM
        out.write(f"preflight: {exc}\n")
        if ask("Run with the original prompt, without preflight? [Y/n] ").lower() in ("n", "no"):
            raise PreflightCancelled("cancelled by the user") from None
        shutil.rmtree(work, ignore_errors=True)
        return None
    _show_spec(spec, out)
    answers = []
    for i, q in enumerate(spec["questions"], 1):
        hint = f"\n   [Enter = {q['default']}]" if q["default"] else ""
        a = ask(f"\nQ{i}. {q['question']}{hint}\n> ")
        answers.append({"question": q["question"], "answer": a or q["default"] or "(no answer)"})
    note = ""
    while True:
        c = ask("\nStart the run with this? [Y]es / [n]o / [e] add a note for the agent: ").lower()
        if c in ("", "y", "yes"):
            break
        if c in ("n", "no"):
            raise PreflightCancelled("cancelled by the user")
        if c in ("e", "note"):
            note = (note + "\n" + ask("Note: ")).strip()
    (work / "preflight.json").write_text(json.dumps({
        "original_prompt": prompt, "spec": spec, "answers": answers, "note": note,
        "prompt": compose_preflight_prompt(prompt, spec, answers, note), "confirmed": time.time(),
    }, indent=2, ensure_ascii=False), encoding="utf-8", errors="backslashreplace")  # never lose the Q&A
    out.write("preflight: confirmed; the run will not ask anything else.\n")
    return work


def adopt_preflight(task_id: str, prompt: str) -> tuple[str, Path] | None:
    """(confirmed prompt, preflight dir) for `run --task-id`, None without a preflight."""
    d = preflight_dir(task_id)
    try:
        data = json.loads((d / "preflight.json").read_text())
    except FileNotFoundError:
        return None
    except (OSError, ValueError) as exc:
        raise TaskError(f"unreadable preflight for task {task_id}: {exc}") from exc
    if data.get("original_prompt") != prompt or not isinstance(data.get("prompt"), str):
        raise TaskError(f"the preflight of task {task_id} was made for a different prompt")
    return data["prompt"], d


# --------------------------------------------------------------------------- CLI output
#
# `run --format text` (what ./agent uses on a terminal): a short header, then the
# agent's report and the files that really changed, instead of the status JSON.

class Style:
    def __init__(self, color: bool) -> None:
        self.color = color

    def _sgr(self, code: str, text: str) -> str:
        return f"\033[{code}m{text}\033[0m" if self.color else text

    def bold(self, t: str) -> str:
        return self._sgr("1", t)

    def dim(self, t: str) -> str:
        return self._sgr("2", t)

    def green(self, t: str) -> str:
        return self._sgr("1;32", t)

    def red(self, t: str) -> str:
        return self._sgr("1;31", t)


def _fmt_duration(seconds: float) -> str:
    s = int(round(seconds))
    return f"{s // 60}m {s % 60:02d}s" if s >= 60 else f"{s}s"


def _fmt_tokens(n: int) -> str:
    return f"{n / 1000:.1f}k" if n >= 1000 else str(n)


def render_header(task_id: str, opts: dict, style: Style) -> str:
    return style.dim(f"task {task_id} · {opts['profile']} profile · policy {opts['policy']} · "
                     f"{opts['provider']} {opts['model']}")


def render_result(st: dict, task_dir: Path, style: Style, max_files: int = 15) -> str:
    """Human-readable end of a run: status line, agent report, changed files, where to look."""
    tid, status = st.get("id", task_dir.name), st.get("status", "?")
    ok = status == "done"
    head = [style.green("✓ done") if ok else style.red(f"✗ {status}")]
    progress = st.get("progress") or {}
    elapsed = progress.get("elapsed_s")
    if elapsed is None and st.get("finished") and st.get("started"):
        elapsed = st["finished"] - st["started"]
    if elapsed is not None:
        head.append(_fmt_duration(elapsed))
    if progress.get("turns"):
        head.append(f"{progress['turns']} turns")
    usage = st.get("usage") or {}
    if usage.get("input") or usage.get("output"):
        head.append(f"{_fmt_tokens(usage.get('input', 0))} tokens in / {_fmt_tokens(usage.get('output', 0))} out")
    if st.get("subagents"):
        head.append(f"{st['subagents']} subagent runs")
    lines = ["", " · ".join(head)]
    if st.get("error"):
        lines.append(style.red("error: ") + _plain(str(st["error"]), 400))
    summary = (st.get("summary") or "").strip()
    if summary:
        lines.append("")
        for ln in summary.splitlines():
            m = re.match(r"^#{1,6}\s+(.*)$", ln)
            lines.append(style.bold(m.group(1)) if m else ln)
    try:
        rows = [ln.split("\t", 1) for ln in (task_dir / "changes.txt").read_text(encoding="utf-8").splitlines()
                if "\t" in ln]
    except OSError:
        rows = None
    lines.append("")
    if rows is not None:
        counts = st.get("changes") or {}
        lines.append(style.bold(f"Files changed in the workspace ({len(rows)})")
                     + (style.dim(f"  {counts.get('A', 0)} added, {counts.get('M', 0)} modified, "
                                  f"{counts.get('D', 0)} deleted") if rows else ""))
        lines += [f"  {op}  {path}" for op, path in rows[:max_files]]
        if len(rows) > max_files:
            lines.append(style.dim(f"  ... {len(rows) - max_files} more in results/tasks/{tid}/changes.txt"))
    rel = f"results/tasks/{tid}"
    lines += ["", style.dim(f"Workspace  {rel}/work/"), style.dim(f"Notes      ./agent artifacts {tid}"),
              style.dim(f"Log        {rel}/orchestrator.log")]
    return "\n".join(lines)


# ----------------------------------------------------------------- live progress
#
# While `pi --mode json` runs, its event stream (events.jsonl) is tailed and folded
# into status.json: `state` (queued / running / retrying / done / failed / error) and
# `progress` (current step, running tools, turn count, elapsed time, tokens).
# `status` keeps its old vocabulary (queued / running / done / failed / error): a
# retry is `status: running` + `state: retrying`, so existing pollers keep working.
# Event names are pi 1.5.2's (docs/json.md of the package and its agent session):
# `agent_end` only closes one low-level run (a retry can follow); `agent_settled`
# is the final "nothing left to do" signal.

PROGRESS_POLL = float(os.environ.get("PROGRESS_POLL_SECONDS", "1"))  # tail interval
PROGRESS_HEARTBEAT = 5.0  # rewrite status.json at least this often (fresh elapsed_s)
# Only these events change progress; others (message_update, tool_execution_update:
# by far the most and the largest lines) are skipped without json.loads.
PROGRESS_EVENTS = frozenset((
    "agent_start", "agent_end", "agent_settled", "turn_start", "turn_end", "message_start",
    "message_end", "tool_execution_start", "tool_execution_end", "auto_retry_start",
    "auto_retry_end", "compaction_start", "compaction_end"))
_EVENT_TYPE_RE = re.compile(rb'"type"\s*:\s*"([a-z_]+)"')
_UNSAFE_CHARS_RE = re.compile(r'["\\\x00-\x1f\x7f]+')


def _plain(text, limit: int = 160) -> str:
    """One line without quotes / backslashes / control chars: the CLI wrappers read
    progress.line from status.json with grep/sed, not a JSON parser."""
    return _UNSAFE_CHARS_RE.sub(" ", str(text)).strip()[:limit]


def _tokens(n: int) -> str:
    return f"{n / 1000:.1f}k" if n >= 1000 else str(n)


class ProgressTracker:
    """Folds pi JSON events into a progress dict. Pure (no I/O): feed(event) returns
    True when the progress changed; snapshot() renders it."""

    def __init__(self) -> None:
        self.step = "starting pi"
        self.phase = "starting"  # starting | model | tool | retrying | compacting | settled
        self.turns = 0
        self.tool_calls = 0
        self.tool_errors = 0
        self.tools: dict[str, str] = {}  # toolCallId -> toolName, still running
        self.retries = 0
        self.retry: dict | None = None
        self.tokens = {"input": 0, "output": 0, "cost": 0.0}
        self.last_error: str | None = None
        self.settled = False
        self.aborted = False

    @property
    def state(self) -> str:
        return "retrying" if self.phase == "retrying" else "running"

    def _turn(self, what: str) -> str:
        return f"turn {self.turns}: {what}" if self.turns else what

    def _after_tools(self) -> None:
        if self.tools:
            self.phase, self.step = "tool", self._turn("running " + ", ".join(sorted(set(self.tools.values()))))
        else:
            self.phase, self.step = "model", self._turn("waiting for model")

    def feed(self, ev) -> bool:
        if not isinstance(ev, dict):
            return False
        before = self.snapshot(0.0)
        t = ev.get("type")
        retrying = self.phase == "retrying" and self.retry is not None
        if t in ("agent_start", "turn_start") and retrying:
            # pi re-runs the failed turn after auto_retry_start: same turn, still retrying.
            self.step = f"retry {self.retry['attempt']}/{self.retry['max_attempts']}: waiting for model"
        elif t == "agent_start":
            self.settled = False
            self.phase, self.step = "model", self._turn("waiting for model")
        elif t == "turn_start":
            self.turns += 1
            self.tools.clear()
            self.phase, self.step = "model", self._turn("waiting for model")
        elif t == "message_start":
            if (ev.get("message") or {}).get("role") == "assistant":
                if retrying:  # the retried call is under way
                    self.step = f"retry {self.retry['attempt']}/{self.retry['max_attempts']}: model responding"
                else:
                    self.phase, self.step = "model", self._turn("model responding")
        elif t == "message_end":
            msg = ev.get("message") or {}
            if msg.get("role") == "assistant":
                u = msg.get("usage") or {}
                self.tokens["input"] += u.get("input", 0) or 0
                self.tokens["output"] += u.get("output", 0) or 0
                self.tokens["cost"] += (u.get("cost") or {}).get("total", 0.0) or 0.0
                if msg.get("stopReason") == "error":
                    self.last_error = _plain(msg.get("errorMessage") or "LLM error", 300)
                elif msg.get("stopReason") != "aborted":
                    self.last_error = None
        elif t == "tool_execution_start":
            self.tool_calls += 1
            self.tools[str(ev.get("toolCallId"))] = _plain(ev.get("toolName") or "tool", 40)
            self._after_tools()
        elif t == "tool_execution_end":
            self.tools.pop(str(ev.get("toolCallId")), None)
            if ev.get("isError"):
                self.tool_errors += 1
            self._after_tools()
        elif t == "turn_end":
            self.tools.clear()
            if self.phase != "retrying":
                self.phase, self.step = "model", self._turn("turn finished")
        elif t == "auto_retry_start":
            self.retries += 1
            self.retry = {"attempt": ev.get("attempt"), "max_attempts": ev.get("maxAttempts"),
                          "delay_ms": ev.get("delayMs"), "error": _plain(ev.get("errorMessage") or "", 300)}
            delay = ev.get("delayMs")
            wait = f" in {delay / 1000:.0f}s" if isinstance(delay, (int, float)) else ""
            self.phase = "retrying"
            self.step = (f"retrying ({ev.get('attempt')}/{ev.get('maxAttempts')}){wait}: "
                         f"{_plain(ev.get('errorMessage') or 'LLM error', 100)}")
        elif t == "auto_retry_end":
            self.retry = None
            if ev.get("success"):
                self._after_tools()
            else:
                self.last_error = _plain(ev.get("finalError") or self.last_error or "retry failed", 300)
                self.phase, self.step = "model", f"retries exhausted: {_plain(self.last_error, 100)}"
        elif t == "compaction_start":
            self.phase, self.step = "compacting", f"compacting context ({_plain(ev.get('reason') or '?', 20)})"
        elif t == "compaction_end":
            self._after_tools()
        elif t == "agent_end":
            # Not final: pi may still retry, recover from an overflow or run queued work.
            if not ev.get("willRetry") and self.phase != "retrying":
                self.phase, self.step = "model", "finishing"
        elif t == "agent_settled":
            self.settled, self.aborted = True, bool(ev.get("aborted"))
            self.tools.clear()
            self.retry = None
            self.phase, self.step = "settled", "aborted" if self.aborted else "agent finished"
        else:
            return False
        return self.snapshot(0.0) != before

    def snapshot(self, elapsed: float) -> dict:
        tok = self.tokens["input"] + self.tokens["output"]
        prog = {"step": self.step, "phase": self.phase, "tools_running": sorted(set(self.tools.values())),
                "turns": self.turns, "tool_calls": self.tool_calls, "tool_errors": self.tool_errors,
                "retries": self.retries, "retry": self.retry,
                "tokens": {**self.tokens, "cost": round(self.tokens["cost"], 6), "total": tok},
                "last_error": self.last_error, "settled": self.settled, "aborted": self.aborted,
                "elapsed_s": round(elapsed, 1)}
        prog["line"] = progress_line(prog)
        return prog


def progress_line(prog: dict) -> str:
    """One-line summary (progress.line) shown by the CLI wrappers."""
    tok = prog.get("tokens") or {}
    line = (f"{prog.get('step', '')} | turns {prog.get('turns', 0)}, tool calls {prog.get('tool_calls', 0)}, "
            f"tokens {_tokens(tok.get('input', 0))} in / {_tokens(tok.get('output', 0))} out")
    if prog.get("retries"):
        line += f", retries {prog['retries']}"
    return _plain(line, 300)


def feed_event_line(tracker: ProgressTracker, line: bytes) -> bool:
    """Parse one events.jsonl line only if its type matters for progress."""
    m = _EVENT_TYPE_RE.search(line, 0, 200)  # pi writes "type" first
    if not m or m.group(1).decode() not in PROGRESS_EVENTS:
        return False
    try:
        return tracker.feed(json.loads(line))
    except ValueError:
        return False


class EventTail:
    """Reads the complete lines appended to a file since the last call."""

    def __init__(self, path: Path) -> None:
        self.path, self.pos, self.rest = path, 0, b""

    def lines(self, final: bool = False) -> list[bytes]:
        try:
            with open(self.path, "rb") as f:
                f.seek(self.pos)
                data = f.read()
                self.pos = f.tell()
        except OSError:
            return []
        parts = (self.rest + data).split(b"\n")
        self.rest = b"" if final else parts.pop()
        return [p for p in parts if p.strip()]


def set_progress(task_dir: Path, step: str, **fields) -> dict:
    """Progress outside pi (sandbox setup, result pull): keeps earlier counters."""
    with status_lock(task_dir):
        st = read_status(task_dir)
        prog = st.get("progress") if isinstance(st.get("progress"), dict) else {}
        started = st.get("started") or st.get("created") or time.time()
        prog = {**prog, "step": step, "phase": "orchestrator", "tools_running": [], "retry": None,
                "elapsed_s": round(time.time() - started, 1)}
        prog["line"] = progress_line(prog) if "turns" in prog else _plain(step, 300)  # counters once pi ran
        st.update(progress=prog, **fields)
        write_status(task_dir, st)
        return st


def finish_status(task_dir: Path, result: dict) -> dict:
    """Final status.json of a run: result fields + a last progress step."""
    step = result.get("status") or "error"
    if result.get("error"):
        step += f": {_plain(result['error'], 120)}"
    return set_progress(task_dir, step, **result, finished=time.time())


def watch_progress(task_dir: Path, events_file: Path, stop: threading.Event,
                   started: float) -> ProgressTracker:
    """Thread body: tail events_file into status.json until stop is set (then one
    last read). status.json is written when progress changed, else every
    PROGRESS_HEARTBEAT s (elapsed time)."""
    tracker, tail, last_write = ProgressTracker(), EventTail(events_file), 0.0
    while True:
        done = stop.wait(PROGRESS_POLL)
        changed = False
        for line in tail.lines(final=done):
            changed |= feed_event_line(tracker, line)
        now = time.monotonic()
        if changed or done or now - last_write >= PROGRESS_HEARTBEAT:
            try:
                update_status(task_dir, state=tracker.state,
                              progress=tracker.snapshot(time.time() - started))
            except (OSError, ValueError) as exc:  # never kill the task over progress
                print(f"warning: progress {task_dir.name}: {exc}", file=sys.stderr)
            last_write = now
        if done:
            return tracker


def write_status(task_dir: Path, status: dict) -> None:
    """Atomic replace. Read-modify-write callers hold status_lock (update_status).
    `state` follows `status` except while running, where it may be `retrying`."""
    if status.get("status") != "running" or status.get("state") not in ("running", "retrying"):
        status["state"] = status.get("status")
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


SANDBOX_NAME_RE = re.compile(r"^(task|chat|pre)-([a-f0-9]{12})$")


def reap_sandboxes() -> list[str]:
    """Delete task-*/chat-*/pre-* (preflight) sandboxes no live task owns (left by a dead process).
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
            if m.group(1) == "pre":  # preflight: no status.json yet: preflight/<id>/owner.json
                st = {"status": "running",
                      "owner": json.loads((preflight_dir(m.group(2)) / "owner.json").read_text())}
            else:
                st = read_status(DATA_DIR / "tasks" / m.group(2))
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
    """Serve startup: drop uploads, results/.incoming files and preflights no run
    adopted, older than UPLOAD_TTL."""
    cutoff = (now or time.time()) - UPLOAD_TTL
    removed = []
    for d in (DATA_DIR / "uploads", DATA_DIR / ".incoming", DATA_DIR / "preflight"):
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
    # `stage` output that no run/chat adopted (wrapper killed in between).
    for d in (DATA_DIR / "tasks").glob("*") if (DATA_DIR / "tasks").is_dir() else []:
        try:
            if ID_RE.match(d.name) and is_staged(d) and (d / STAGED).stat().st_mtime < cutoff:
                shutil.rmtree(d)
                removed.append(d)
        except OSError as exc:
            print(f"warning: sweep {d}: {exc}", file=sys.stderr)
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


def _open_input(path: str) -> IO[bytes]:
    if path == "-":
        return sys.stdin.buffer
    try:
        return open(path, "rb")
    except OSError as exc:
        raise TaskError(f"cannot read {path}: {exc}") from None


def main() -> None:
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("serve")
    sub.add_parser("setup")
    sub.add_parser("config")
    for cmd_name in ("run", "chat", "preflight"):
        r = sub.add_parser(cmd_name, help="ask the user a few questions before `run --task-id` "
                                          "(needs a terminal)" if cmd_name == "preflight" else None)
        r.add_argument("prompt", nargs="?" if cmd_name == "chat" else None, default="")
        r.add_argument("--profile")
        r.add_argument("--policy")
        r.add_argument("--provider", help=f"LLM backend: {' | '.join(PROVIDERS)} (default {DEFAULT_PROVIDER})")
        r.add_argument("--model")
        r.add_argument("--thinking")
        r.add_argument("--repo")
        r.add_argument("--input-tar", help="tar of input files: a path, or '-' for stdin (run only)")
        r.add_argument("--task-id", help="12 hex chars; lets the CLI wrapper find the task afterwards; "
                                         "adopts input staged by `stage --task-id`")
        if cmd_name in ("run", "preflight"):
            r.add_argument("--format", choices=("json", "text"), default="json",
                           help="text: readable result, command traces only in the task's orchestrator.log")
            r.add_argument("--no-color", action="store_true", help="text format without ANSI colours")
            r.add_argument("--verbose", action="store_true", help="text format, but keep command traces on stderr")
        if cmd_name == "chat":
            r.add_argument("--live", action="store_true",
                           help="keep live/ snapshots of the workspace for the wrapper's live sync")
            r.add_argument("--resume", metavar="TASK_ID",
                           help="continue the pi session of a finished chat/run (its options and, "
                                "unless input is staged, its work/ by default)")
    r = sub.add_parser("stage", help="extract a tar into tasks/<id>/input/ for a later run/chat --task-id")
    r.add_argument("--task-id", required=True)
    r.add_argument("--input-tar", required=True, help="a path, or '-' for stdin")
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
    if a.cmd == "stage":  # local only: no gateway needed
        try:
            with _open_input(a.input_tar) as src:
                warnings = stage_input(a.task_id, src)
        except TaskError as exc:
            sys.exit(f"error: {exc}")
        for w in warnings:
            print(f"warning: {w}", file=sys.stderr)
        sys.exit(0)
    quiet = getattr(a, "format", "json") == "text" and not a.verbose
    if quiet:
        set_trace_log(os.devnull)  # until the task (or preflight) dir exists
    style = Style(color=not getattr(a, "no_color", True))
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
    elif a.cmd == "preflight":
        try:
            opts = resolve_options(a.profile, a.policy, a.model, a.thinking, a.provider)
            if not a.prompt.strip():
                raise TaskError("prompt is empty")
            check_utf8(a.prompt, "prompt")  # before the sandbox and the questions
            if not (a.task_id and ID_RE.match(a.task_id)):
                raise TaskError("preflight needs --task-id (12 lowercase hex chars)")
            if not sys.stdin.isatty():
                raise TaskError("preflight needs a terminal (use `docker compose exec`, without -T)")
            preflight(a.task_id, a.prompt, opts)
        except TaskError as exc:
            sys.exit(f"error: {exc}")
        except (PreflightCancelled, KeyboardInterrupt) as exc:
            # Nothing runs: drop the staged workspace and the preflight with it.
            task_dir = DATA_DIR / "tasks" / a.task_id
            if is_staged(task_dir):
                shutil.rmtree(task_dir, ignore_errors=True)
            shutil.rmtree(preflight_dir(a.task_id), ignore_errors=True)
            print(f"\npreflight: {exc or 'cancelled'}; nothing was run", file=sys.stderr)
            sys.exit(130)
        sys.exit(0)
    elif a.cmd in ("run", "chat"):
        resume = getattr(a, "resume", None)
        resume_dir = None
        try:
            given = {k: getattr(a, k) for k in RESUME_OPTIONS}
            if resume:
                resume_dir, prev = resume_source(resume)
                given = inherit_options(given, prev)
            opts = resolve_options(given["profile"], given["policy"], given["model"], given["thinking"],
                                   given["provider"])
            if a.cmd == "run" and not a.prompt.strip():
                raise TaskError("prompt is empty")
            if a.task_id is not None and not ID_RE.match(a.task_id):
                raise TaskError("task id must be 12 lowercase hex chars")
            task_id = a.task_id or uuid.uuid4().hex[:12]
            task_dir = DATA_DIR / "tasks" / task_id
            staged_here = False
            if a.input_tar:  # straight into tasks/<id>/input/, no uploads/ copy
                if a.input_tar == "-" and a.cmd == "chat":
                    raise TaskError("chat needs the terminal on stdin; pass --input-tar <path>")
                with _open_input(a.input_tar) as src:
                    warnings = stage_input(task_id, src)
                staged_here = True
                for w in warnings:
                    print(f"warning: {w}", file=sys.stderr)
            elif resume_dir is not None and not is_staged(task_dir):
                stage_from_dir(task_id, resume_dir / "work")  # continue with the files it ended with
                staged_here = True
            prompt = a.prompt
            confirmed = adopt_preflight(task_id, prompt) if a.cmd == "run" else None
            if confirmed:
                prompt = confirmed[0]
            try:
                new_task(prompt, opts, a.repo, None, mode=a.cmd, task_id=task_id)
            except BaseException:
                if staged_here:
                    shutil.rmtree(task_dir, ignore_errors=True)
                raise
            if resume:
                update_status(task_dir, resumed_from=resume)
            if confirmed:  # kept with the task: questions, answers, original prompt
                confirmed[1].rename(task_dir / "preflight")
                update_status(task_dir, preflight=True)
        except TaskError as exc:
            sys.exit(f"error: {exc}")
        if a.cmd == "chat":
            if resume:
                print(f"resuming chat {resume} as {task_id}", file=sys.stderr)
            try:
                st = chat_task(task_id, opts, a.repo, a.prompt, live=a.live, resume_from=resume_dir)
            except TaskError as exc:
                sys.exit(f"error: {exc}")
            print(f"\nchat {task_id}: {st['status']} - workspace: results/tasks/{task_id}/work/ "
                  f"session: results/tasks/{task_id}/session/", file=sys.stderr)
            sys.exit(0 if st["status"] == "done" else 1)
        if a.format == "text":
            if quiet:
                set_trace_log(task_dir / "orchestrator.log")
            print(render_header(task_id, opts, style), file=sys.stderr)
        else:
            print(f"task {task_id}: profile={opts['profile']} policy={opts['policy']} "
                  f"provider={opts['provider']} model={opts['model']}", file=sys.stderr)
        st = run_task(task_id, prompt, opts, a.repo)
        if a.format == "text":
            set_trace_log(None)
            print(render_result(st, task_dir, style))
        else:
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
