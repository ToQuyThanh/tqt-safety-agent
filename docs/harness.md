# Cấu hình harness (pi): context, skill, extension, prompt

Thư mục `harness/` chứa toàn bộ cấu hình của pi chạy trong sandbox. Lúc bắt đầu mỗi task, orchestrator đẩy nó vào `/sandbox/.pi/agent` (là `PI_CODING_AGENT_DIR`). Vì vậy **sửa file trong `harness/` thì task kế tiếp dùng ngay**, không cần build lại image.

```
harness/
├── _shared/                  # áp dụng cho MỌI profile (đẩy vào trước)
│   ├── settings.json         # model/thinking mặc định, retry 429, compaction, project trust
│   ├── models.json           # gemini-4-* cho provider google-vertex (mặc định) và google (AI Studio)
│   ├── AGENTS.md             # context chung: môi trường sandbox, luật an toàn
│   ├── extensions/guard.ts   # chặn lệnh nguy hiểm, chặn ghi ngoài workspace, che secret
│   ├── extensions/truncation.ts  # giải thích câu trả lời bị cắt (stopReason length) trong TUI
│   ├── extensions/subagent/  # tool `subagent` (single/parallel/chain), xem docs/subagents.md
│   ├── agents/               # scout (DeepSeek), planner, reviewer, worker, verifier
│   ├── skills/
│   │   ├── prompt-refiner/   # bước 1 mỗi task: viết lại prompt cho rõ, đủ
│   │   ├── autorun-preflight/ # bước 2: chốt phạm vi, tiêu chí xong, giới hạn
│   │   ├── run-tests/        # phát hiện và chạy test/lint
│   │   ├── verify/           # tự kiểm tra trước khi báo xong (test gọn / screenshot UI)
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

## Kết quả đã verify (issue #15)

Profile mặc định yêu cầu agent tóm tắt ngắn gọn (làm gì, kết quả, còn vấn đề gì; không dump log) và
tự kiểm tra trước khi báo xong bằng skill `verify`:

- Task code: vài case trọng tâm (bình thường, biên, lỗi), không viết suite dài.
- Task UI/thiết kế: chụp screenshot rồi đối chiếu từng yêu cầu.
- Kiểm tra chạy nền bằng agent `verifier` qua tool `subagent` (chế độ parallel); agent chính chỉ nhận kết luận
  PASS/FAIL. Skill giới hạn 3 task mỗi lần gọi; extension tự chạy 2 cùng lúc, tối đa 8 task (giảm 429).
- Phần `Verification` của báo cáo cuối ghi rõ đã verify bằng gì và pass/fail.

**Screenshot:** image sandbox hiện **chưa có** headless browser (`sandbox-image/Dockerfile` chỉ có node, python, git...).
Policy `offline` không cho tải về lúc chạy nên skill không tự cài. Khi không có, skill kiểm tra cấu trúc HTML/CSS và
ghi `Not verified: no screenshot tool in sandbox`. `TODO(verify)`: thêm chromium vào image lúc build (không cần egress
lúc chạy) sau khi chọn và pin được phiên bản.

## Hỏi trước khi chạy, không hỏi trong lúc chạy (preflight)

Mọi task bắt đầu bằng 2 skill, theo thứ tự ghi trong `_shared/AGENTS.md`:

1. `prompt-refiner`: viết lại yêu cầu cho rõ và đủ (mục tiêu, bối cảnh, kết quả cần có, ràng buộc,
   tiêu chí xong, giả định), lưu ở `artifacts/notes/refined-prompt.md`.
2. `autorun-preflight`: chốt phạm vi, những gì không đụng tới, tiêu chí xong và giới hạn (số vòng sửa,
   hành động phá huỷ...), lưu ở `artifacts/notes/preflight.md`.

`./agent run` chạy trên terminal sẽ hỏi **trước khi** chạy:

1. Một lượt sandbox ngắn (mất vài giây, một lần gọi model; chỉ thấy tên file của workspace, không thấy
   nội dung) chạy 2 skill ở chế độ preflight và trả về prompt đã refine, phạm vi, tiêu chí xong, giới hạn
   và tối đa 3 câu hỏi, mỗi câu có sẵn đáp án mặc định.
2. Bạn trả lời từng câu (Enter = dùng đáp án mặc định), rồi chọn `Y` (chạy), `n` (huỷ, không chạy gì,
   exit 130) hoặc `e` (thêm ghi chú cho agent).
3. Prompt của task là bản đã refine cộng với mục `## Preflight (confirmed by the user before the run)`
   (yêu cầu gốc, phạm vi, tiêu chí, câu trả lời). Từ đây task chạy không hỏi gì nữa. Câu hỏi và câu trả
   lời được lưu ở `results/tasks/<id>/preflight/preflight.json`.

Không hỏi khi: có `--yes`/`-y`, `AGENT_PREFLIGHT=0`, stdin/stdout không phải terminal (script, pipe,
CI), hoặc gọi qua HTTP API. Khi đó agent tự viết contract với phạm vi hẹp nhất hợp lý và ghi giả định vào
báo cáo cuối. Nếu lượt preflight lỗi (model lỗi, JSON hỏng, quá `PREFLIGHT_TIMEOUT_SECONDS`, mặc định 300),
CLI hỏi có chạy với prompt gốc không. `agent chat` không có lượt này: agent hỏi thẳng trong chat nếu cần.
Profile `review` bỏ qua cả 2 skill.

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

- Chặn lệnh bash: `rm -rf /`, `~`, `/sandbox`; `printenv`/`env`/`export -p`; `echo $..._KEY`/`_TOKEN`/...; đọc `/proc/*/environ`; `nc`/`ncat`/`socat`/`telnet`; `curl … | sh`; `sudo`/`su`.
  Luật chỉ khớp ở **đầu một lệnh** (đầu chuỗi, sau `;`, `&&`, `||`, `|`, `$(`, backtick, xuống dòng,
  có thể kèm `VAR=…`, `exec`/`nohup`/`xargs`… và đường dẫn như `/usr/bin/`). Nhờ vậy các lệnh như
  `cp .env.example .env`, `cd env`, `ls *.nc`, `wget -nc`, `echo $TOKENIZER` không bị chặn nhầm.
- **Timeout mặc định cho bash:** lệnh bash nào model không đặt `timeout` thì guard đặt `timeout = 600` giây
  (pi cho phép sửa `event.input` trong `tool_call`, xem `docs/extensions.md` của pi, mục `tool_call`).
  Đổi bằng env `TQT_BASH_TIMEOUT_S` (`0` = tắt). Subagent cũng nạp guard nên cũng có timeout này.
- Chặn `write`/`edit` ra ngoài `/sandbox/work`, `/sandbox/artifacts` (working files để review) và `/tmp`.
- Che (`[REDACTED]`) các chuỗi trông giống API key, token, placeholder của OpenShell trong output của tool.

Thêm luật mới: thêm một dòng vào `BLOCKED_BASH` (dùng `cmd(...)` để neo ở đầu lệnh) hoặc `SECRET_PATTERNS`,
rồi thêm ca chặn/không chặn vào bảng trong `tests/harness/guard.test.mjs`. Một extension mới chỉ cần export default
`function (pi) { pi.on("tool_call", ...) }`. Xem [docs extension của pi](https://pi.dev/docs/extensions).

## Test harness (offline)

```bash
tests/harness/run.sh
```

- `guard.test.mjs`: bảng lệnh được phép / bị chặn, timeout mặc định, quyền ghi.
- `subagent-helpers.test.mjs`: hàm thuần của extension subagent (throttle, slim transcript, cwd, stderr).
- `harness-e2e.test.mjs`: nạp **harness thật** vào `pi` cài trên máy (cùng version với image) và chạy với
  một provider giả (`fake-llm.mjs`, OpenAI-compatible, trả lời theo kịch bản). Kiểm tra extension nạp
  không lỗi, timeout bash/subagent, giới hạn output parallel/chain, `stopReason: length`, cwd sai.
  Bỏ qua nếu không có `pi`.
- `measure-events.mjs`: đo kích thước `events.jsonl` của một lần chạy 4 scout song song.
  `TQT_HARNESS_DIR=<thư mục harness khác>` để so với bản cũ (ví dụ `git archive HEAD harness`).

## Thiết lập đáng chỉnh trong `_shared/settings.json`

| Field | Hiện tại | Ghi chú |
|---|---|---|
| `modelThinkingLevels` | hydrogen=medium, argon=medium, carbon=high, deepseek-flash=low | Mức thinking theo model (Hydrogen = medium, issue #13). Profile `review` / `security-review` giữ `thinking: high` có chủ ý: re-validate cần suy luận sâu hơn task thường |
| `hideThinkingBlock` | `true` | Chỉ ẩn khối thinking trong transcript của TUI (`./agent chat`). **Không giảm token**: model vẫn thinking và tính phí như cũ; chỉ hạ level mới giảm. Không ảnh hưởng `--mode json`: `events.jsonl` vẫn chứa khối thinking thô, còn `summary` trong `status.json` chỉ lấy block `text` nên không có thinking |
| `retry.*` | agent retry 6 lần, backoff từ 4s tới 60s; `provider.maxRetries: 0` | Xử lý lỗi 429. Theo `docs/settings.md` của pi 1.5.2 (mục Retry): *"Keep `retry.provider.maxRetries` at `0` unless provider-level retries are required. Provider retries can delay Pi from handling quota and usage-limit errors itself."* Trước đây 3 lần provider retry lồng trong 4 lần agent retry làm 429 kéo dài |
| `compaction.*` | bật | Tóm tắt context khi gần đầy |
| `defaultProjectTrust` | `never` | Không nạp `.pi/` từ code được upload |

- **Không đặt `enabledModels`.** Field này chỉ dùng cho chọn model lúc khởi động và Ctrl+P cycling
  (`docs/settings.md`: *"Model patterns used for startup selection and model cycling"*). Orchestrator luôn
  truyền `--model`, còn pattern của provider chưa có key làm pi in `Warning: No models match pattern ...`
  ra stderr ở mọi lần chạy. Trong `./agent chat` vẫn đổi model bằng `/model`.

### Giới hạn context/output của Gemini 4

Context window của mọi model đang dùng là ~1M token (`pi --list-models` với `models.json` của repo):

| Model | Context | Max output | Nguồn |
|---|---|---|---|
| `gemini-4-hydrogen`, `gemini-4-carbon` | 1.0M | 65.5K | `"contextWindow": 1048576`, `"maxTokens": 65536` trong `models.json` (cả `google-vertex` và `google`) |
| `gemini-4-argon` | 1.0M | 65.5K (Vertex) / 32.8K (AI Studio) | catalog có sẵn của pi 1.5.2 |
| `deepseek-flash`, `deepseek-v4-pro` | 1M | 384K | catalog có sẵn của pi 1.5.2 |

Hydrogen/Carbon là model khai báo thêm trong `models.json`, nên khi thiếu `contextWindow` pi lấy mặc định `128000`
(`docs/models-configuration.md`). Con số 1M lấy theo người vận hành và khớp với Argon trong catalog; metadata
API của Vertex không dùng được với API key (`401 API keys are not supported by this API`).

**Giới hạn output (`maxTokens`).** Trước đây Hydrogen/Carbon dùng mặc định `16384` của pi. Thinking của Gemini 4
tính chung vào budget output, nên prompt dài có thể hết budget ngay trong phần thinking: chat chỉ hiện
`Response was truncated before completion.` và lượt "continue" lại thinking từ đầu (issue #10). Vertex nhận
`maxOutputTokens` tới `1048576` và từ chối `1048577` (đã thử ngày 2026-11-17 với Hydrogen; Carbon báo cùng mức
tối đa). Repo đặt `65536`, bằng giá trị của Argon trong catalog pi: đủ chỗ cho thinking cộng câu trả lời mà vẫn
chặn được một lượt chạy lan man. pi tự kẹp `maxTokens` theo phần context còn trống (`clampMaxTokensToContext`),
nên giá trị này không làm hỏng request khi input lớn.

**Thinking không giới hạn được bằng token.** pi điều khiển Gemini 4 bằng `thinkingLevel` (`LOW`/`MEDIUM`/`HIGH`),
không bằng budget, nên `thinkingBudgets` trong `settings.json` không có tác dụng với các model này. Muốn thinking
ngắn hơn thì hạ level: `--thinking low` / `minimal`, hoặc `/thinking` trong chat.

**Khi vẫn bị cắt.** Extension `extensions/truncation.ts` hiện cảnh báo trong TUI kèm số token output đã dùng và
gợi ý (hạ thinking, chia nhỏ yêu cầu, đổi model). Task `run` báo `status: failed` với lỗi
`output truncated (stopReason length): ...` và gợi ý tương tự; extension subagent coi trường hợp này là `failed`.

Compaction chạy khi context gần `contextWindow - compaction.reserveTokens`. Với 1M thì phiên dài giữ được nhiều
lịch sử hơn, nhưng mỗi request cũng gửi nhiều token input hơn trước khi compaction kích hoạt.

### Prompt caching

Caching đã bật mặc định và không cần cấu hình thêm:

- **Gemini (Vertex / AI Studio):** dùng implicit caching phía Google. pi 1.5.2 không tạo `cachedContents` tường
  minh; token cache trúng được báo trong `usage.cacheRead` (`cachedContentTokenCount`) và không bị tính là input.
- **DeepSeek:** cache theo prefix tự động phía DeepSeek; pi đọc cache hit từ usage.
- `PI_CACHE_RETENTION=long` chỉ có tác dụng với Anthropic/OpenAI, nên không đặt.
- `cacheWarming` chỉ chạy khi model khai báo `promptCache` (thời gian sống của cache). Google không công bố con số
  này cho implicit caching, và warming tốn thêm request, nên repo không khai báo.

Cache chỉ trúng khi phần đầu prompt giữ nguyên (system prompt, tools, lịch sử cũ), nên turn đầu của một phiên
luôn trượt. Số liệu từ các task trong `results/` (ngày 2026-11-17): Vertex Hydrogen có ~51% token input đọc từ
cache, DeepSeek Flash ~72%.
