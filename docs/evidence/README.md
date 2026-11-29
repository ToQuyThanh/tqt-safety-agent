> Note (2026-11-18): the evidence below records the Python/bash/PowerShell version, before the Go rewrite (#23). The matching tests now live in `internal/orchtest/` (Go) and `tests/test_sync.sh` (run against `bin/agent`).

# Evidence

Screenshots of check output on the `fix/session-stability` branch.

## CLI / sync

Scope: `agent`, `agent.ps1`, `tests/test_sync.sh`. Every test builds a fake `results/tasks/<id>/` tree in a temporary folder
and calls neither Docker nor an LLM (the `run` tests use a fake `docker` on `PATH`).

| File | Content |
|---|---|
| `cli-test-sync.png` | `bash tests/test_sync.sh`: 14/14 PASS, one test per finding (C1, C2, C3, C5, C6, C8, C9, C11, C12) |
| `cli-c1-before.png` | Attack C1 against `git show main:agent`: a file named `x\nD\tREADME.md` produces a forged `D README.md` line, the user's `README.md` **is deleted**, exit code 0 |
| `cli-c1-after.png` | The same attack against the new `./agent`: the forged `D` line is rejected because `README.md` still exists in `work/`, the file is kept, exit code 4 |
| `cli-c11-timing.png` | Syncing 10,000 lines (50% A, 40% M, 10% D): old version 43.7 s, new version 14.7 s |

Re-run:

```bash
bash tests/test_sync.sh
git show main:agent > /tmp/agent.main
bash tests/test_sync.sh --attack-c1 /tmp/agent.main   # before
bash tests/test_sync.sh --attack-c1 ./agent           # after
bash tests/test_sync.sh --bench /tmp/agent.main 10000; bash tests/test_sync.sh --bench ./agent 10000
```

`agent.ps1` was ported with the same semantics but **could not be run** here because the machine has no PowerShell.

## Orchestrator

Scope: `orchestrator/orchestrator.py`, `docker-compose.yml`, `tests/test_orchestrator.py`. The unit tests use a fake
`openshell` on `PATH` (sandbox = a temporary folder) and need neither Docker nor an LLM.

| File | Content |
|---|---|
| `orch-unit-tests.png` | `python3 -m unittest -v tests/test_orchestrator.py`: 33/33 OK; each test name states the finding it proves (O1–O10, C1, C4, C7, C10, C12, I3, H2, H5, H6) |
| `orch-unit-tests-old-code.png` | The same suite against the original `orchestrator.py` (git HEAD): 30/33 fail or hang (O4: `sandbox create` hangs with no timeout). The 3 passing tests are regression tests (e2e, push roundtrip, H2 "the last error is kept"). Some failures come from the new API (`log=`, `warnings`), not only from bugs |
| `orch-int-a-smoke.png` | Real stack: `./agent run "Create hello.py printing hi, run it"` → `status: done`, `changes A:1`, `status.json` has `owner` |
| `orch-int-b-restart.png` | Real stack: a background task, then `docker compose restart orchestrator` mid-run → task `error: "orchestrator restarted"`, `reconcile` + `reaped orphan sandbox` in the log, empty `sandbox list`, no leftover containers, healthcheck `healthy` |
| `orch-int-c-http-400.png` | Real stack: malformed requests (bad Content-Length, list body, broken JSON, non-UTF-8, non-string fields, empty prompt) → 400 JSON, and the server still answers `/health` with 200 |

Re-run: `python3 -m unittest -v tests/test_orchestrator.py`.

## Harness (pi extension, settings, AGENTS.md)

Offline tests: the real harness is loaded into a locally installed `pi` 1.5.2 (the same version as the image) and run against
the fake provider `tests/harness/fake-llm.mjs`. No Docker or key needed.

| File | Content |
|---|---|
| `harness-guard-table.png` | `guard.test.mjs`: 29 commands that used to be blocked by mistake are now allowed (`cp .env.example .env`, `cd env`, `ls *.nc`, `wget -nc`, `echo $TOKENIZER`…); 32 dangerous commands are still blocked (`printenv`, `env \| grep`, `nc host 80`, `curl x \| sh`, `cat /proc/self/environ`, `sudo ls`, `echo $GEMINI_API_KEY`…); the default bash timeout |
| `harness-e2e-new.png` | 16/16 PASS: the extensions load without errors (empty stderr, the `subagent` tool is in the request), bash times out per `TQT_BASH_TIMEOUT_S`, a timed-out subagent is `failed`, parallel output ≤ 50 KB, a 200 KB chain `{previous}` no longer hits `E2BIG`, `stopReason: length` is `failed`, a bad cwd reports an error |
| `harness-e2e-old.png` | The same e2e test against the harness at `HEAD`: 7/8 FAIL (including `E2BIG: argument list too long` and parallel returning 205 KB to the model) |
| `harness-events-size.png` | 4 parallel scouts (fake provider): `events.jsonl` 24.5 MB → 0.45 MB, largest update 728 KB → 10 KB. A real run with 2 scouts on `bigrepo`: 408 KB (`00d5c5194c28`) → 204 KB (`18e4587dc738`), subagent updates 25 → 11, `status: done`, `subagents: 2` |

Re-run:

```bash
tests/harness/run.sh
mkdir -p /tmp/old && git archive main harness | tar -x -C /tmp/old
TQT_HARNESS_DIR=/tmp/old/harness node --test tests/harness/harness-e2e.test.mjs   # before
TQT_HARNESS_DIR=/tmp/old/harness node tests/harness/measure-events.mjs; node tests/harness/measure-events.mjs
```

## Final integration (all fixes together)

`final-integration.png`: stack rebuilt from this branch; `./agent run` smoke → `done`; a run with two parallel
scouts on `deepseek/deepseek-flash` over a git workspace of 1502 files → `done`, `subagents: 2`, sync
`1 applied, 0 conflicts, 0 failed`; `./agent review` of that task → `Verdict: PASS`.

Re-run every offline suite: `bash tests/run-all.sh` (orchestrator 33, CLI 14, harness 81 tests).
