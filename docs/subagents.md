# Subagents, DeepSeek and task review

pi has no built-in "team" feature. This repo uses a **subagent** extension, based on the example that ships with pi 1.5.2
(`examples/extensions/subagent`) and adapted for the sandbox. The extension lives in
`harness/_shared/extensions/subagent/` and is part of every profile.

## How it works

The main agent gets an extra `subagent` tool. Each tool call makes the extension start a separate `pi`
process in the **same sandbox**: same workspace, same policy, empty context. There are 3 modes:

| Mode | Parameters | Notes |
|---|---|---|
| Single | `{ agent, task }` | One agent, one job |
| Parallel | `{ tasks: [...] }` | Up to 8 tasks, 2 at a time, each starting after a random 0-1.5 s delay |
| Chain | `{ chain: [...] }` | Runs in sequence; `{previous}` is the previous step's output |

Built-in agents, in `harness/_shared/agents/`:

| Agent | Model | Tools | Use for |
|---|---|---|---|
| `scout` | `deepseek/deepseek-flash` (1M context) | read, grep, find, ls, bash | Scanning/reading many files, mapping a large codebase |
| `planner` | the task's model (Hydrogen) | read, grep, find, ls | Planning from the scouts' findings |
| `reviewer` | the task's model | read, grep, find, ls, bash | Reviewing changes (read-only) |
| `worker` | the task's model | all | Carrying out a clearly described piece of work |

Workflow prompt templates: `/implement <job>` (scout → planner → worker),
`/scout-and-plan <job>`, `/implement-and-review <job>`.

```bash
./agent run "/implement add a cache to the session store" --workspace ~/code/app
./agent run "Use 3 parallel scouts on src/, lib/, tests/ to find every call to X, then fix them" --workspace ~/code/app
```

Differences from pi's original example:

- **Only harness agents are used.** `agentScope` is always `user`. `.pi/agents/` in the workspace is code
  the user uploaded, which is not trusted, and `--mode json` has no UI to ask for confirmation anyway.
- **No nesting:** a subagent cannot call another subagent (`TQT_SUBAGENT_DEPTH`).
- **Every subagent run is recorded** in `/sandbox/artifacts/subagents/` (see below).

## Limits and stability

| Mechanism | Value | Notes |
|---|---|---|
| Timeout per subagent | 900 s, env `TQT_SUBAGENT_TIMEOUT_S` (`0` = off) | On timeout the child process is stopped (SIGTERM, then SIGKILL after 5 s) and the result is `failed` with `Subagent timed out after ...` |
| Bash command timeout | 600 s, env `TQT_BASH_TIMEOUT_S` | Set by `guard.ts` when the model passes no `timeout`; applies to both the main agent and subagents |
| Concurrency | 2 at a time + random 0-1.5 s delay | Fewer 429s when many subagents call the same provider |
| Output returned to the model | ≤ 50 KB / 2000 lines (like pi's built-in tools) | Parallel: each task gets an equal share, then the whole block is truncated again. The truncation notice gives the full path of the `.md` file in `/sandbox/artifacts/subagents/` |
| Chain `{previous}` | Truncated to ≤ 50 KB before substitution | The task is passed to the child `pi` over **stdin**, not argv, so large tasks no longer hit `E2BIG` |
| `stopReason: "length"` | `failed` | The output was cut off at the model's output token limit, so it does not count as a success |
| `cwd` | must exist and be inside `/sandbox` (or the session's cwd) | Otherwise a clear error is returned and no child process is started |
| stderr | last 20 KB kept | Truncated while the stream is read |
| Tool details / `events.jsonl` | slimmed down | `details` keeps only the assistant's text and tool calls (shortened) for display in the TUI; updates are sent at most once per second. The full transcript is in `<run>.json` (unindented JSON) |

Measured with `tests/harness/measure-events.mjs` (4 parallel scouts, large transcripts, fake provider): the main agent's
`events.jsonl` dropped from about 22 MB to about 0.45 MB, and the text returned to the model from 200 KB to 48.6 KB.

## DeepSeek

- Key: `DEEPSEEK_API_KEY` in `.env` (visible only to the orchestrator/gateway services). Provider profile:
  `providers/deepseek.yaml`. The sandbox only receives a placeholder; the gateway's proxy replaces it with
  `Authorization: Bearer <key>` when a request goes to `api.deepseek.com`.
- Egress: every policy has a `deepseek_api` rule (`api.deepseek.com:443`, `node` binary only).
- Every provider that has a key is attached to the sandbox. That way the main agent runs on Gemini while scouts can still
  call DeepSeek.
- **No key yet:** the orchestrator removes the `model:` line of `scout` when pushing the harness into the sandbox, and the scout
  uses the task's model (log: `agent scout: provider deepseek has no key, inherits the task model`).
- DeepSeek can be the main model: `--provider deepseek [--model deepseek-flash|deepseek-v4-pro]`.
  The default model for other tasks is still `gemini-4-hydrogen`.
- To change the scout's model, edit `model:` in `harness/_shared/agents/scout.md`. To change the thinking level:
  `modelThinkingLevels` in `harness/_shared/settings.json`.

## Working files and re-review

Each task keeps:

```
results/tasks/<id>/
├── prompt.txt        the full prompt (status.json keeps only the first 500 characters)
├── changes.txt       A/M/D <TAB> path
├── changes.patch     unified diff input/ → work/ (binary files or files > 2 MB are only listed)
├── artifacts/        = /sandbox/artifacts: NOT synced to --workspace
│   ├── notes/, logs/ plans and check output written by the agent (required by the task-report skill)
│   └── subagents/    one entry per subagent run: <ts>-<agent>.md (task + output),
│                     .json (full transcript, usage, stderr), index.jsonl (the list)
├── session/          pi's session JSONL (for both run and chat)
└── events.jsonl      the main agent's event stream
```

```bash
./agent artifacts <id>          # list notes / logs / subagent runs
./agent review <id>             # create a new task that re-checks task <id>
./agent review <id> --policy python   # when dependencies must be installed to re-run the tests
```

`review` runs the `harness/review/` profile in a new sandbox:

- The workspace is the old task's `work/`.
- The read-only folder `/sandbox/review/` contains `prompt.txt`, `summary.md`, `changes.txt`,
  `changes.patch`, `artifacts/` and `transcript.jsonl`.

The reviewer checks every requirement and every claim against the diff, **re-runs** the checks itself, and
writes `artifacts/REVIEW.md`. The file's first line is `Verdict: PASS | PARTIAL | FAIL`, which is read into
`status.json` (`verdict`, `review_of`). The old task gets a `reviews` list.
`./agent review` exits with 0 when the verdict is `PASS`, and 1 otherwise.

HTTP: `POST /tasks/<id>/review` (optional body: `policy`, `provider`, `model`, `thinking`),
`GET /tasks/<id>/patch`, `GET /tasks/<id>/artifacts.tar.gz`.
