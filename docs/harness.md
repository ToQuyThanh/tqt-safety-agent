# Harness configuration (pi): context, skills, extensions, prompts

The `harness/` folder holds the whole configuration of the pi agent that runs in the sandbox. At the start of every task, the orchestrator pushes it to `/sandbox/.pi/agent` (which is `PI_CODING_AGENT_DIR`). So **edits in `harness/` take effect on the next task**, with no image rebuild.

```
harness/
├── _shared/                  # applies to EVERY profile (pushed first)
│   ├── settings.json         # default model/thinking, 429 retry, compaction, project trust
│   ├── models.json           # gemini-4-* for the google-vertex (default) and google (AI Studio) providers
│   ├── AGENTS.md             # shared context: the sandbox environment, safety rules
│   ├── extensions/guard.ts   # blocks dangerous commands and writes outside the workspace, redacts secrets
│   ├── extensions/truncation.ts  # explains truncated answers (stopReason length) in the TUI
│   ├── extensions/subagent/  # the `subagent` tool (single/parallel/chain), see docs/subagents.md
│   ├── agents/               # scout (DeepSeek), planner, reviewer, worker, verifier
│   ├── skills/
│   │   ├── prompt-refiner/   # step 1 of every task: rewrite the prompt so it is clear and complete
│   │   ├── autorun-preflight/ # step 2: settle scope, done criteria, limits
│   │   ├── run-tests/        # detect and run tests/linters
│   │   ├── verify/           # self-check before reporting done (focused tests / UI screenshot)
│   │   └── task-report/      # format of the final task report
│   └── prompts/              # /fix-tests, /implement, /scout-and-plan, /implement-and-review
├── default/                  # the default profile
│   ├── profile.json          # the profile's default policy (NOT pushed into the sandbox)
│   └── APPEND_SYSTEM.md      # the agent's role
├── security-review/
│   ├── profile.json          # offline policy, thinking high
│   ├── APPEND_SYSTEM.md      # reviewer role, writes only SECURITY_REPORT.md
│   └── skills/secure-code-review/SKILL.md
└── review/                   # used by `./agent review <id>`: re-checks a task, writes REVIEW.md + verdict
```

Before pushing it into the sandbox, the orchestrator merges `_shared/` with the profile into a temporary folder, then adjusts it:
it sets Vertex's `baseUrl` (when `GOOGLE_CLOUD_PROJECT` is set) and removes the `model:` line of any agent whose provider has no key.

**Overlay:** `_shared/` is pushed first, then `<profile>/`. When names collide, the profile's file **replaces** the one in `_shared/`; all other files are merged.
For example, to give a profile its own `settings.json`, copy the full contents of `_shared/settings.json` and edit the copy.

## Verified results (issue #15)

The default profile asks the agent for a short summary (what it did, the result, what is still open; no log dumps) and
to check its own work before reporting done, using the `verify` skill:

- Code tasks: a few focused cases (normal, edge, error), not a long suite.
- UI/design tasks: take a screenshot and check it against each requirement.
- Checks run in the background through the `verifier` agent via the `subagent` tool (parallel mode); the main agent only receives
  the PASS/FAIL conclusion. The skill caps each call at 3 tasks; the extension runs 2 at a time, at most 8 tasks (fewer 429s).
- The `Verification` section of the final report states what was verified and how, and whether it passed.

**Screenshots:** the sandbox image does **not yet** include a headless browser (`sandbox-image/Dockerfile` has only node, python, git...).
The `offline` policy does not allow downloads at run time, so the skill does not install one. Without one, the skill checks the HTML/CSS structure and
writes `Not verified: no screenshot tool in sandbox`. `TODO(verify)`: add chromium to the image at build time (no egress needed
at run time) once a version has been chosen and pinned.

## Ask before the run, not during it (preflight)

Every task starts with 2 skills, in the order given in `_shared/AGENTS.md`:

1. `prompt-refiner`: rewrites the request so it is clear and complete (goal, context, expected output, constraints,
   done criteria, assumptions), saved to `artifacts/notes/refined-prompt.md`.
2. `autorun-preflight`: settles the scope, what not to touch, the done criteria and the limits (number of fix rounds,
   destructive actions...), saved to `artifacts/notes/preflight.md`.

`./agent run` in a terminal asks **before** running:

1. A short sandbox pass (a few seconds, one model call; it sees only the workspace's file names, not their
   contents) runs the 2 skills in preflight mode and returns the refined prompt, scope, done criteria, limits
   and up to 3 questions, each with a default answer.
2. You answer each question (Enter = use the default), then choose `Y` (run), `n` (cancel, nothing runs,
   exit 130) or `e` (add a note for the agent).
3. The task's prompt is the refined version plus a `## Preflight (confirmed by the user before the run)` section
   (the original request, scope, criteria, answers). From then on the task runs without asking anything. The questions and
   answers are saved in `results/tasks/<id>/preflight/preflight.json`.

No questions are asked with `--yes`/`-y`, with `AGENT_PREFLIGHT=0`, when stdin/stdout is not a terminal (scripts, pipes,
CI), or through the HTTP API. In those cases the agent writes its own contract with the narrowest reasonable scope and records its
assumptions in the final report. If the preflight pass fails (model error, broken JSON, over `PREFLIGHT_TIMEOUT_SECONDS`, default 300),
the CLI asks whether to run with the original prompt. `agent chat` has no such pass: the agent asks directly in the chat when needed.
The `review` profile skips both skills.

## What pi reads, and where

| File | Effect |
|---|---|
| `AGENTS.md` | Context, always loaded into the prompt. pi also loads `AGENTS.md`/`CLAUDE.md` found in the workspace (of the uploaded project) |
| `APPEND_SYSTEM.md` | Appended to pi's default system prompt. Used for each profile's role |
| `SYSTEM.md` | **Replaces** pi's whole system prompt. Use only when really needed |
| `settings.json` | pi settings ([list of fields](https://pi.dev/docs/settings)) |
| `models.json` | Custom models and providers |
| `skills/<name>/SKILL.md` | A skill. Only its name and description are in the prompt; the body is loaded on demand |
| `extensions/*.ts` | TypeScript extensions, loaded with jiti, no build step |
| `prompts/<name>.md` | Prompt templates, invoked with `/<name>` at the start of a prompt |

`settings.json` sets `"defaultProjectTrust": "never"`. As a result, `.pi/` in an uploaded project (which may contain extensions, i.e. executable code) **is not loaded**, while the project's `AGENTS.md` is still read as context.

## Creating a new profile

```bash
mkdir -p harness/data-analyst/skills/csv-report
cat > harness/data-analyst/profile.json <<'EOF'
{ "description": "Analyze CSV/Excel data, produce a markdown report + charts.", "policy": "python" }
EOF
cat > harness/data-analyst/APPEND_SYSTEM.md <<'EOF'
You are a data analyst. Load data with pandas, check data quality first,
and write REPORT.md plus PNG charts into the workspace.
EOF
```

Use the profile:

```bash
./agent run "Analyze revenue by month" --profile data-analyst --input ./sales.csv
./agent config        # list profiles/policies/models
```

Every field of `profile.json` is optional: `description`, `policy`, `model`, `thinking` (`off|minimal|low|medium|high`). Parameters passed in the request always take precedence. By repo convention, **do not set `model`** in a profile, so every profile shares `DEFAULT_MODEL` (Hydrogen).

## Writing a skill

```markdown
---
name: csv-report
description: Build a markdown report with charts from CSV/Excel data. Use when analysing tabular data files.
---

# CSV report
1. Load with pandas; print shape, dtypes, null counts.
2. ...
```

- `description` decides when the model uses the skill: state clearly **what** the skill does and **when** to use it.
- Put scripts and supporting documents in the skill folder and reference them with relative paths.
- To force a skill: start the prompt with `/skill:csv-report ...`.

## The `guard.ts` extension

This is a **secondary** blocking layer. The real security boundary is OpenShell (Landlock, seccomp, network policy). This extension exists to fail early, give the model a clear reason and keep secrets out of the transcript:

- Blocks bash commands: `rm -rf /`, `~`, `/sandbox`; `printenv`/`env`/`export -p`; `echo $..._KEY`/`_TOKEN`/...; reading `/proc/*/environ`; `nc`/`ncat`/`socat`/`telnet`; `curl … | sh`; `sudo`/`su`.
  Rules match only at **the start of a command** (start of the string, after `;`, `&&`, `||`, `|`, `$(`, a backtick or a newline,
  optionally preceded by `VAR=…`, `exec`/`nohup`/`xargs`… and a path such as `/usr/bin/`). As a result, commands like
  `cp .env.example .env`, `cd env`, `ls *.nc`, `wget -nc`, `echo $TOKENIZER` are not blocked by mistake.
- **Default bash timeout:** for any bash command where the model sets no `timeout`, the guard sets `timeout = 600` seconds
  (pi allows editing `event.input` in `tool_call`; see pi's `docs/extensions.md`, section `tool_call`).
  Change it with the env var `TQT_BASH_TIMEOUT_S` (`0` = off). Subagents load the guard too, so they get the same timeout.
- Blocks `write`/`edit` outside `/sandbox/work`, `/sandbox/artifacts` (working files kept for review) and `/tmp`.
- Redacts (`[REDACTED]`) strings that look like API keys, tokens or OpenShell placeholders in tool output.

To add a rule, add a line to `BLOCKED_BASH` (use `cmd(...)` to anchor it at the start of a command) or to `SECRET_PATTERNS`,
then add blocked/allowed cases to the table in `tests/harness/guard.test.mjs`. A new extension only needs a default export
`function (pi) { pi.on("tool_call", ...) }`. See [pi's extension docs](https://pi.dev/docs/extensions).

## Harness tests (offline)

```bash
tests/harness/run.sh
```

- `guard.test.mjs`: the table of allowed / blocked commands, the default timeout, write permissions.
- `subagent-helpers.test.mjs`: pure functions of the subagent extension (throttling, slim transcript, cwd, stderr).
- `harness-e2e.test.mjs`: loads the **real harness** into a locally installed `pi` (the same version as the image) and runs it against
  a fake provider (`fake-llm.mjs`, OpenAI-compatible, scripted replies). It checks that the extensions load
  without errors, the bash/subagent timeouts, parallel/chain output limits, `stopReason: length` and a bad cwd.
  Skipped if `pi` is not installed.
- `measure-events.mjs`: measures the size of `events.jsonl` for a run with 4 parallel scouts.
  Set `TQT_HARNESS_DIR=<another harness folder>` to compare with an older version (e.g. `git archive HEAD harness`).

## Settings worth tuning in `_shared/settings.json`

| Field | Current value | Notes |
|---|---|---|
| `modelThinkingLevels` | hydrogen=medium, argon=medium, carbon=high, deepseek-flash=low | Thinking level per model (Hydrogen = medium, issue #13). The `review` / `security-review` profiles keep `thinking: high` on purpose: re-validation needs deeper reasoning than a normal task |
| `hideThinkingBlock` | `true` | Only hides the thinking block in the TUI transcript (`./agent chat`). **It does not save tokens**: the model still thinks and is billed the same; only a lower level saves tokens. It does not affect `--mode json`: `events.jsonl` still contains the raw thinking blocks, while `summary` in `status.json` takes only `text` blocks and so has no thinking |
| `retry.*` | agent retries 6 times, backoff from 4s to 60s; `provider.maxRetries: 0` | Handles 429 errors. Per pi 1.5.2's `docs/settings.md` (Retry section): *"Keep `retry.provider.maxRetries` at `0` unless provider-level retries are required. Provider retries can delay Pi from handling quota and usage-limit errors itself."* Previously, 3 provider retries nested inside 4 agent retries made 429s drag on |
| `compaction.*` | on | Summarizes the context when it is nearly full |
| `defaultProjectTrust` | `never` | Does not load `.pi/` from uploaded code |

- **Do not set `enabledModels`.** This field is only used for model selection at startup and Ctrl+P cycling
  (`docs/settings.md`: *"Model patterns used for startup selection and model cycling"*). The orchestrator always
  passes `--model`, and patterns for providers without a key make pi print `Warning: No models match pattern ...`
  to stderr on every run. In `./agent chat` you can still switch models with `/model`.

### Gemini 4 context/output limits

Every model in use has a context window of ~1M tokens (`pi --list-models` with the repo's `models.json`):

| Model | Context | Max output | Source |
|---|---|---|---|
| `gemini-4-hydrogen`, `gemini-4-carbon` | 1.0M | 65.5K | `"contextWindow": 1048576`, `"maxTokens": 65536` in `models.json` (both `google-vertex` and `google`) |
| `gemini-4-argon` | 1.0M | 65.5K (Vertex) / 32.8K (AI Studio) | pi 1.5.2's built-in catalog |
| `deepseek-flash`, `deepseek-v4-pro` | 1M | 384K | pi 1.5.2's built-in catalog |

Hydrogen and Carbon are declared additionally in `models.json`, so when `contextWindow` is missing pi falls back to `128000`
(`docs/models-configuration.md`). The 1M figure comes from the operator and matches Argon in the catalog; Vertex's metadata
API cannot be used with an API key (`401 API keys are not supported by this API`).

**Output limit (`maxTokens`).** Hydrogen and Carbon used to get pi's default of `16384`. Gemini 4's thinking counts toward
the output budget, so a long prompt could use up the budget during thinking alone: the chat showed only
`Response was truncated before completion.`, and a "continue" turn started thinking again from scratch (issue #10). Vertex accepts
`maxOutputTokens` up to `1048576` and rejects `1048577` (tested on 2026-11-17 with Hydrogen; Carbon reports the same
maximum). The repo sets `65536`, the same as Argon in pi's catalog: enough room for thinking plus the answer while still
cutting off a rambling run. pi clamps `maxTokens` to the remaining context space (`clampMaxTokensToContext`),
so this value does not break requests with large inputs.

**Thinking cannot be capped by tokens.** pi controls Gemini 4 through `thinkingLevel` (`LOW`/`MEDIUM`/`HIGH`),
not through a budget, so `thinkingBudgets` in `settings.json` has no effect on these models. For shorter thinking, lower
the level: `--thinking low` / `minimal`, or `/thinking` in chat.

**When it is still truncated.** The `extensions/truncation.ts` extension shows a warning in the TUI with the number of output tokens used and
suggestions (lower thinking, split the request, switch models). A `run` task reports `status: failed` with the error
`output truncated (stopReason length): ...` and similar suggestions; the subagent extension treats this case as `failed`.

Compaction runs when the context nears `contextWindow - compaction.reserveTokens`. With 1M, long sessions keep more
history, but each request also sends more input tokens before compaction kicks in.

### Prompt caching

Caching is on by default and needs no extra configuration:

- **Gemini (Vertex / AI Studio):** uses Google's implicit caching. pi 1.5.2 does not create explicit `cachedContents`;
  cache hits are reported in `usage.cacheRead` (`cachedContentTokenCount`) and are not billed as input.
- **DeepSeek:** automatic prefix caching on DeepSeek's side; pi reads cache hits from usage.
- `PI_CACHE_RETENTION=long` only affects Anthropic/OpenAI, so it is not set.
- `cacheWarming` only runs when a model declares `promptCache` (the cache lifetime). Google publishes no such figure
  for implicit caching, and warming costs extra requests, so the repo does not declare it.

The cache only hits when the start of the prompt stays the same (system prompt, tools, earlier history), so a session's first turn
always misses. Figures from tasks in `results/` (2026-11-17): Vertex Hydrogen read ~51% of its input tokens from
cache, DeepSeek Flash ~72%.
