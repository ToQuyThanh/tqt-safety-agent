"""Orchestrator: one task = one ephemeral OpenShell sandbox running pi.

Usage:
  orchestrator.py serve        HTTP API on :3000 (see docs/api.md)
  orchestrator.py setup        register gateway + LLM providers (keys present in env)
  orchestrator.py config       print available profiles / policies / providers / models
  orchestrator.py run "<prompt>" [--profile P] [--policy P] [--provider P] [--model M]
                  [--thinking L] [--repo URL] [--input-tar -|FILE]
  orchestrator.py chat ["<first prompt>"] [same options; --input-tar FILE]
                  interactive pi TUI in a sandbox (needs a TTY)
"""
from __future__ import annotations

import argparse
import json
import os
import hashlib
import re
import shutil
import subprocess
import sys
import tarfile
import threading
import time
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
#   pi        = pi provider id (harness/_shared/models.json)
PROVIDERS = {
    "vertex":   {"profile": "vertex-express",  "openshell": "vertex",
                 "env": "GOOGLE_CLOUD_API_KEY", "pi": "google-vertex"},
    "aistudio": {"profile": "gemini-aistudio", "openshell": "gemini",
                 "env": "GEMINI_API_KEY", "pi": "google"},
}
DEFAULT_PROVIDER = os.environ.get("DEFAULT_PROVIDER", "vertex")
# Vertex express routes project-less calls to the project's default region, where
# Gemini 4 may be missing; with a project set, calls target locations/global
# (same host, so policies need no change).
VERTEX_PROJECT = os.environ.get("GOOGLE_CLOUD_PROJECT", "").strip()
DEFAULT_PROFILE = os.environ.get("DEFAULT_PROFILE", "default")
DEFAULT_MODEL = os.environ.get("DEFAULT_MODEL", "gemini-4-hydrogen")
ALLOWED_MODELS = {"gemini-4-hydrogen", "gemini-4-argon", "gemini-4-carbon"}
THINKING_LEVELS = {"off", "minimal", "low", "medium", "high"}
TIMEOUT = int(os.environ.get("TASK_TIMEOUT_SECONDS", "1800"))
MAX_UPLOAD_BYTES = int(os.environ.get("MAX_UPLOAD_MB", "200")) * 1024 * 1024
CHAT_SYNC_SECONDS = float(os.environ.get("CHAT_SYNC_SECONDS", "5"))  # 0 = only at exit
SLOTS = threading.BoundedSemaphore(int(os.environ.get("MAX_PARALLEL_SANDBOXES", "2")))

SANDBOX_WORK = "/sandbox/work"
SANDBOX_AGENT_DIR = "/sandbox/.pi/agent"
SANDBOX_SESSION_DIR = "/sandbox/.pi/sessions"
NAME_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")  # profile / policy names
ID_RE = re.compile(r"^[a-f0-9]{12}$")                # task / upload ids
# Image ENV is not propagated to `sandbox exec`, so pass pi's settings explicitly.
PI_ENV = [a for kv in (f"PI_CODING_AGENT_DIR={SANDBOX_AGENT_DIR}", "PI_OFFLINE=1", "HOME=/sandbox")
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
        sys.exit("no LLM key set; fill GOOGLE_CLOUD_API_KEY (Vertex) or GEMINI_API_KEY in .env")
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
    model = model or prof.get("model") or DEFAULT_MODEL
    thinking = thinking or prof.get("thinking")
    if policy not in list_policies():
        raise TaskError(f"unknown policy {policy!r}; available: {list_policies()}")
    if provider not in PROVIDERS:
        raise TaskError(f"provider must be one of {sorted(PROVIDERS)}")
    if not os.environ.get(PROVIDERS[provider]["env"]):
        raise TaskError(f"provider {provider!r} has no key ({PROVIDERS[provider]['env']} empty in .env)")
    if model not in ALLOWED_MODELS:
        raise TaskError(f"model must be one of {sorted(ALLOWED_MODELS)}")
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


def safe_extract(stream: IO[bytes], dest: Path) -> int:
    """Extract a (optionally compressed) tar stream; rejects links/absolute/.. paths.
    Returns total bytes written."""
    dest.mkdir(parents=True, exist_ok=True)
    total = 0
    with tarfile.open(fileobj=stream, mode="r|*") as tar:
        for member in tar:
            total += max(member.size, 0)
            if total > MAX_UPLOAD_BYTES:
                raise TaskError(f"upload exceeds {MAX_UPLOAD_BYTES // 2**20} MB")
            tar.extract(member, dest, filter="data")
    return total


def save_upload(stream: IO[bytes], length: int, filename: str | None) -> str:
    """Store an upload: a tar(.gz) archive, or a single file when filename is given."""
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
            safe_extract(stream, dest)
    except (tarfile.TarError, OSError, TaskError) as exc:
        shutil.rmtree(dest, ignore_errors=True)
        raise TaskError(f"bad upload: {exc}") from exc
    return upload_id


def push_dir(name: str, src: Path, dest: str = SANDBOX_WORK, exclude: tuple[str, ...] = ()) -> None:
    """Copy a local dir into the sandbox via a tar stream over `sandbox exec`.
    (`sandbox upload/download` fail against the Docker driver in 0.1.8.)"""
    excl = [f"--exclude=./{e}" for e in exclude]
    tar = subprocess.Popen(["tar", "-C", str(src), *excl, "-cf", "-", "."], stdout=subprocess.PIPE)
    sh("openshell", "sandbox", "exec", "-n", name, "--no-tty", "--",
       "sh", "-c", f'mkdir -p "{dest}" && tar -C "{dest}" -xf -', stdin=tar.stdout)
    tar.wait()


PULL_EXCLUDES = (".venv", "node_modules", "__pycache__", ".pytest_cache")  # bulky, regenerable


def pull_dir(name: str, dest: Path, src: str = SANDBOX_WORK) -> bool:
    """Mirror a sandbox dir (default /sandbox/work) into `dest` via a tar stream.
    Extracts into a temp dir and swaps it in, so `dest` is never half-written and
    files deleted in the sandbox disappear here too. Returns False on failure
    (dest is then left untouched)."""
    tmp = dest.with_name(f".{dest.name}.tmp")
    shutil.rmtree(tmp, ignore_errors=True)
    tmp.mkdir(parents=True)
    excl = [f"--exclude={d}" for d in PULL_EXCLUDES]
    exp = subprocess.Popen(["openshell", "sandbox", "exec", "-n", name, "--no-tty", "--",
                            "tar", "-C", src, *excl, "-cf", "-", "."],
                           stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    untar = subprocess.run(["tar", "-C", str(tmp), "--no-same-owner", "-xf", "-"],
                           stdin=exp.stdout, stderr=subprocess.DEVNULL, check=False)
    exp.wait()
    if exp.returncode != 0 or untar.returncode != 0:
        shutil.rmtree(tmp, ignore_errors=True)
        return False
    old = dest.with_name(f".{dest.name}.old")
    shutil.rmtree(old, ignore_errors=True)
    if dest.exists():
        dest.rename(old)
    tmp.rename(dest)
    shutil.rmtree(old, ignore_errors=True)
    return True


def tree_digest(root: Path) -> dict[str, str]:
    """{relative posix path: sha256} for every regular file under root."""
    out = {}
    if root.is_dir():
        for f in root.rglob("*"):
            if f.is_file() and not f.is_symlink():
                out[f.relative_to(root).as_posix()] = hashlib.sha256(f.read_bytes()).hexdigest()
    return out


def write_changes(task_dir: Path) -> dict:
    """Compare input/ (before) with work/ (after). Writes changes.txt as
    'A|M|D<TAB>path' lines (read by the ./agent sync step) and returns counts."""
    before, after = tree_digest(task_dir / "input"), tree_digest(task_dir / "work")
    rows = [("A", p) for p in sorted(after.keys() - before.keys())]
    rows += [("M", p) for p in sorted(before.keys() & after.keys()) if before[p] != after[p]]
    rows += [("D", p) for p in sorted(before.keys() - after.keys())
             if not any(part in PULL_EXCLUDES for part in p.split("/"))]
    (task_dir / "changes.txt").write_text("".join(f"{op}\t{p}\n" for op, p in rows))
    return {k: sum(1 for op, _ in rows if op == k) for k in ("A", "M", "D")}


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
        shutil.copytree(DATA_DIR / "uploads" / upload_id, staged, dirs_exist_ok=True)
    write_status(task_dir, {"id": task_id, "mode": mode, "status": "queued", "prompt": prompt[:500],
                            "repo": repo, "upload_id": upload_id, **opts, "created": time.time()})
    return task_id


def prepare_sandbox(name: str, task_dir: Path, opts: dict, repo: str | None) -> None:
    """Create the sandbox and push harness + workspace into it."""
    staged = task_dir / "input"
    if repo:  # clone on the orchestrator side so the sandbox needs no GitHub egress
        sh("git", "clone", "--depth", "1", repo, str(staged / "repo"))
    sh("openshell", "sandbox", "create", "--name", name, "--from", SANDBOX_IMAGE,
       "--policy", str(POLICY_DIR / f"{opts['policy']}.yaml"),
       "--provider", PROVIDERS[opts["provider"]]["openshell"], "--detach", "--", "sleep", "infinity")
    # Harness: shared config first, then the profile overlay (same name wins).
    push_dir(name, HARNESS_DIR / "_shared", SANDBOX_AGENT_DIR)
    push_dir(name, HARNESS_DIR / opts["profile"], SANDBOX_AGENT_DIR, exclude=("profile.json",))
    if opts["provider"] == "vertex" and VERTEX_PROJECT:
        push_vertex_models(name, opts["profile"])
    if any(staged.iterdir()):
        push_dir(name, staged)
    shutil.copytree(staged, task_dir / "work", dirs_exist_ok=True)  # work/ starts equal to input/


def push_vertex_models(name: str, profile: str) -> None:
    """pi does not expand $VARS in baseUrl, so write the project-scoped Vertex URL
    into the sandbox's models.json (profile overlay wins over _shared, as in push)."""
    src = HARNESS_DIR / profile / "models.json"
    if not src.exists():
        src = HARNESS_DIR / "_shared" / "models.json"
    if not re.match(r"^[a-z0-9-]{4,40}$", VERTEX_PROJECT):
        raise TaskError("GOOGLE_CLOUD_PROJECT must be a project id or number")
    models = json.loads(src.read_text())
    models["providers"]["google-vertex"]["baseUrl"] = (
        f"https://aiplatform.googleapis.com/v1/projects/{VERTEX_PROJECT}/locations/global")
    sh("openshell", "sandbox", "exec", "-n", name, "--no-tty", "--",
       "sh", "-c", f'cat > "{SANDBOX_AGENT_DIR}/models.json"', input=json.dumps(models, indent=2))


def pi_args(opts: dict) -> list[str]:
    args = ["pi", "--provider", PROVIDERS[opts["provider"]]["pi"], "--model", opts["model"]]
    if opts.get("thinking"):
        args += ["--thinking", opts["thinking"]]
    return args


def run_task(task_id: str, prompt: str, opts: dict, repo: str | None = None) -> dict:
    task_dir = DATA_DIR / "tasks" / task_id
    status = json.loads((task_dir / "status.json").read_text())
    name = f"task-{task_id}"
    with SLOTS:
        status.update(status="running", started=time.time())
        write_status(task_dir, status)
        try:
            prepare_sandbox(name, task_dir, opts, repo)
            pi = pi_args(opts) + ["--mode", "json", "--no-session"]
            with open(task_dir / "events.jsonl", "w") as events, open(task_dir / "stderr.log", "w") as err:
                proc = sh("openshell", "sandbox", "exec", "-n", name, "--workdir", SANDBOX_WORK,
                          "--timeout", str(TIMEOUT), *PI_ENV, "--", *pi, prompt,
                          check=False, stdin=subprocess.DEVNULL,  # else pi waits on piped stdin
                          stdout=events, stderr=err, timeout=TIMEOUT + 60)
            synced = pull_dir(name, task_dir / "work")
            summary, llm_error, usage = parse_events(task_dir / "events.jsonl")
            ok = proc.returncode == 0 and not llm_error and synced
            status.update(status="done" if ok else "failed", exit_code=proc.returncode,
                          summary=summary, error=llm_error or (None if synced else "workspace pull failed"),
                          usage=usage, changes=write_changes(task_dir))
        except Exception as exc:  # noqa: BLE001 - report every failure in status
            status.update(status="error", error=str(exc))
        finally:
            sh("openshell", "sandbox", "delete", name, check=False, capture_output=True)
    status["finished"] = time.time()
    write_status(task_dir, status)
    return status


def chat_task(task_id: str, opts: dict, repo: str | None = None, prompt: str = "") -> dict:
    """Interactive pi TUI inside the sandbox, attached to this process's terminal.
    results/tasks/<id>/work mirrors /sandbox/work every CHAT_SYNC_SECONDS and at exit;
    the session JSONL is pulled when pi exits."""
    if not sys.stdin.isatty():
        raise TaskError("chat needs a terminal (use `docker compose exec`, without -T)")
    task_dir = DATA_DIR / "tasks" / task_id
    status = json.loads((task_dir / "status.json").read_text())
    name = f"chat-{task_id}"
    status.update(status="running", started=time.time())
    write_status(task_dir, status)
    try:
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
            while not stop.wait(CHAT_SYNC_SECONDS):
                pull_dir(name, task_dir / "work")

        syncer = threading.Thread(target=mirror, daemon=True)
        if CHAT_SYNC_SECONDS > 0:
            syncer.start()
        # No stdout redirect: pi draws its TUI straight onto the user's terminal.
        proc = subprocess.run(["openshell", "sandbox", "exec", "-n", name, "--tty",
                               "--workdir", SANDBOX_WORK, *PI_ENV, *term, "--", *pi])
        stop.set()
        if syncer.is_alive():
            syncer.join()
        print("\nSaving workspace and session...", file=sys.stderr)
        synced = pull_dir(name, task_dir / "work")
        pull_dir(name, task_dir / "session", SANDBOX_SESSION_DIR)
        status.update(status="done" if proc.returncode == 0 and synced else "failed",
                      exit_code=proc.returncode, changes=write_changes(task_dir),
                      error=None if synced else "workspace pull failed")
    except Exception as exc:  # noqa: BLE001 - report every failure in status
        status.update(status="error", error=str(exc))
    finally:
        sh("openshell", "sandbox", "delete", name, check=False, capture_output=True)
    status["finished"] = time.time()
    write_status(task_dir, status)
    return status


def parse_events(events_file: Path) -> tuple[str, str | None, dict]:
    """(last assistant text, last LLM error, summed token usage) from pi JSON events."""
    text, error, usage = "", None, {"input": 0, "output": 0, "cost": 0.0}
    for line in events_file.read_text(errors="replace").splitlines():
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            continue
        if ev.get("type") != "message_end":
            continue
        msg = ev.get("message") or {}
        if msg.get("role") != "assistant":
            continue
        u = msg.get("usage") or {}
        usage["input"] += u.get("input", 0)
        usage["output"] += u.get("output", 0)
        usage["cost"] += (u.get("cost") or {}).get("total", 0.0)
        if msg.get("stopReason") == "error":
            error = (msg.get("errorMessage") or "LLM error")[:2000]
        parts = [c.get("text", "") for c in msg.get("content", []) if c.get("type") == "text"]
        text = "".join(parts) or text
    return text, error, usage


def write_status(task_dir: Path, status: dict) -> None:
    tmp = task_dir / "status.json.tmp"
    tmp.write_text(json.dumps(status, indent=2, ensure_ascii=False))
    tmp.replace(task_dir / "status.json")


def config() -> dict:
    return {"profiles": list_profiles(), "policies": list_policies(),
            "providers": {n: {"configured": bool(os.environ.get(p["env"]))} for n, p in PROVIDERS.items()},
            "default_provider": DEFAULT_PROVIDER,
            "models": sorted(ALLOWED_MODELS), "default_model": DEFAULT_MODEL,
            "default_profile": DEFAULT_PROFILE,
            "max_upload_mb": MAX_UPLOAD_BYTES // 2**20}


# --------------------------------------------------------------------------- HTTP

class Handler(BaseHTTPRequestHandler):
    def _json(self, code: int, body: dict | list) -> None:
        data = json.dumps(body, ensure_ascii=False).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self) -> None:
        url = urlparse(self.path)
        length = int(self.headers.get("Content-Length", 0))
        try:
            if url.path == "/uploads":
                # Body: tar / tar.gz archive, or raw file bytes with ?filename=name
                filename = parse_qs(url.query).get("filename", [None])[0]
                upload_id = save_upload(LimitedReader(self.rfile, length), length, filename)
                return self._json(201, {"upload_id": upload_id})
            if url.path == "/tasks":
                body = json.loads(self.rfile.read(length) or b"{}")
                opts = resolve_options(body.get("profile"), body.get("policy"),
                                       body.get("model"), body.get("thinking"),
                                       body.get("provider"))
                task_id = new_task(body.get("prompt", ""), opts, body.get("repo"), body.get("upload_id"))
                threading.Thread(target=run_task, args=(task_id, body["prompt"], opts, body.get("repo")),
                                 daemon=True).start()
                return self._json(202, {"id": task_id, **opts})
        except (TaskError, json.JSONDecodeError) as exc:
            return self._json(400, {"error": str(exc)})
        self._json(404, {"error": "not found"})

    def do_GET(self) -> None:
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
    a = p.parse_args()
    ensure_gateway()  # CLI registration is cheap and idempotent; not persisted

    if a.cmd == "setup":
        setup()
    elif a.cmd == "config":
        print(json.dumps(config(), indent=2, ensure_ascii=False))
    elif a.cmd in ("run", "chat"):
        try:
            opts = resolve_options(a.profile, a.policy, a.model, a.thinking, a.provider)
            upload_id = None
            if a.input_tar:
                if a.input_tar == "-" and a.cmd == "chat":
                    raise TaskError("chat needs the terminal on stdin; pass --input-tar <path>")
                src = sys.stdin.buffer if a.input_tar == "-" else open(a.input_tar, "rb")
                with src:
                    upload_id = save_upload(src, 0, None)
            task_id = new_task(a.prompt, opts, a.repo, upload_id, mode=a.cmd, task_id=a.task_id)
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
        print("orchestrator listening on :3000", file=sys.stderr)
        ThreadingHTTPServer(("0.0.0.0", 3000), Handler).serve_forever()


if __name__ == "__main__":
    main()
