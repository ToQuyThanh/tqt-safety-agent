> Ghi chú (2026-11-18): bằng chứng dưới đây ghi lại bản Python/bash/PowerShell trước khi viết lại bằng Go (#23). Test tương ứng nay nằm ở `internal/orchtest/` (Go) và `tests/test_sync.sh` (chạy với `bin/agent`).

# Evidence

Ảnh chụp output của các check trên nhánh `fix/session-stability`.

## CLI / sync

Phạm vi: `agent`, `agent.ps1`, `tests/test_sync.sh`. Mọi test dựng cây `results/tasks/<id>/` giả trong thư mục tạm,
không gọi docker hay LLM (các test `run` dùng một `docker` giả trên `PATH`).

| File | Nội dung |
|---|---|
| `cli-test-sync.png` | `bash tests/test_sync.sh`: 14/14 PASS, mỗi test ứng với một finding (C1, C2, C3, C5, C6, C8, C9, C11, C12) |
| `cli-c1-before.png` | Tấn công C1 với `git show main:agent`: file tên `x\nD\tREADME.md` sinh ra dòng `D README.md` giả, `README.md` của người dùng **bị xoá**, mã thoát 0 |
| `cli-c1-after.png` | Cùng tấn công với `./agent` mới: dòng `D` giả bị từ chối vì `README.md` vẫn còn trong `work/`, file được giữ, mã thoát 4 |
| `cli-c11-timing.png` | Sync 10.000 dòng (50% A, 40% M, 10% D): bản cũ 43,7 s, bản mới 14,7 s |

Chạy lại:

```bash
bash tests/test_sync.sh
git show main:agent > /tmp/agent.main
bash tests/test_sync.sh --attack-c1 /tmp/agent.main   # before
bash tests/test_sync.sh --attack-c1 ./agent           # after
bash tests/test_sync.sh --bench /tmp/agent.main 10000; bash tests/test_sync.sh --bench ./agent 10000
```

`agent.ps1` đã được port cùng ngữ nghĩa nhưng **chưa chạy được** ở đây vì máy không có PowerShell.

## Orchestrator

Phạm vi: `orchestrator/orchestrator.py`, `docker-compose.yml`, `tests/test_orchestrator.py`. Unit test dùng một
`openshell` giả trên `PATH` (sandbox = thư mục tạm), không cần docker hay LLM.

| File | Nội dung |
|---|---|
| `orch-unit-tests.png` | `python3 -m unittest -v tests/test_orchestrator.py`: 33/33 OK, tên mỗi test ghi finding nó chứng minh (O1–O10, C1, C4, C7, C10, C12, I3, H2, H5, H6) |
| `orch-unit-tests-old-code.png` | Cùng bộ test chạy với `orchestrator.py` gốc (git HEAD): 30/33 fail hoặc treo (O4: `sandbox create` treo, không timeout). 3 test pass là test hồi quy (e2e, push roundtrip, H2 "lỗi sau cùng vẫn giữ"). Một số lỗi là do API mới (`log=`, `warnings`) chứ không chỉ do bug |
| `orch-int-a-smoke.png` | Stack thật: `./agent run "Create hello.py printing hi, run it"` → `status: done`, `changes A:1`, `status.json` có `owner` |
| `orch-int-b-restart.png` | Stack thật: chạy task nền rồi `docker compose restart orchestrator` giữa chừng → task `error: "orchestrator restarted"`, log `reconcile` + `reaped orphan sandbox`, `sandbox list` trống, không còn container sót, healthcheck `healthy` |
| `orch-int-c-http-400.png` | Stack thật: request sai (Content-Length lỗi, body là list, JSON hỏng, non-UTF-8, field không phải string, prompt rỗng) → 400 JSON, server vẫn trả `/health` 200 |

Chạy lại: `python3 -m unittest -v tests/test_orchestrator.py`.

## Harness (pi extension, settings, AGENTS.md)

Test offline: harness thật được nạp vào `pi` 1.5.2 cài trên máy (cùng version với image) và chạy với
provider giả `tests/harness/fake-llm.mjs`. Không cần docker hay key.

| File | Nội dung |
|---|---|
| `harness-guard-table.png` | `guard.test.mjs`: 29 lệnh trước đây bị chặn nhầm nay được phép (`cp .env.example .env`, `cd env`, `ls *.nc`, `wget -nc`, `echo $TOKENIZER`…); 32 lệnh nguy hiểm vẫn bị chặn (`printenv`, `env \| grep`, `nc host 80`, `curl x \| sh`, `cat /proc/self/environ`, `sudo ls`, `echo $GEMINI_API_KEY`…); timeout mặc định của bash |
| `harness-e2e-new.png` | 16/16 PASS: extension nạp không lỗi (stderr trống, tool `subagent` có trong request), bash hết giờ theo `TQT_BASH_TIMEOUT_S`, subagent hết giờ thì `failed`, output parallel ≤ 50 KB, chain `{previous}` 200 KB không còn `E2BIG`, `stopReason: length` thì `failed`, cwd sai thì báo lỗi |
| `harness-e2e-old.png` | Cùng test e2e với harness ở `HEAD`: 7/8 FAIL (có cả `E2BIG: argument list too long` và parallel trả 205 KB cho model) |
| `harness-events-size.png` | 4 scout song song (provider giả): `events.jsonl` 24,5 MB → 0,45 MB, update lớn nhất 728 KB → 10 KB. Lần chạy thật với 2 scout trên `bigrepo`: 408 KB (`00d5c5194c28`) → 204 KB (`18e4587dc738`), update subagent 25 → 11, `status: done`, `subagents: 2` |

Chạy lại:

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
