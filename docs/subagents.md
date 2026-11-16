# Subagent, DeepSeek và review lại task

pi không có sẵn tính năng "team". Repo dùng extension **subagent**, lấy từ ví dụ đi kèm pi 1.5.2
(`examples/extensions/subagent`) và sửa lại cho sandbox. Extension nằm ở
`harness/_shared/extensions/subagent/`, có trong mọi profile.

## Cách hoạt động

Agent chính có thêm tool `subagent`. Mỗi lần gọi tool, extension chạy một tiến trình `pi`
riêng trong **cùng sandbox**: cùng workspace, cùng policy, context trống. Có 3 chế độ:

| Chế độ | Tham số | Ghi chú |
|---|---|---|
| Single | `{ agent, task }` | Một agent, một việc |
| Parallel | `{ tasks: [...] }` | Tối đa 8 task, chạy cùng lúc 4 |
| Chain | `{ chain: [...] }` | Chạy tuần tự; `{previous}` là output của bước trước |

Agent có sẵn, nằm trong `harness/_shared/agents/`:

| Agent | Model | Tool | Dùng khi |
|---|---|---|---|
| `scout` | `deepseek/deepseek-flash` (context 1M) | read, grep, find, ls, bash | Quét/đọc nhiều file, map codebase lớn |
| `planner` | model của task (hydrogen) | read, grep, find, ls | Lập kế hoạch từ kết quả của scout |
| `reviewer` | model của task | read, grep, find, ls, bash | Review thay đổi (chỉ đọc) |
| `worker` | model của task | tất cả | Làm một phần việc đã được mô tả rõ |

Prompt template cho workflow: `/implement <việc>` (scout → planner → worker),
`/scout-and-plan <việc>`, `/implement-and-review <việc>`.

```bash
./agent run "/implement thêm cache cho session store" --workspace ~/code/app
./agent run "Dùng 3 scout song song cho src/, lib/, tests/ để tìm mọi chỗ gọi X, rồi sửa" --workspace ~/code/app
```

Khác với bản ví dụ gốc của pi:

- **Chỉ dùng agent của harness.** `agentScope` luôn là `user`. `.pi/agents/` trong workspace là code
  người dùng upload lên, không đáng tin, và ở `--mode json` cũng không có UI để hỏi xác nhận.
- **Không lồng nhau:** subagent không gọi được subagent (`TQT_SUBAGENT_DEPTH`).
- **Mỗi lần chạy subagent đều được ghi lại** vào `/sandbox/artifacts/subagents/` (xem bên dưới).

## DeepSeek

- Key: `DEEPSEEK_API_KEY` trong `.env` (chỉ service orchestrator/gateway thấy). Provider profile:
  `providers/deepseek.yaml`. Sandbox chỉ nhận placeholder; proxy của gateway thay bằng
  `Authorization: Bearer <key>` khi request đi tới `api.deepseek.com`.
- Egress: mọi policy có rule `deepseek_api` (`api.deepseek.com:443`, chỉ cho binary `node`).
- Mọi provider có key đều được gắn vào sandbox. Nhờ vậy agent chính chạy Gemini nhưng scout vẫn
  gọi được DeepSeek.
- **Chưa có key:** orchestrator bỏ dòng `model:` của `scout` khi đẩy harness vào sandbox, và scout
  dùng model của task (log: `agent scout: provider deepseek has no key, inherits the task model`).
- Có thể dùng DeepSeek làm model chính: `--provider deepseek [--model deepseek-flash|deepseek-v4-pro]`.
  Model mặc định của các task khác vẫn là `gemini-4-hydrogen`.
- Đổi model cho scout: sửa `model:` trong `harness/_shared/agents/scout.md`. Đổi mức thinking:
  `modelThinkingLevels` trong `harness/_shared/settings.json`.

## Working files và review lại

Mỗi task lưu lại:

```
results/tasks/<id>/
├── prompt.txt        prompt đầy đủ (status.json chỉ giữ 500 ký tự đầu)
├── changes.txt       A/M/D <TAB> đường dẫn
├── changes.patch     unified diff input/ → work/ (file nhị phân hoặc > 2 MB chỉ được liệt kê)
├── artifacts/        = /sandbox/artifacts: KHÔNG được sync về --workspace
│   ├── notes/, logs/ kế hoạch, output lệnh kiểm tra do agent ghi (skill task-report yêu cầu)
│   └── subagents/    mỗi lần chạy subagent: <ts>-<agent>.md (task + output),
│                     .json (transcript đầy đủ, usage, stderr), index.jsonl (danh sách)
├── session/          session JSONL của pi (cả run và chat)
└── events.jsonl      event stream của agent chính
```

```bash
./agent artifacts <id>          # liệt kê notes / log / subagent run
./agent review <id>             # tạo task mới kiểm tra lại task <id>
./agent review <id> --policy python   # khi cần cài dependency để chạy lại test
```

`review` chạy profile `harness/review/` trong một sandbox mới:

- Workspace là `work/` của task cũ.
- Thư mục `/sandbox/review/` (chỉ để đọc) chứa: `prompt.txt`, `summary.md`, `changes.txt`,
  `changes.patch`, `artifacts/`, `transcript.jsonl`.

Reviewer đối chiếu từng yêu cầu và từng claim với diff, **tự chạy lại** các lệnh kiểm tra, rồi
ghi `artifacts/REVIEW.md`. Dòng đầu của file là `Verdict: PASS | PARTIAL | FAIL`, được đọc vào
`status.json` (`verdict`, `review_of`). Task cũ thì có thêm danh sách `reviews`.
`./agent review` trả exit code 0 khi verdict là `PASS`, ngược lại trả 1.

HTTP: `POST /tasks/<id>/review` (body tuỳ chọn: `policy`, `provider`, `model`, `thinking`),
`GET /tasks/<id>/patch`, `GET /tasks/<id>/artifacts.tar.gz`.
