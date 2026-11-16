"""Minimal orchestrator: one task = one ephemeral OpenShell sandbox running pi.

Usage:
  orchestrator.py serve                         HTTP API on :3000
  orchestrator.py setup                         register gateway + provider profile
  orchestrator.py run "<prompt>" [--repo URL] [--model ID]
"""
from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

GATEWAY_URL = os.environ.get("OPENSHELL_GATEWAY_URL", "http://gateway:8080")
SANDBOX_IMAGE = os.environ.get("SANDBOX_IMAGE", "tqt-sandbox:0.1.0")
DATA_DIR = Path(os.environ.get("DATA_DIR", "/data"))
POLICY = os.environ.get("SANDBOX_POLICY", "/app/policies/coding.yaml")
PROFILE = os.environ.get("PROVIDER_PROFILE", "/app/providers/gemini-aistudio.yaml")
PROVIDER_NAME = "gemini"
DEFAULT_MODEL = os.environ.get("DEFAULT_MODEL", "gemini-4-hydrogen")
ALLOWED_MODELS = {"gemini-4-hydrogen", "gemini-4-argon", "gemini-4-carbon"}
TIMEOUT = int(os.environ.get("TASK_TIMEOUT_SECONDS", "1800"))
SLOTS = threading.BoundedSemaphore(int(os.environ.get("MAX_PARALLEL_SANDBOXES", "2")))


def sh(*args: str, check: bool = True, **kw) -> subprocess.CompletedProcess:
    print("+", " ".join(args), file=sys.stderr)
    if "stdout" not in kw and not kw.get("capture_output"):
        kw["stdout"] = sys.stderr  # keep our own stdout clean (JSON result)
    return subprocess.run(args, check=check, text=True, **kw)


def ensure_gateway() -> None:
    sh("openshell", "gateway", "add", GATEWAY_URL, "--local", "--name", "compose",
       check=False, capture_output=True)
    sh("openshell", "gateway", "select", "compose", check=False, capture_output=True)


def setup() -> None:
    ensure_gateway()
    sh("openshell", "status")
    sh("openshell", "provider", "profile", "lint", "-f", PROFILE)
    sh("openshell", "provider", "profile", "import", "-f", PROFILE, "--global", check=False)
    if not os.environ.get("GEMINI_API_KEY"):
        sys.exit("GEMINI_API_KEY is empty; set it in .env")
    # Reads $GEMINI_API_KEY from this process env; value never leaves the gateway.
    existing = sh("openshell", "provider", "get", PROVIDER_NAME, check=False, capture_output=True)
    if existing.returncode != 0:
        sh("openshell", "provider", "create", "--name", PROVIDER_NAME,
           "--type", "gemini-aistudio", "--credential", "GEMINI_API_KEY")
    else:  # keep the gateway in sync when the key in .env changes
        sh("openshell", "provider", "update", PROVIDER_NAME, "--credential", "GEMINI_API_KEY")


def run_task(task_id: str, prompt: str, model: str = DEFAULT_MODEL, repo: str | None = None) -> dict:
    if model not in ALLOWED_MODELS:
        raise ValueError(f"model must be one of {sorted(ALLOWED_MODELS)}")
    task_dir = DATA_DIR / "tasks" / task_id
    work = task_dir / "work"
    work.mkdir(parents=True, exist_ok=True)
    status = {"id": task_id, "model": model, "status": "running", "started": time.time()}
    write_status(task_dir, status)

    if repo:  # clone on the orchestrator side so the sandbox needs no GitHub egress
        sh("git", "clone", "--depth", "1", repo, str(work / "repo"))

    name = f"task-{task_id}"
    with SLOTS:
        try:
            sh("openshell", "sandbox", "create", "--name", name, "--from", SANDBOX_IMAGE,
               "--policy", POLICY, "--provider", PROVIDER_NAME, "--detach",
               "--", "sleep", "infinity")
            if any(work.iterdir()):
                push_dir(name, work)
            with open(task_dir / "events.jsonl", "w") as events, open(task_dir / "stderr.log", "w") as err:
                proc = sh("openshell", "sandbox", "exec", "-n", name, "--workdir", "/sandbox/work",
                          "--timeout", str(TIMEOUT), *PI_ENV, "--",
                          "pi", "--mode", "json", "--no-session",
                          "--provider", "google", "--model", model, prompt,
                          check=False, stdin=subprocess.DEVNULL,  # else pi waits on piped stdin
                          stdout=events, stderr=err, timeout=TIMEOUT + 60)
            out = task_dir / "output"
            pull_dir(name, out)
            summary, llm_error = final_text(task_dir / "events.jsonl")
            ok = proc.returncode == 0 and not llm_error
            status.update(status="done" if ok else "failed", exit_code=proc.returncode,
                          summary=summary, error=llm_error)
        except Exception as exc:  # noqa: BLE001 - report every failure in status
            status.update(status="error", error=str(exc))
        finally:
            sh("openshell", "sandbox", "delete", name, check=False)
    status["finished"] = time.time()
    write_status(task_dir, status)
    return status


# Image ENV is not propagated to `sandbox exec`, so pass pi's settings explicitly.
PI_ENV = [a for kv in ("PI_CODING_AGENT_DIR=/sandbox/.pi/agent", "PI_OFFLINE=1", "HOME=/sandbox")
          for a in ("--env", kv)]


def push_dir(name: str, src: Path) -> None:
    """Copy a local dir into /sandbox/work via a tar stream over `sandbox exec`.
    (`sandbox upload/download` failed against the Docker driver in 0.1.8.)"""
    tar = subprocess.Popen(["tar", "-C", str(src), "-cf", "-", "."], stdout=subprocess.PIPE)
    sh("openshell", "sandbox", "exec", "-n", name, "--no-tty", "--",
       "tar", "-C", "/sandbox/work", "-xf", "-", stdin=tar.stdout)
    tar.wait()


def pull_dir(name: str, dest: Path) -> None:
    """Copy /sandbox/work back out via a tar stream."""
    dest.mkdir(parents=True, exist_ok=True)
    exp = subprocess.Popen(["openshell", "sandbox", "exec", "-n", name, "--no-tty", "--",
                            "tar", "-C", "/sandbox/work", "-cf", "-", "."], stdout=subprocess.PIPE)
    subprocess.run(["tar", "-C", str(dest), "-xf", "-"], stdin=exp.stdout, check=False)
    exp.wait()


def final_text(events_file: Path) -> tuple[str, str | None]:
    """(last assistant text, last LLM error) from pi JSON events."""
    text, error = "", None
    for line in events_file.read_text(errors="replace").splitlines():
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            continue
        if ev.get("type") == "message_end":
            msg = ev.get("message") or {}
            if msg.get("role") == "assistant":
                if msg.get("stopReason") == "error":
                    error = (msg.get("errorMessage") or "LLM error")[:2000]
                parts = [c.get("text", "") for c in msg.get("content", []) if c.get("type") == "text"]
                text = "".join(parts) or text
    return text, error


def write_status(task_dir: Path, status: dict) -> None:
    (task_dir / "status.json").write_text(json.dumps(status, indent=2))


class Handler(BaseHTTPRequestHandler):
    def _json(self, code: int, body: dict) -> None:
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self) -> None:  # POST /tasks {"prompt": ..., "model"?: ..., "repo"?: ...}
        if self.path != "/tasks":
            return self._json(404, {"error": "not found"})
        try:
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
            prompt = body["prompt"]
            model = body.get("model", DEFAULT_MODEL)
            if model not in ALLOWED_MODELS:
                raise ValueError(f"model must be one of {sorted(ALLOWED_MODELS)}")
        except (KeyError, ValueError, json.JSONDecodeError) as exc:
            return self._json(400, {"error": str(exc)})
        task_id = uuid.uuid4().hex[:12]
        threading.Thread(target=run_task, args=(task_id, prompt, model, body.get("repo")), daemon=True).start()
        self._json(202, {"id": task_id})

    def do_GET(self) -> None:  # GET /tasks/<id>, GET /health
        if self.path == "/health":
            return self._json(200, {"ok": True})
        parts = self.path.strip("/").split("/")
        if len(parts) == 2 and parts[0] == "tasks" and parts[1].isalnum():
            f = DATA_DIR / "tasks" / parts[1] / "status.json"
            if f.exists():
                return self._json(200, json.loads(f.read_text()))
        self._json(404, {"error": "not found"})


def main() -> None:
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("serve")
    sub.add_parser("setup")
    r = sub.add_parser("run")
    r.add_argument("prompt")
    r.add_argument("--model", default=DEFAULT_MODEL)
    r.add_argument("--repo")
    a = p.parse_args()
    ensure_gateway()  # CLI registration is cheap and idempotent; not persisted

    if a.cmd == "setup":
        setup()
    elif a.cmd == "run":
        st = run_task(uuid.uuid4().hex[:12], a.prompt, a.model, a.repo)
        print(json.dumps(st, indent=2))
        sys.exit(0 if st["status"] == "done" else 1)
    else:
        print("orchestrator listening on :3000", file=sys.stderr)
        ThreadingHTTPServer(("0.0.0.0", 3000), Handler).serve_forever()


if __name__ == "__main__":
    main()
