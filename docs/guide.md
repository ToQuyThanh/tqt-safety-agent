# User guide

Everything you need to install, run and operate `tqt-safety-agent`. For the overview, see the [README](../README.md).

## Architecture

![Architecture](architecture.svg)

Component view:

```
docker compose (Linux host with Docker Engine >= 28)
├── gateway-init / gateway-pki   one-shot: volume permissions + JWT signing key for sandboxes
├── gateway        OpenShell 0.1.8, Docker driver (uses /var/run/docker.sock)
│                  - provider "vertex": holds the real GOOGLE_CLOUD_API_KEY (default)
│                  - provider "gemini": holds the real GEMINI_API_KEY (AI Studio, optional)
│                  - creates sandboxes, enforces policy, proxies egress
├── orchestrator   Go binary: HTTP API :3000 + CLI, drives the openshell CLI
└── ./results      per-task results (bind mount, owned by your user)
       │
       └── sandbox (created on demand by the gateway through Docker; 1 task = 1 sandbox, deleted afterwards)
            ├── pi --mode json (uid 1500, can write only /sandbox and /tmp)
            ├── the key inside the sandbox is only a placeholder "openshell:..."
            │   the proxy replaces it with the real key in the x-goog-api-key header on the way out
            └── all other egress is blocked (only aiplatform / generativelanguage.googleapis.com and api.deepseek.com, from node)
```

### Lifecycle of a task

1. Resolve `profile` (harness), `policy`, `provider` and `model`. Precedence: request parameters, then `profile.json`, then `.env`.
2. Stage the input into `results/tasks/<id>/input/`, the pristine copy used as the comparison base. The input can be an uploaded file, `--workspace`, `--input`, or `--repo` (cloned by the orchestrator). The CLI streams a tar straight into `input/` (`orchestrator stage`), with no intermediate `results/.incoming/<id>.tar` or `uploads/` step.
3. `openshell sandbox create --from tqt-sandbox:0.2.0 --policy policies/<policy>.yaml --provider <task provider> [--provider <other provider with a key>] --detach`. The extra providers serve subagents, for example a scout running on DeepSeek.
4. Push the merged harness (`_shared` + `<profile>`) to `/sandbox/.pi/agent` and the workspace to `/sandbox/work`. Both travel as tar.gz in 3 MiB chunks over `sandbox exec`, so the 4 MiB stdin limit does not apply. If the workspace has no `.git`, the orchestrator creates a git repo in the sandbox with an initial commit "workspace snapshot (before task)" so the agent can use `git status` and `git diff`. This `.git` is never pulled back.
5. `pi --mode json --session-dir … --model <model> "<prompt>"`. Events are saved to `events.jsonl`. The agent can delegate work to subagents (see [subagents.md](subagents.md)).
6. Mirror `/sandbox/work` to `work/` incrementally: only changed files are pulled, and unchanged files share a hard link with `input/`. Then mirror `/sandbox/artifacts` to `artifacts/` and the session to `session/`, write `changes.txt` and `changes.patch`, and delete the sandbox. The CLI syncs the changes back into `--workspace` with a 3-way merge. `./agent review <id>` re-checks the result in a new sandbox.

## Models

| Model | Role | Notes |
|---|---|---|
| `gemini-4-hydrogen` | **Default for every profile and task** | Has a free tier; cheap and fast |
| `gemini-4-argon` | Only when you pass `--model gemini-4-argon` | Stronger, more expensive |
| `gemini-4-carbon` | Only on request, for hard tasks or when Hydrogen keeps failing | Paid tier only; uses many thinking tokens |

Model precedence: the request's `--model`, then `model` in `harness/<profile>/profile.json` (no profile sets one today), then `DEFAULT_MODEL` in `.env` (Hydrogen).
Upgrade the model only on evidence: a failed task or red checks.

### Providers (LLM backend)

| `--provider` | Key in `.env` | Endpoint | Notes |
|---|---|---|---|
| `vertex` | `GOOGLE_CLOUD_API_KEY` | `aiplatform.googleapis.com` | **Default** (`DEFAULT_PROVIDER=vertex`). Vertex AI API key (express mode), no project or ADC needed |
| `aistudio` | `GEMINI_API_KEY` | `generativelanguage.googleapis.com` | Google AI Studio |
| `deepseek` | `DEEPSEEK_API_KEY` | `api.deepseek.com` | Optional. The `scout` subagent (file scanning) uses `deepseek/deepseek-flash` by default. Use it as the main model with `--provider deepseek` (`deepseek-flash` / `deepseek-v4-pro`) |

Set at least one key. `./bootstrap.sh` registers every provider that has a key and checks the 3 model IDs on each.
For Vertex, also set `GOOGLE_CLOUD_PROJECT` (the project ID or project number of the key). With it, requests go to
`projects/<project>/locations/global`, where Gemini 4 is available. Without it, Vertex picks the project's default region
(for example `asia-southeast1`), where `gemini-4-hydrogen` and `gemini-4-carbon` return 404. The host is still `aiplatform.googleapis.com`, so the policies stay the same.
Provider precedence: the request's `--provider`, then `provider` in `profile.json` (no profile sets one today), then `DEFAULT_PROVIDER`.
If the selected provider has no key, the task is rejected immediately with a clear error.

```bash
./agent run "Create hello.py printing hi, run it"                      # Vertex (default)
./agent run "Create hello.py printing hi, run it" --provider aistudio  # AI Studio
```

## Repository layout

```
tqt-safety-agent/
├── docker-compose.yml
├── .env.example                 # GOOGLE_CLOUD_API_KEY / GEMINI_API_KEY, default provider + model, ports
├── bootstrap.sh / bootstrap.bat # one-time setup (idempotent): build images + CLI, register providers
├── agent / agent.bat            # in-repo launchers for the Go CLI bin/tqt-agent (bin\tqt-agent.exe)
├── go.mod, go.sum               # Go module (go 1.27.4), pinned dependencies
├── cmd/orchestrator, cmd/agent  # main.go of the two binaries
├── internal/                    # Go code: config, task, workspace, openshell, status, progress,
│                                #   preflight, server (HTTP API), orchcli, client (agent CLI)
├── scripts/build-agent.sh       # builds bin/tqt-agent (local Go, or the pinned golang image)
├── gateway/gateway.toml.tmpl    # gateway config (rendered to gateway.toml)
├── orchestrator/Dockerfile      # orchestrator image: build Go, run on debian slim
├── sandbox-image/               # node 22 + pi + git/python3/pip/ripgrep/jq/make
├── policies/                    # 6 templates: offline, node, python, git-readonly, full-dev, web-research
├── harness/                     # pi config: _shared/ (+ subagent, agents/) + profiles (default, security-review, review)
├── providers/                   # vertex-express.yaml (default), gemini-aistudio.yaml, deepseek.yaml
├── docs/                        # files.md, policies.md, harness.md, subagents.md
└── results/                     # uploads + task output (gitignored)
```

## Installation

Requirements: **Docker Engine >= 28** on Linux (your user in the `docker` group), or **Docker Desktop** (macOS, Windows, Linux) with engine >= 28. The engine's kernel must be >= 5.13 (bootstrap prints it so you can check).

```bash
git clone https://github.com/ToQuyThanh/tqt-safety-agent.git && cd tqt-safety-agent
cp .env.example .env        # set GOOGLE_CLOUD_API_KEY (Vertex) and/or GEMINI_API_KEY
./bootstrap.sh              # build images, start the stack, register keys, verify the 3 models
```

If port 8080 or 3000 is taken, change `GATEWAY_PORT` / `API_PORT` in `.env` and run `./bootstrap.sh` again.
To change a key, edit `.env` and run `./bootstrap.sh` again (the providers are updated).
Bootstrap also installs the **`tqt-agent`** command on your `PATH`. It has its own name so it never clashes with other `agent` CLIs, such as Cursor's. You can call it from any project folder without opening this repo. `tqt-agent` has exactly the same commands and flags as `./agent`, and relative paths resolve from the current directory:
```bash
cd ~/code/myapp
tqt-agent run "Run the tests and fix the failures" --workspace .
tqt-agent chat --workspace . --policy python
```
- **Linux/macOS:** creates a symlink `~/.local/bin/tqt-agent` pointing to `./agent`, so it still rebuilds itself after `git pull`. A `~/.local/bin/agent` link created by an older bootstrap is removed. Change the directory with `AGENT_INSTALL_DIR=<dir>`, or skip this step with `AGENT_INSTALL=0`. If a different `tqt-agent` file already exists there, bootstrap leaves it alone and reports it; `AGENT_INSTALL_FORCE=1` replaces an old symlink. If `~/.local/bin` is not on your `PATH`, bootstrap prints an `export PATH=...` line for your `~/.bashrc` / `~/.zshrc`.
- **Windows:** adds `<repo>\bin` to the user `PATH` (no admin rights needed). Open a new terminal and type `tqt-agent ...` as above. The old `bin\agent.exe` is deleted so the two don't clash.
- **Without bootstrap:** `ln -s <repo>/agent ~/.local/bin/tqt-agent`, or set `AGENT_ROOT=<repo>` for a copy of the binary.

After `git pull`, run bootstrap again to rebuild the orchestrator image (or just `docker compose up -d --build orchestrator`). `./agent` and `tqt-agent` rebuild `bin/tqt-agent` on their own when the source is newer. `agent.bat` prints a warning instead, and you need to run `bootstrap.bat` again.
You don't need Go installed: the CLI and the orchestrator are built in the `golang:1.27.4-bookworm` image. If Go is installed locally, `scripts/build-agent.sh` uses it.

### Docker Desktop

- **macOS:** run `./bootstrap.sh` and `./agent` directly in Terminal. The scripts work with bash 3.2 and the BSD tools that ship with macOS.
- **Windows (PowerShell / cmd):** run `bootstrap.bat`, either by double-clicking it or with `.\bootstrap.bat` in the repo folder. The `.bat` file calls `bootstrap.ps1` with `-ExecutionPolicy Bypass`, so you don't need to change the execution policy. Docker Desktop must be running in *Linux containers* mode.
  ```powershell
  git clone https://github.com/ToQuyThanh/tqt-safety-agent.git; cd tqt-safety-agent
  .\bootstrap.bat          # the first run creates .env and stops
  notepad .env             # set GOOGLE_CLOUD_API_KEY (Vertex) and/or GEMINI_API_KEY
  .\bootstrap.bat
  .\agent.bat run "Create hello.py printing hi, run it"
  .\agent.bat run "Run the tests and fix the failures" --workspace C:\code\myapp --policy python
  .\agent.bat run "Summarize" --input .\report.pdf --input .\data.csv
  .\agent.bat config; .\agent.bat status <task-id>
  ```
  `agent.bat` calls `bin\tqt-agent.exe`, the same Go CLI as `./agent` built for Windows (bootstrap builds it). Both have the same commands, flags and behavior: one codebase for every platform, with no separate PowerShell port. The CLI packs input files itself (no `tar.exe` needed) and switches the console to UTF-8, so non-ASCII text and preflight answers come through intact (see #21). It enables ANSI colors when the console supports them and runs the live sync of `chat --workspace` in-process (log: `results\tasks\<id>\live-sync.log`).
  Bootstrap normalizes `.env` (strips the BOM, converts CRLF to LF) in case you edited it with Notepad. `.gitattributes` keeps the right line endings when the repo is cloned on Windows.
- **Windows (WSL2):** you can also run `./bootstrap.sh` and `./agent` in a WSL2 shell. Enable *Settings → Resources → WSL integration* for your distro and clone the repo into your WSL `~/`.
- Bootstrap **detects** `DOCKER_GID` and `GATEWAY_UID` itself. It reads the permissions of `docker.sock` from inside a container, because on Docker Desktop the socket lives in the VM, not on the host. If the socket is not group-writable, the gateway runs as root inside its container.
- File sharing must be enabled for the repo folder (*Settings → Resources → File sharing*; `/Users` is shared by default), because `./results` is a bind mount.
- The sandbox supervisor calls back to the gateway through `127.0.0.1:${GATEWAY_PORT}` in the VM's network namespace. If a sandbox is stuck in `Provisioning` or reports a gateway connection error, check `docker compose logs gateway` and report it so `grpc_endpoint` in `gateway/gateway.toml.tmpl` can be adjusted.

## Usage

```bash
./agent config                                   # available profiles / policies / models
./agent run "Write a fibonacci function + tests, run the tests"
./agent run "Run the tests and fix the failures" --workspace ~/code/myapp --policy python
./agent run "Summarize" --input ./report.pdf --input ./data.csv
./agent run "Security review" --workspace ./myapp --profile security-review
./agent chat --workspace ~/code/myapp --policy python   # pi's TUI inside a sandbox
./agent chat --resume <task-id>                         # continue an earlier chat (same workspace + session)
./agent status <task-id>     # or: ./agent logs <task-id>
./agent status <task-id> --follow  # live progress: current step, tool, turn, tokens, retries (429)
./agent sync <task-id> <dir> # re-apply a task's changes to a folder
```

In a terminal, `./agent run` asks you first: the agent rewrites the prompt for clarity and proposes the scope, done criteria,
limits and up to 3 questions (Enter = default answer). Once you confirm, the task runs to completion with no further questions.
Skip this with `--yes` or `AGENT_PREFLIGHT=0` (scripts and pipes skip it automatically). See [harness.md](harness.md#ask-before-the-run-not-during-it-preflight).

In a terminal, the final result is printed in a readable form: status, duration, tokens, the agent's report and the list of
files that actually changed. Command logs (`+ openshell ...`) go to `results/tasks/<id>/orchestrator.log` instead of cluttering the
screen (`AGENT_VERBOSE=1` shows them again, `NO_COLOR=1` disables colors). When output is piped or redirected, or with `--json`, `run`
still prints the status JSON so scripts can use it.

While it runs, `./agent run` prints progress to stderr (`[00:09] running  turn 1: running bash | ...`, and `retrying` when pi retries a 429 on its own). The `state` / `progress` fields of `status.json` are described in [files.md](files.md#progress-tracking).

With `--workspace`, the agent's changes are **written back into your folder** when the task ends. Files you edited in the meantime are not overwritten; see [files.md](files.md#sync-back-to---workspace). Use `--no-sync` if you only want to inspect the result in `results/`.

`chat` opens pi's full TUI (with commands such as `/model`, `/skill:...`, `/fix-tests`) inside a sandbox, with the same policy, harness and keys as `run`. Exit with Ctrl+D. The session is saved in `results/tasks/<id>/session/` and updated continuously during the chat.

With `chat --workspace DIR`, the agent's changes are **synced into DIR during the chat** (every few seconds), not only on exit. Snapshots live in `results/tasks/<id>/live/` and the log in `results/tasks/<id>/live-sync.log` (not printed to the terminal, so the TUI stays intact). Conflicts are handled as in a normal sync-back: your file is kept and the agent's version is saved as `<file>.agent-<id>`. Details: [files.md](files.md#live-sync-during-chat).

`./agent chat --resume <task-id>` continues an earlier chat. It reuses the recorded workspace path (`workspace.path`, unless you pass `--workspace`) or the old task's `work/`, pushes `session/` back into the sandbox and runs pi with `--continue`. Profile, policy, provider, model and thinking are inherited from the old task unless you override them with flags.

### HTTP API

The API listens on `127.0.0.1:3000`. From another machine, use `ssh -L 3000:127.0.0.1:3000 user@server` or Tailscale.

| Method | Path | Description |
|---|---|---|
| `GET` | `/config` | List profiles, policies, models |
| `POST` | `/uploads` | Body is a tar/tar.gz, or a raw file with `?filename=`. Returns `upload_id` |
| `POST` | `/tasks` | `{"prompt", "profile"?, "policy"?, "provider"?, "model"?, "thinking"?, "upload_id"?, "repo"?}` |
| `GET` | `/tasks/<id>` | `status.json` (including `state` and `progress` while running) |
| `GET` | `/tasks/<id>/events` | pi's JSONL events |
| `GET` | `/tasks/<id>/output.tar.gz` | The workspace after the task finished (`work/`) |
| `GET` | `/tasks/<id>/changes` | List of A/M/D changes |

## Security model

- One task = one sandbox, destroyed when the task ends; never shared between tasks or users.
- Network policy is **deny-all** by default and opened per task (host + binary + L7 rules where needed).
- `aiplatform.googleapis.com` / `generativelanguage.googleapis.com` are open to no binary other than `node`; the real keys live only in the gateway.
- The gateway and orchestrator bind only to `127.0.0.1`; access them through an SSH tunnel or Tailscale.
- The gateway container is `privileged`, so treat the VPS as a machine dedicated to this system.
- The pi extensions (which block dangerous commands) are only an extra layer; the real boundary is OpenShell.

## Technical notes (OpenShell 0.1.8)

- The gateway requires an authentication config. This setup uses `allow_unauthenticated_users = true` because it binds only to 127.0.0.1.
- The Docker driver requires a JWT signing bundle, generated by the `gateway-pki` service in the `openshell-state` volume.
- `grpc_endpoint` must point to the gateway's host port. Otherwise the supervisor may call a different OpenShell gateway on the same machine.
- `sandbox upload/download` fail with the Docker driver, so files are streamed as `tar` over `sandbox exec`.
- The image's ENV is not passed to `sandbox exec`, so the orchestrator passes `--env` to pi.
- pi runs with `stdin=/dev/null`. Otherwise pi waits on stdin and the task hangs.
- To open more network access for a kind of task, see [policies.md](policies.md).
