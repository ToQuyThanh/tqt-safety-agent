# tqt-safety-agent

**Run autonomous AI coding agents on your real codebase, inside a sandbox they cannot leak secrets from or use to reach the internet.**

You give it a prompt and a project folder. It clarifies the task with you, runs the agent unattended in a disposable, policy-locked sandbox, has the result independently reviewed, and merges the changes back without overwriting your own edits. The whole stack is one `docker compose`, driven by a single cross-platform CLI.

![Architecture](docs/architecture.svg)

1. The CLI packs your project and starts a task on the orchestrator.
2. The orchestrator asks the OpenShell gateway for a fresh sandbox with the task's policy.
3. The agent harness and the workspace are pushed in; the pi agent runs and can delegate to subagents.
4. All sandbox traffic leaves through the gateway's egress proxy. The sandbox holds only a placeholder key.
5. The gateway injects the real API key for Gemini or DeepSeek.
6. Package registries are reachable only when the task's policy allows them; everything else is blocked.
7. Changed files are mirrored to `results/` (diff, logs, review verdict), then the sandbox is deleted.
8. The CLI 3-way merges the changes into your project; your own concurrent edits always win.

## Highlights

- **Zero secrets in the sandbox:** real API keys stay in the gateway. The agent sees a placeholder, and the egress proxy injects the key on the way out.
- **Deny-all network:** per-task YAML policies with host, binary and HTTP-method (L7) rules. Only the agent harness may reach the LLM APIs.
- **One task = one throwaway sandbox:** Landlock, seccomp and a network namespace; non-root; writes only to `/sandbox` and `/tmp`.
- **Safe 3-way merge back:** your concurrent edits always win, and the agent's version is kept as `file.agent-<id>`. Agent output is treated as untrusted: path traversal, symlink tricks and forged change lists are rejected.
- **Live two-way sync** in interactive chat mode.
- **Clarify first, then run unattended:** a preflight pass proposes scope, done criteria and up to 3 questions before the run.
- **Multi-agent:** parallel long-context `scout`s (DeepSeek) plus a planner, worker, reviewer and verifier. `review <id>` re-checks a task in a fresh sandbox and returns a `PASS / PARTIAL / FAIL` verdict.
- **Production-minded:** 429 backoff, a concurrency limit, live progress (tokens, cost), orphan cleanup after restarts, and a lease that stops the task when the CLI dies.
- **Tested offline:** `go test -race` with goleak, plus shell and Node suites against a fake `openshell` and a fake LLM. No Docker or API keys needed.

## Tech stack

**Go 1.27** (orchestrator + CLI for Linux, macOS and Windows) · **[NVIDIA OpenShell](https://github.com/NVIDIA/OpenShell)** (sandbox, policy, egress proxy) · **[pi](https://github.com/badlogic/pi-mono)** agent harness with custom TypeScript extensions · **Gemini 4** on Vertex AI / AI Studio · **DeepSeek** · Docker Compose · bash and PowerShell bootstrap

## Quick start

Requires Docker Engine >= 28 (Linux) or Docker Desktop (macOS / Windows).

```bash
git clone https://github.com/ToQuyThanh/tqt-safety-agent.git && cd tqt-safety-agent
cp .env.example .env     # set GOOGLE_CLOUD_API_KEY (Vertex) and/or GEMINI_API_KEY
./bootstrap.sh           # Windows: bootstrap.bat. Builds, starts, verifies models, installs `tqt-agent`

cd ~/code/myapp
tqt-agent run "Run the tests and fix the failures" --workspace . --policy python
tqt-agent chat --workspace .          # interactive agent TUI with live sync
tqt-agent review <task-id>            # independent re-check: PASS / PARTIAL / FAIL
```

## Documentation

| Guide | Contents |
|---|---|
| [docs/guide.md](docs/guide.md) | Installation, models and providers, CLI usage, HTTP API, security model |
| [docs/files.md](docs/files.md) | Getting files in and out, 3-way sync, live sync, exit codes |
| [docs/policies.md](docs/policies.md) | Network/filesystem policy templates and writing your own |
| [docs/harness.md](docs/harness.md) | Agent context, skills, extensions, profiles, preflight |
| [docs/subagents.md](docs/subagents.md) | Subagents, DeepSeek, task review |

## Author

Designed and built by [To Quy Thanh](https://github.com/ToQuyThanh).
