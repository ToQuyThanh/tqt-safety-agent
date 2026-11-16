# Cấu hình harness (pi): context, skill, extension, prompt

Thư mục `harness/` chứa toàn bộ cấu hình của pi chạy trong sandbox. Lúc bắt đầu mỗi task, orchestrator đẩy nó vào `/sandbox/.pi/agent` (là `PI_CODING_AGENT_DIR`). Vì vậy **sửa file trong `harness/` thì task kế tiếp dùng ngay**, không cần build lại image.

```
harness/
├── _shared/                  # áp dụng cho MỌI profile (đẩy vào trước)
│   ├── settings.json         # model/thinking mặc định, retry 429, compaction, project trust
│   ├── models.json           # gemini-4-* cho provider google-vertex (mặc định) và google (AI Studio)
│   ├── AGENTS.md             # context chung: môi trường sandbox, luật an toàn
│   ├── extensions/guard.ts   # chặn lệnh nguy hiểm, chặn ghi ngoài workspace, che secret
│   ├── extensions/subagent/  # tool `subagent` (single/parallel/chain), xem docs/subagents.md
│   ├── agents/               # scout (DeepSeek), planner, reviewer, worker
│   ├── skills/
│   │   ├── run-tests/        # phát hiện và chạy test/lint
│   │   └── task-report/      # format báo cáo cuối task
│   └── prompts/              # /fix-tests, /implement, /scout-and-plan, /implement-and-review
├── default/                  # profile mặc định
│   ├── profile.json          # policy mặc định của profile (KHÔNG đẩy vào sandbox)
│   └── APPEND_SYSTEM.md      # vai trò của agent
├── security-review/
│   ├── profile.json          # policy offline, thinking high
│   ├── APPEND_SYSTEM.md      # vai trò reviewer, chỉ ghi SECURITY_REPORT.md
│   └── skills/secure-code-review/SKILL.md
└── review/                   # dùng bởi `./agent review <id>`: kiểm tra lại task, ghi REVIEW.md + verdict
```

Trước khi đẩy vào sandbox, orchestrator gộp `_shared/` với profile thành một bản trong thư mục tạm, rồi sửa:
`baseUrl` của Vertex (khi có `GOOGLE_CLOUD_PROJECT`), và bỏ dòng `model:` của agent nào dùng provider chưa có key.

**Overlay:** `_shared/` được đẩy vào trước, sau đó đến `<profile>/`. File trùng tên thì file của profile **thay thế** file trong `_shared/`; các file còn lại được gộp chung.
Ví dụ: muốn một profile có `settings.json` riêng thì phải sao chép đủ nội dung của `_shared/settings.json` sang rồi sửa.

## Pi đọc gì và ở đâu

| File | Tác dụng |
|---|---|
| `AGENTS.md` | Context, luôn được nạp vào prompt. Pi còn nạp thêm `AGENTS.md`/`CLAUDE.md` nằm trong workspace (của project được upload) |
| `APPEND_SYSTEM.md` | Thêm vào cuối system prompt mặc định của pi. Dùng cho vai trò của từng profile |
| `SYSTEM.md` | **Thay thế toàn bộ** system prompt của pi. Chỉ dùng khi thật sự cần |
| `settings.json` | Thiết lập của pi ([danh sách field](https://pi.dev/docs/settings)) |
| `models.json` | Model và provider tuỳ chỉnh |
| `skills/<tên>/SKILL.md` | Skill. Chỉ tên và mô tả nằm trong prompt; nội dung được nạp khi cần |
| `extensions/*.ts` | Extension TypeScript, nạp bằng jiti, không cần build |
| `prompts/<tên>.md` | Prompt template, gọi bằng `/<tên>` ở đầu prompt |

`settings.json` đặt `"defaultProjectTrust": "never"`. Nhờ vậy `.pi/` trong project được upload (có thể chứa extension, tức là code chạy được) **không được nạp**, nhưng `AGENTS.md` của project vẫn được đọc như context.

## Tạo profile mới

```bash
mkdir -p harness/data-analyst/skills/csv-report
cat > harness/data-analyst/profile.json <<'EOF'
{ "description": "Phân tích CSV/Excel, xuất báo cáo markdown + biểu đồ.", "policy": "python" }
EOF
cat > harness/data-analyst/APPEND_SYSTEM.md <<'EOF'
You are a data analyst. Load data with pandas, check data quality first,
and write REPORT.md plus PNG charts into the workspace.
EOF
```

Dùng profile:

```bash
./agent run "Phân tích doanh thu theo tháng" --profile data-analyst --input ./sales.csv
./agent config        # xem danh sách profile/policy/model
```

Các field của `profile.json` đều tuỳ chọn: `description`, `policy`, `model`, `thinking` (`off|minimal|low|medium|high`). Tham số truyền trong request luôn được ưu tiên hơn. Theo quy ước của repo, **không đặt `model`** trong profile, để mọi profile dùng chung `DEFAULT_MODEL` (Hydrogen).

## Viết skill

```markdown
---
name: csv-report
description: Build a markdown report with charts from CSV/Excel data. Use when analysing tabular data files.
---

# CSV report
1. Load with pandas; print shape, dtypes, null counts.
2. ...
```

- `description` quyết định lúc nào model dùng skill: ghi rõ skill **làm gì** và **khi nào dùng**.
- Script và tài liệu đi kèm đặt trong thư mục skill, tham chiếu bằng đường dẫn tương đối.
- Ép dùng một skill: bắt đầu prompt bằng `/skill:csv-report ...`.

## Extension `guard.ts`

Đây là lớp chặn **phụ**. Ranh giới bảo mật thật là OpenShell (Landlock, seccomp, network policy). Extension này dùng để fail sớm, trả lý do rõ ràng cho model và giữ secret khỏi transcript:

- Chặn lệnh bash: `rm -rf /`, `~`, `/sandbox`; `printenv`/`env`; đọc `/proc/*/environ`; `nc`/`socat`/`telnet`; `curl … | sh`; `sudo`.
- Chặn `write`/`edit` ra ngoài `/sandbox/work`, `/sandbox/artifacts` (working files để review) và `/tmp`.
- Che (`[REDACTED]`) các chuỗi trông giống API key, token, placeholder của OpenShell trong output của tool.

Thêm luật mới: sửa `BLOCKED_BASH` hoặc `SECRET_PATTERNS`. Một extension mới chỉ cần export default `function (pi) { pi.on("tool_call", ...) }`. Xem [docs extension của pi](https://pi.dev/docs/extensions).

## Thiết lập đáng chỉnh trong `_shared/settings.json`

| Field | Hiện tại | Ghi chú |
|---|---|---|
| `modelThinkingLevels` | hydrogen=low, argon=medium, carbon=high, deepseek-flash=low | Mức thinking theo model |
| `retry.*` | 4 lần, backoff từ 3s tới 60s | Xử lý lỗi 429 của free tier AI Studio |
| `compaction.*` | bật | Tóm tắt context khi gần đầy |
| `defaultProjectTrust` | `never` | Không nạp `.pi/` từ code được upload |
