# Getting files in and results out

Each task has its own workspace, `/sandbox/work` inside the sandbox. Everything you send in ends up there. `results/tasks/<id>/work/` is always kept **identical** to `/sandbox/work`: for `run` at the moment the task ends, for `chat` continuously every few seconds. When the task finishes, the changes are synced back into your `--workspace` folder and the sandbox is deleted.

```
--workspace DIR ──(tar stream)──► results/tasks/<id>/input/ ──(tar)──► /sandbox/work (+ git baseline)
      ▲                                                                   │ agent works
      │ 3-way sync (base = input/)                                        │ incremental mirror (chat: every 5s)
      └──────────────────── results/tasks/<id>/work/ ◄────────────────────┘
```

The CLI streams a tar straight into `input/` (`orchestrator stage`); there is no intermediate `results/.incoming/<id>.tar` file or `uploads/` folder for the CLI. The pull back is **incremental**: the sandbox keeps a per-generation file list, and only changed files (newer ctime) or new files are transferred. All other files in `work/` are hard links to the previous copy (and to `input/` if unchanged), so each mirror costs only the size of the changes.

**Git baseline.** If the workspace has no `.git`, the orchestrator runs `git init` in the sandbox and creates an initial commit "workspace snapshot (before task)" containing exactly what you uploaded, so the agent (and the `reviewer` subagent) can use `git status` / `git diff`. `.git` (at any depth) is never pulled back into `work/`, never appears in `changes.txt` and is never synced into `--workspace`.

## 1. CLI (`./agent`), on the machine running the stack

| Flag | Meaning | Location in the sandbox |
|---|---|---|
| `--workspace DIR` | The contents of DIR become the workspace (for projects) | `/sandbox/work/*` |
| `--input PATH` | Adds a file or folder; can be repeated. **Not** synced back | `/sandbox/work/<name>` |
| `--no-sync` | Do not write changes back to `--workspace` (inspect them in `results/` only) | |
| `--repo URL` | The orchestrator runs `git clone --depth 1` (`https://` only) | `/sandbox/work/repo` |

```bash
# Work on a project
./agent run "Run the tests and fix the failures" --workspace ~/code/myapp --policy python

# Add a few data files
./agent run "Summarize the report and compute the mean of the score column" \
  --input ~/Downloads/report.pdf --input ./scores.csv

# They combine: a project plus extra files
./agent run "Apply the new spec" --workspace ./myapp --input ./spec-v2.md
```

- When packing, the CLI **skips** `.git`, `node_modules`, `.venv` and `__pycache__`.
- If `--workspace` is inside a git repo, the CLI sends only the files git does not ignore (tracked and untracked,
  per `git ls-files -co --exclude-standard`). Build and cache folders listed in `.gitignore` are not sent
  and are never overwritten by the sync. To send everything: `--all-files`.
- The default size limit is 4096 MB (`MAX_UPLOAD_MB` in `.env`). It only exists to protect the disk.

### Large codebases

`openshell sandbox exec` (0.1.8) rejects stdin larger than 4 MiB, and `sandbox upload` needs `ssh` and an `/etc/passwd`
entry for the orchestrator's uid. So the orchestrator compresses the workspace (`tar | gzip -1`),
splits it into 3 MiB chunks, joins them in the sandbox and then extracts. Workspace size is no longer limited;
this was tested with about 44 MB (38 MiB compressed, 13 chunks). The pull back (stdout) has no limit.

- `input/`, `work/` and the live snapshots use hard links, so they take no extra disk space.
- The diff step skips hashing for files whose size and mtime are unchanged (tar preserves mtime in both directions).
- `chat` stretches its mirror interval so that pulling the workspace takes at most about 1/4 of the time.
- For large codebases, let the agent delegate file scanning to parallel `scout` subagents,
  see [subagents.md](subagents.md).
- Tar files are extracted with `tarfile` using `filter="data"`. Entries with absolute paths, `..`, links pointing outside or device files are rejected.

Results are stored in:

```
results/tasks/<id>/
├── status.json     status (+ live progress: state, progress), model/policy/profile, summary, usage (tokens, cost)
├── events.jsonl    every pi event (tool calls, messages…) for auditing
├── stderr.log      pi's stderr + tar warnings from pulling results (unreadable files are skipped)
├── input/          the workspace BEFORE the agent ran (base for diff / merge)
├── work/           the workspace AFTER the run = mirror of /sandbox/work  ← the result
├── changes.txt     list of changes: A (added) / M (modified) / D (deleted) <TAB> path (see the rules below)
├── changes.patch   unified diff of the changes (for review)
├── prompt.txt      the full prompt
├── artifacts/      working files: notes/, logs/, subagents/ (NOT synced to --workspace)
└── session/        pi's session JSONL
```

See what the agent changed: `cat results/tasks/<id>/changes.patch`. Re-check the result with
`./agent review <id>`, see [subagents.md](subagents.md#working-files-and-re-review).

### Progress tracking

While `pi --mode json` runs, the orchestrator reads the event stream (`events.jsonl`) about once per second
(`PROGRESS_POLL_SECONDS`) and writes to `status.json`:

- `state`: `queued` / `running` / `retrying` (pi is retrying an LLM error on its own, e.g. a 429) / `done` / `failed` / `error`.
  `status` keeps its original values (`queued/running/done/failed/error`; it stays `running` during a retry), so
  older clients polling `status` are not affected.
- `progress`: `step` (the current step, e.g. `turn 3: running bash`, `retrying (1/3) in 2s: 429 ...`,
  `saving workspace and session`), `tools_running`, `turns`, `tool_calls`, `tool_errors`, `retries`,
  `retry` (attempt, delay, error), `tokens` (`input`/`output`/`total`/`cost`), `elapsed_s`, `settled`
  and `line` (a one-line summary for the CLI).

pi really finishes at the `agent_settled` event; `agent_end` only closes one run (pi may still retry after it).

`./agent run` prints a progress line to stderr whenever the step changes (and every 30 s); the final result JSON still goes to stdout:

```
[00:03] running  preparing sandbox
[00:09] running  turn 1: running write | turns 1, tool calls 1, tokens 2.1k in / 85 out
[00:14] retrying retrying (1/3) in 2s: 429 RESOURCE_EXHAUSTED ... | turns 2, tool calls 2, ...
```

To follow a running task from another terminal: `./agent status <id> --follow` (prints progress until the task ends,
then `status: <state>`). `./agent status <id>` without `--follow` prints the raw `status.json`.
`AGENT_PROGRESS=0` turns off `run`'s progress line; `AGENT_PROGRESS_INTERVAL` (seconds, default 1) and
`AGENT_PROGRESS_HEARTBEAT` (default 30) tune how often it prints. `agent.bat` behaves the same way (it is the same Go CLI).

### Sync back to `--workspace`

When `run` or `chat` ends, the CLI applies the changes in `changes.txt` to the `--workspace` folder. It does a 3-way merge with `input/` as the base:

| Agent | You (while the agent ran) | Result in `--workspace` |
|---|---|---|
| Added / modified a file | Did not touch it | The agent's version is written |
| Deleted a file | Did not touch it | Deleted. A folder the agent removed entirely is also removed if it is empty on your side |
| Added / modified a file | Also edited that file | **Your version is kept**; the agent's version is saved as `<file>.agent-<id>` |
| Modified a file | Deleted that file | **Not recreated**; the agent's version is saved as `<file>.agent-<id>` |
| Deleted a file | Edited that file | The file is kept and reported |
| Turned folder `a/` into file `a` (or the reverse) | Did not touch `a` | Replaced with the new type |
| Turned folder `a/` into file `a` | Added/edited files in `a/` | Your `a/` is kept; the agent's file is saved as `a.agent-<id>` |

- Folders that are not uploaded (`.git`, `node_modules`, `.venv`, `__pycache__`) are never touched.
- Files sent with `--input` are not copied back into the workspace. So an `--input` name **must not match**
  a top-level entry of `--workspace` (and two `--input`s must not share a name). On a clash, the CLI stops
  before uploading and reports an error, because otherwise the agent's changes to that entry would be dropped.
- `<file>.agent-<id>` copies (`<id>` is 12 hex characters) are **not uploaded** on the next run. Review and delete them yourself.
- To re-apply by hand, or apply to a different folder: `./agent sync <task-id> <dir>` (Windows: `.\agent.bat sync <task-id> <dir>`).
  The `AGENT_RESULTS_DIR` environment variable changes the `results` folder that `sync` reads (used by tests).
- During `chat`, `results/tasks/<id>/work/` and `session/` are updated every `CHAT_SYNC_SECONDS` seconds (default 5; `0` updates only on exit). With `--workspace`, changes are also applied to your folder during the chat, see below.

### Live sync during chat

With `./agent chat --workspace DIR` (without `--no-sync`), after each mirror the orchestrator writes a snapshot `results/tasks/<id>/live/<seq>/` (hard links; `000000` is `input/`) together with `live/<seq>.changes` (same format as `changes.txt`). A background loop in the CLI, every ~2 seconds, applies each snapshot in order to `DIR` with the same 3-way merge rules as above (base = the previous snapshot), then deletes the applied snapshot. The loop **does not write to the terminal**; its log is `results/tasks/<id>/live-sync.log`. Conflicts still produce `<file>.agent-<id>`.

#### The other direction: your edits → the agent

During a chat, files you change in `DIR` (by hand, in an editor, with `git pull`, adding or deleting files) are also sent to `/sandbox/work`. On each round (~2 seconds), the same background loop:

1. Finds regular files whose mtime is newer than the previous round and that differ from the snapshot just applied, plus files from the snapshot that were in `DIR` last round but have since been deleted.
2. Filters them like the upload step: skips `.git`, `node_modules`, `.venv`, `__pycache__`, `.pytest_cache`, `<file>.agent-<id>` and `--input` names. In a git repo it keeps only files git does not ignore (unless `--all-files` is set). Symlinks are not sent.
3. Writes a batch `results/tasks/<id>/push/<n>/` containing `rows` (`changes.txt` format), `new/` (your version) and `base/` (the snapshot version). Only one batch is pending at a time.

On the next mirror (every `CHAT_SYNC_SECONDS` seconds), the orchestrator applies the batch to the sandbox with a 3-way check done **inside the sandbox**:

| State of the file in the sandbox | Result |
|---|---|
| still equal to `base` (or to your previous push) | your version is written / deleted as you did |
| already equal to your version | nothing to do |
| the agent changed it since `base` | **conflict**: nothing is overwritten; your version stays in `DIR`, and the agent's version later arrives through live sync as `<file>.agent-<id>` |
| a folder, a symlink, or has a symlinked parent | conflict, not written |

Per-file results are in `push/<n>.result` and `live-sync.log` (`> path` = sent, `! path` = conflict). The next snapshot carries `live/<seq>.echo`: the list of rows that only bring back your own edits. The CLI skips those rows, so if you edit the file again before the snapshot arrives, your newer version is not overwritten and no false conflict appears.

Limits:

- Edits that keep the old mtime (e.g. `cp -p`, `touch -r`) are not detected.
- Edits made in the last ~`CHAT_SYNC_SECONDS` seconds before you leave the chat may not reach the sandbox. Your file still stays as is in `DIR`; the log records `push batch ... not answered`.
- `AGENT_LIVE_PUSH=0` turns this direction off (agent → `DIR` only).

When you leave the chat, the CLI waits for the loop to apply the remaining snapshots (up to ~60 s, tracked by `live/DONE`), prints a one-line summary with the log path (including how many of your edits were sent to the agent), then deletes `live/` and `push/`. The final `sync_back` step no longer runs after a chat, because the base has moved with each snapshot; the exit code is unchanged (`0` / `3` / `4` / the task's code). `run` still syncs once at the end.

### Resuming a chat (`--resume`)

```bash
./agent chat --resume <task-id>                    # reuse the old task's recorded workspace.path
./agent chat --resume <task-id> --workspace DIR    # or point at a different folder
```

Every chat or run with `--workspace` records the absolute path in `results/tasks/<id>/workspace.path`. When `--resume X` has no `--workspace` and that path still exists, the CLI reuses it (and prints it). Task `X` must be a chat or run that has a `session/`. The new task is staged from `--workspace` if given, otherwise from `X`'s `work/`; `X`'s `session/` is pushed into the sandbox and pi runs with `--continue` (the cwd is still `/sandbox/work`). Profile, policy, provider, model and thinking default to the values in `X`'s `status.json`; set flags to override them. The new task's `status.json` has `resumed_from: X`. The first prompt is optional.

**Safety.** The sync step does not trust `changes.txt`, since that file is generated from a file tree the agent created. Every line must have the form
`A|M|D<TAB>path`. The path must be a relative posix path with no empty, `.` or `..` components,
and must not contain TAB, CR or LF. The line must also match the real file trees: `A`/`M` need a regular file in `work/`,
`M`/`D` need the file in `input/`, and for `D` the file must no longer exist in `work/`. Any invalid line is rejected and counted as a failure.
The CLI never writes or deletes outside `--workspace` and never writes through a symlink: if a parent folder in the
workspace is a symlink the line is rejected, and if the target file itself is a symlink it is treated as a conflict. A failed step
(e.g. a read-only file) does not stop the whole process. The CLI always prints a summary line `N applied, C conflicts, F failed`.

**Exit codes** of `run`, `chat` and `sync`:

| Code | Meaning |
|---|---|
| `0` | The task finished and the sync was clean |
| non-zero from the task (usually `1`) | The task failed. This code wins regardless of the sync |
| `2` | Usage error (e.g. clashing `--input` names) |
| `3` | The sync had conflicts: `<file>.agent-<id>` copies were written |
| `4` | The sync had errors: a `changes.txt` line was rejected, a copy/delete failed, or `changes.txt` is missing |

Tests for the sync step (no Docker needed): `bash tests/test_sync.sh`.

## 2. HTTP API, from another machine over an SSH tunnel / Tailscale

```bash
ssh -L 3000:127.0.0.1:3000 user@server     # keep this open in a separate window
API=localhost:3000
```

**Step 1: upload** (returns an `upload_id`):

```bash
# A whole folder: send a tar or tar.gz
tar -czf - -C ~/code/myapp . | curl -X POST --data-binary @- $API/uploads
# → {"upload_id": "3f2a9c1b7d4e"}

# A single file: send the raw bytes with ?filename=
curl -X POST --data-binary @report.pdf "$API/uploads?filename=report.pdf"
```

**Step 2: create a task** that uses the upload:

```bash
curl -X POST $API/tasks -d '{
  "prompt": "Security review",
  "profile": "security-review",
  "upload_id": "3f2a9c1b7d4e"
}'
# → {"id": "b373cdc6e26a", "profile": "...", "policy": "...", "model": "gemini-4-hydrogen"}
```

**Step 3: follow it and fetch the result**:

```bash
curl $API/tasks/b373cdc6e26a                       # status: queued/running/done/failed/error; state (+ retrying), progress
curl $API/tasks/b373cdc6e26a/events                # pi's JSONL events
curl $API/tasks/b373cdc6e26a/changes                # A/M/D list
curl -o out.tar.gz $API/tasks/b373cdc6e26a/output.tar.gz && tar -xzf out.tar.gz   # = work/
```

An upload can be used by several tasks; each task gets its own copy.
Symlinks pointing outside the upload (absolute paths or `..`) are skipped and listed in the response's `warnings`;
a regular file with a `..` path still causes the whole upload to be rejected (400).

## 3. Notes

- The agent can write only in `/sandbox` and `/tmp`. The shared context tells the agent to put results in `/sandbox/work`.
- Do not upload secrets. The sandbox blocks egress, but file contents are still sent to Gemini as part of the context.
- `results/tasks/` is not cleaned up automatically. Delete by hand: `rm -rf results/tasks/<id>`. The CLI streams straight into `input/`, so it
  leaves no temporary copies. When the orchestrator starts, HTTP uploads (`results/uploads/`) and temporary files in `results/.incoming/`
  older than `UPLOAD_TTL_HOURS` (default 24) are deleted.
- `changes.txt`: one `OP<TAB>PATH` per line, where `OP` is `A|M|D` and `PATH` is a relative posix path in UTF-8 that does not start
  with `/`, has no empty / `.` / `..` components, and contains no `\n` `\r` `\t`. Files whose names break these rules (e.g. names with
  newlines, non-UTF-8 names) are not written to `changes.txt`; they are listed in `skipped_paths` in `status.json`
  and are therefore not synced to `--workspace`. A change of the executable bit (`chmod +x`) also counts as `M`.
- The number of concurrent sandboxes (`MAX_PARALLEL_SANDBOXES`) is shared by the HTTP API and every `./agent run/chat/review` command
  (file locks in `results/.slots/`). A task waiting for a slot is in the `queued` state.
- If the orchestrator restarts (or is killed) mid-task, running tasks are marked `status: error`,
  `error: "orchestrator restarted"`, and their sandboxes are deleted when the orchestrator comes back. A task hit by `SIGTERM`/`SIGHUP`
  records `error: "interrupted (SIGTERM)"` (or `SIGHUP`).
- Stopping `tqt-agent run/chat/review` (Ctrl-C, `kill`, closing the terminal) also stops the task in the container. `docker compose exec`
  does not forward signals into the container, so the CLI holds a "lease" `results/.leases/<id>` (renewed every 5 seconds). When the CLI receives
  a signal, it writes `stop <SIGNAL>`; the orchestrator sees it right away, records `error: "interrupted (SIGINT)"`, deletes the sandbox and frees the slot.
  With `run`, the first Ctrl-C waits for the cleanup to finish (a few seconds) and a second one exits immediately (the task is still stopped). If the CLI
  dies outright (`kill -9`, the machine goes away), the task is stopped once the lease has not been renewed for `CLIENT_LEASE_SECONDS` seconds (default 60), with
  `error: "interrupted (the agent CLI went away: ...)"`. Tasks created through the HTTP API have no lease and are not affected.
- When `TASK_TIMEOUT_SECONDS` runs out: `status: failed`, `error: "timeout"`; the work done so far is still
  pulled back into `work/`. A truncated final answer (`stopReason: length`) is also `failed`; LLM errors (e.g. 429)
  that pi retried successfully do not count.
