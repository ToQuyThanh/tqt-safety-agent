# Đưa file vào và lấy kết quả ra

Mỗi task có một workspace riêng là `/sandbox/work` bên trong sandbox. Mọi thứ bạn đưa vào đều nằm ở đó. `results/tasks/<id>/work/` luôn được giữ **giống hệt** `/sandbox/work`: với `run` là lúc task kết thúc, với `chat` là liên tục mỗi vài giây. Khi xong, thay đổi được đồng bộ ngược về thư mục `--workspace` của bạn, rồi sandbox bị xoá.

```
--workspace DIR ──(tar stream)──► results/tasks/<id>/input/ ──(tar)──► /sandbox/work (+ git baseline)
      ▲                                                                   │ agent làm việc
      │ sync 3 chiều (base = input/)                                      │ mirror tăng dần (chat: mỗi 5s)
      └──────────────────── results/tasks/<id>/work/ ◄────────────────────┘
```

Wrapper stream tar thẳng vào `input/` (`orchestrator stage`), không còn file `results/.incoming/<id>.tar` hay thư mục `uploads/` trung gian cho CLI. Chiều kéo về là **tăng dần**: sandbox giữ danh sách file theo từng generation, chỉ file đổi (ctime mới hơn) hoặc mới thêm mới được truyền; các file còn lại trong `work/` là hard link tới bản trước (và tới `input/` nếu chưa đổi), nên mỗi lần mirror chỉ tốn đúng phần thay đổi.

**Git baseline.** Nếu workspace chưa có `.git`, orchestrator chạy `git init` trong sandbox và tạo commit đầu "workspace snapshot (before task)" chứa đúng những gì bạn đã upload, để agent (và subagent `reviewer`) dùng `git status` / `git diff`. `.git` (ở mọi độ sâu) không bao giờ được kéo về `work/`, không xuất hiện trong `changes.txt` và không bao giờ được sync vào `--workspace`.

## 1. CLI (`./agent`), chạy trên máy đặt stack

| Cờ | Ý nghĩa | Vị trí trong sandbox |
|---|---|---|
| `--workspace DIR` | Nội dung của DIR trở thành workspace (dùng cho project) | `/sandbox/work/*` |
| `--input PATH` | Thêm một file hoặc thư mục, dùng lặp lại được. **Không** được đồng bộ ngược | `/sandbox/work/<tên>` |
| `--no-sync` | Không ghi thay đổi ngược về `--workspace` (chỉ xem trong `results/`) | |
| `--repo URL` | Orchestrator `git clone --depth 1` (chỉ `https://`) | `/sandbox/work/repo` |

```bash
# Làm việc trên một project
./agent run "Chạy test và sửa lỗi" --workspace ~/code/myapp --policy python

# Thêm vài file dữ liệu
./agent run "Tóm tắt báo cáo và tính trung bình cột score" \
  --input ~/Downloads/report.pdf --input ./scores.csv

# Kết hợp được: project + file bổ sung
./agent run "Áp dụng spec mới" --workspace ./myapp --input ./spec-v2.md
```

- Khi đóng gói, wrapper **bỏ qua** `.git`, `node_modules`, `.venv` và `__pycache__`.
- Nếu `--workspace` nằm trong một git repo, wrapper chỉ gửi các file git không ignore (tracked và untracked,
  theo `git ls-files -co --exclude-standard`). Thư mục build hay cache trong `.gitignore` không được gửi
  và cũng không bị sync đè. Muốn gửi toàn bộ: `--all-files`.
- Giới hạn dung lượng mặc định là 4096 MB (`MAX_UPLOAD_MB` trong `.env`). Đây chỉ là giới hạn để bảo vệ ổ đĩa.

### Codebase lớn

`openshell sandbox exec` (0.1.8) từ chối stdin lớn hơn 4 MiB. `sandbox upload` thì cần `ssh` và một user
trong `/etc/passwd` cho uid của orchestrator. Vì vậy orchestrator nén workspace (`tar | gzip -1`),
chia thành từng khúc 3 MiB, nối lại trong sandbox rồi mới giải nén. Kích thước workspace không còn bị giới hạn,
đã test với khoảng 44 MB (38 MiB sau nén, 13 khúc). Chiều kéo về (stdout) không bị giới hạn.

- `input/`, `work/` và các snapshot live dùng hard link nên không tốn thêm dung lượng đĩa.
- Bước so sánh bỏ qua việc tính hash cho file giữ nguyên kích thước và mtime (tar giữ mtime khi đẩy vào và kéo về).
- `chat` tự giãn chu kỳ mirror: thời gian kéo workspace về chiếm tối đa khoảng 1/4 thời gian.
- Với codebase lớn, nên để agent giao việc quét file cho các subagent `scout` chạy song song,
  xem [subagents.md](subagents.md).
- File tar được giải nén bằng `tarfile` với `filter="data"`. Các entry có đường dẫn tuyệt đối, `..`, link trỏ ra ngoài hoặc device file đều bị từ chối.

Kết quả nằm ở:

```
results/tasks/<id>/
├── status.json     trạng thái (+ tiến độ live: state, progress), model/policy/profile, summary, usage (token, cost)
├── events.jsonl    toàn bộ event của pi (tool call, message…) để audit
├── stderr.log      stderr của pi + cảnh báo của tar khi kéo kết quả về (file không đọc được bị bỏ qua)
├── input/          workspace TRƯỚC khi agent chạy (base để so sánh / merge)
├── work/           workspace SAU khi chạy = bản mirror của /sandbox/work  ← kết quả
├── changes.txt     danh sách thay đổi: A (thêm) / M (sửa) / D (xoá) <TAB> đường dẫn (xem quy ước bên dưới)
├── changes.patch   unified diff của các thay đổi (để review)
├── prompt.txt      prompt đầy đủ
├── artifacts/      working files: notes/, logs/, subagents/ (KHÔNG sync về --workspace)
└── session/        session JSONL của pi
```

Xem agent đã đổi gì: `cat results/tasks/<id>/changes.patch`. Kiểm tra lại kết quả bằng
`./agent review <id>`, xem [subagents.md](subagents.md#working-files-và-review-lại).

### Theo dõi tiến độ

Trong lúc `pi --mode json` chạy, orchestrator đọc event stream (`events.jsonl`) khoảng mỗi giây
(`PROGRESS_POLL_SECONDS`) và ghi vào `status.json`:

- `state`: `queued` / `running` / `retrying` (pi đang tự retry lỗi LLM, vd. 429) / `done` / `failed` / `error`.
  `status` giữ nguyên các giá trị cũ (`queued/running/done/failed/error`; lúc retry vẫn là `running`), nên
  client cũ đang poll `status` không bị ảnh hưởng.
- `progress`: `step` (bước hiện tại, vd. `turn 3: running bash`, `retrying (1/3) in 2s: 429 ...`,
  `saving workspace and session`), `tools_running`, `turns`, `tool_calls`, `tool_errors`, `retries`,
  `retry` (lần thử, độ trễ, lỗi), `tokens` (`input`/`output`/`total`/`cost`), `elapsed_s`, `settled`
  và `line` (một dòng tóm tắt cho CLI).

Pi kết thúc thật sự ở event `agent_settled`; `agent_end` chỉ đóng một lượt chạy (sau đó pi có thể còn retry).

`./agent run` in một dòng tiến độ ra stderr mỗi khi bước thay đổi (và mỗi 30 s), JSON kết quả cuối vẫn ra stdout:

```
[00:03] running  preparing sandbox
[00:09] running  turn 1: running write | turns 1, tool calls 1, tokens 2.1k in / 85 out
[00:14] retrying retrying (1/3) in 2s: 429 RESOURCE_EXHAUSTED ... | turns 2, tool calls 2, ...
```

Theo dõi một task đang chạy từ terminal khác: `./agent status <id> --follow` (in tiến độ tới khi xong,
rồi `status: <state>`). `./agent status <id>` không có `--follow` vẫn in nguyên `status.json`.
`AGENT_PROGRESS=0` tắt dòng tiến độ của `run`; `AGENT_PROGRESS_INTERVAL` (giây, mặc định 1) và
`AGENT_PROGRESS_HEARTBEAT` (mặc định 30) chỉnh tần suất. `agent.bat` có cùng hành vi (cùng một CLI Go).

### Đồng bộ ngược về `--workspace`

Khi `run` hoặc `chat` kết thúc, wrapper áp các thay đổi trong `changes.txt` vào thư mục `--workspace`. Cách làm là merge 3 chiều, lấy `input/` làm bản gốc:

| Agent | Bạn (trong lúc agent chạy) | Kết quả trong `--workspace` |
|---|---|---|
| Thêm / sửa file | Không đụng vào | Ghi bản của agent |
| Xoá file | Không đụng vào | Xoá. Thư mục agent đã xoá hẳn, nếu trống ở máy bạn, cũng bị xoá |
| Thêm / sửa file | Cũng sửa file đó | **Giữ bản của bạn**; bản của agent lưu thành `<file>.agent-<id>` |
| Sửa file | Đã xoá file đó | **Không tạo lại**; bản của agent lưu thành `<file>.agent-<id>` |
| Xoá file | Đã sửa file đó | Giữ file, báo lại |
| Đổi thư mục `a/` thành file `a` (hoặc ngược lại) | Không đụng vào `a` | Thay đúng kiểu mới |
| Đổi thư mục `a/` thành file `a` | Có thêm/sửa file trong `a/` | Giữ `a/` của bạn; file của agent lưu thành `a.agent-<id>` |

- Các thư mục không được upload (`.git`, `node_modules`, `.venv`, `__pycache__`) không bao giờ bị động tới.
- File đưa vào bằng `--input` không được chép ngược vào workspace. Vì vậy tên của `--input` **không được trùng**
  với một mục ở cấp cao nhất của `--workspace` (và hai `--input` không được trùng tên). Nếu trùng, wrapper dừng
  ngay trước khi upload và báo lỗi, vì nếu chạy tiếp thì thay đổi của agent trên mục đó sẽ bị bỏ qua.
- Các bản `<file>.agent-<id>` (`<id>` gồm 12 ký tự hex) **không được upload** ở lần chạy sau. Hãy tự xem rồi xoá chúng.
- Áp lại bằng tay, hoặc áp vào một thư mục khác: `./agent sync <task-id> <dir>` (Windows: `.\agent.bat sync <task-id> <dir>`).
  Biến môi trường `AGENT_RESULTS_DIR` đổi thư mục `results` mà lệnh `sync` đọc (dùng cho test).
- Trong lúc `chat`, `results/tasks/<id>/work/` và `session/` được cập nhật mỗi `CHAT_SYNC_SECONDS` giây (mặc định 5, đặt `0` để chỉ cập nhật khi thoát). Với `--workspace`, thay đổi cũng được áp vào thư mục của bạn trong lúc chat, xem mục dưới.

### Live sync trong lúc chat

Với `./agent chat --workspace DIR` (không có `--no-sync`), sau mỗi lần mirror orchestrator ghi một snapshot `results/tasks/<id>/live/<seq>/` (hard link, `000000` là `input/`) cùng `live/<seq>.changes` (định dạng như `changes.txt`). Một vòng lặp nền của wrapper, cứ ~2 giây, áp từng snapshot theo thứ tự vào `DIR` bằng cùng quy tắc merge 3 chiều ở trên (base = snapshot trước), rồi xoá snapshot đã áp. Vòng lặp **không ghi ra terminal**; log nằm ở `results/tasks/<id>/live-sync.log`. Xung đột vẫn tạo `<file>.agent-<id>`.

#### Chiều ngược lại: sửa của bạn → agent

Trong lúc chat, file bạn sửa trong `DIR` (sửa tay, editor, `git pull`, thêm/xoá file) cũng được gửi lên `/sandbox/work`. Mỗi vòng (~2 giây), cùng vòng lặp nền đó:

1. Tìm các file thường có mtime mới hơn vòng trước và khác snapshot vừa áp, cùng các file của snapshot đã có trong `DIR` ở vòng trước nhưng nay đã bị xoá.
2. Lọc giống bước upload: bỏ `.git`, `node_modules`, `.venv`, `__pycache__`, `.pytest_cache`, `<file>.agent-<id>` và tên `--input`. Với git repo thì chỉ giữ file git không ignore (trừ khi có `--all-files`). Symlink không được gửi.
3. Ghi một batch `results/tasks/<id>/push/<n>/` gồm `rows` (định dạng `changes.txt`), `new/` (bản của bạn) và `base/` (bản trong snapshot). Mỗi lúc chỉ có một batch đang chờ.

Ở lần mirror kế tiếp (mỗi `CHAT_SYNC_SECONDS` giây), orchestrator áp batch vào sandbox, kiểm tra 3 chiều ngay **bên trong sandbox**:

| Trạng thái file trong sandbox | Kết quả |
|---|---|
| vẫn giống `base` (hoặc giống lần bạn đẩy trước) | ghi bản của bạn / xoá theo bạn |
| đã giống bản của bạn | không làm gì |
| agent đã sửa từ sau `base` | **conflict**: không ghi đè gì; bản của bạn giữ nguyên trong `DIR`, bản của agent về sau qua live sync thành `<file>.agent-<id>` |
| là thư mục, symlink, hoặc có thư mục cha là symlink | conflict, không ghi |

Kết quả từng file nằm trong `push/<n>.result` và `live-sync.log` (`> path` = đã gửi, `! path` = conflict). Snapshot kế tiếp có kèm `live/<seq>.echo`: danh sách các dòng chỉ mang lại chính sửa đổi của bạn. Wrapper bỏ qua các dòng này, nên nếu bạn sửa tiếp file trước khi snapshot về thì bản mới hơn không bị ghi đè và không sinh conflict giả.

Giới hạn:

- File sửa mà vẫn giữ mtime cũ (ví dụ `cp -p`, `touch -r`) không được phát hiện.
- Sửa đổi trong khoảng ~`CHAT_SYNC_SECONDS` giây cuối trước khi thoát chat có thể chưa kịp lên sandbox. File của bạn vẫn giữ nguyên trong `DIR`; log ghi `push batch ... not answered`.
- `AGENT_LIVE_PUSH=0` tắt chiều này (chỉ còn agent → `DIR`).

Khi thoát chat, wrapper đợi vòng lặp áp nốt các snapshot còn lại (tối đa ~60 s, theo `live/DONE`), in một dòng tổng kết kèm đường dẫn log (có số sửa đổi của bạn đã gửi lên agent) rồi xoá `live/` và `push/`. Bước `sync_back` cuối chat không chạy nữa vì base đã đổi theo từng snapshot; mã thoát giữ nguyên (`0` / `3` / `4` / mã của task). `run` vẫn đồng bộ một lần khi kết thúc.

### Tiếp tục một chat (`--resume`)

```bash
./agent chat --resume <task-id>                    # dùng lại workspace.path đã ghi của task cũ
./agent chat --resume <task-id> --workspace DIR    # hoặc chỉ định thư mục khác
```

Mỗi chat/run có `--workspace` ghi đường dẫn tuyệt đối vào `results/tasks/<id>/workspace.path`. Khi `--resume X` không kèm `--workspace` và đường dẫn đó vẫn tồn tại, wrapper dùng lại nó (và in ra). Task `X` phải là chat/run đã có `session/`. Task mới được stage từ `--workspace` nếu có, nếu không thì từ `work/` của `X`; `session/` của `X` được đẩy vào sandbox và pi chạy với `--continue` (cwd vẫn là `/sandbox/work`). Profile, policy, provider, model, thinking mặc định lấy từ `status.json` của `X`, đặt cờ để ghi đè. `status.json` của task mới có `resumed_from: X`. Prompt đầu tiên là tùy chọn.

**An toàn.** Bước sync không tin `changes.txt` (file này sinh ra từ cây file do agent tạo). Mỗi dòng phải có dạng
`A|M|D<TAB>đường-dẫn`. Đường dẫn phải là đường dẫn tương đối kiểu posix, không có thành phần rỗng, `.` hay `..`,
và không chứa TAB, CR hay LF. Ngoài ra dòng phải khớp với cây file thật: `A`/`M` cần một file thường trong `work/`,
`M`/`D` cần file đó trong `input/`, còn `D` thì file không được còn trong `work/`. Dòng nào sai sẽ bị từ chối và tính là lỗi.
Wrapper không bao giờ ghi hay xoá ngoài `--workspace`, và không ghi xuyên qua symlink: nếu một thư mục cha trong
workspace là symlink thì dòng đó bị từ chối, còn nếu chính file đích là symlink thì xử lý như xung đột. Một bước lỗi
(ví dụ file chỉ đọc) không làm dừng cả quá trình. Wrapper luôn in dòng tổng kết `N applied, C conflicts, F failed`.

**Mã thoát** của `run`, `chat` và `sync`:

| Mã | Ý nghĩa |
|---|---|
| `0` | Task xong và sync sạch |
| khác 0 từ task (thường là `1`) | Task lỗi. Ưu tiên mã này dù sync ra sao |
| `2` | Sai cách dùng (ví dụ `--input` trùng tên) |
| `3` | Sync có xung đột: đã ghi các bản `<file>.agent-<id>` |
| `4` | Sync có lỗi: dòng `changes.txt` bị từ chối, copy/xoá thất bại, hoặc thiếu `changes.txt` |

Test của bước sync (không cần docker): `bash tests/test_sync.sh`.

## 2. HTTP API, dùng từ máy khác qua SSH tunnel / Tailscale

```bash
ssh -L 3000:127.0.0.1:3000 user@server     # mở trong cửa sổ riêng
API=localhost:3000
```

**Bước 1: upload** (nhận về `upload_id`):

```bash
# Cả thư mục: gửi một tar hoặc tar.gz
tar -czf - -C ~/code/myapp . | curl -X POST --data-binary @- $API/uploads
# → {"upload_id": "3f2a9c1b7d4e"}

# Một file đơn: gửi raw bytes kèm ?filename=
curl -X POST --data-binary @report.pdf "$API/uploads?filename=report.pdf"
```

**Bước 2: tạo task** gắn với upload đó:

```bash
curl -X POST $API/tasks -d '{
  "prompt": "Review bảo mật",
  "profile": "security-review",
  "upload_id": "3f2a9c1b7d4e"
}'
# → {"id": "b373cdc6e26a", "profile": "...", "policy": "...", "model": "gemini-4-hydrogen"}
```

**Bước 3: theo dõi và lấy kết quả**:

```bash
curl $API/tasks/b373cdc6e26a                       # status: queued/running/done/failed/error; state (+ retrying), progress
curl $API/tasks/b373cdc6e26a/events                # event JSONL của pi
curl $API/tasks/b373cdc6e26a/changes                # danh sách A/M/D
curl -o out.tar.gz $API/tasks/b373cdc6e26a/output.tar.gz && tar -xzf out.tar.gz   # = work/
```

Mỗi upload có thể dùng cho nhiều task. Mỗi task nhận một bản sao riêng của upload.
Symlink trỏ ra ngoài upload (đường dẫn tuyệt đối hoặc `..`) bị bỏ qua và liệt kê trong `warnings`
của response; file thường có đường dẫn `..` vẫn làm cả upload bị từ chối (400).

## 3. Lưu ý

- Agent chỉ ghi được trong `/sandbox` và `/tmp`. Context chung đã dặn agent để kết quả trong `/sandbox/work`.
- Không upload secret. Sandbox chặn egress, nhưng nội dung file vẫn được gửi cho Gemini như một phần context.
- `results/tasks/` không tự dọn. Xoá bằng tay: `rm -rf results/tasks/<id>`. CLI stream thẳng vào `input/` nên không
  để lại bản tạm. Khi orchestrator khởi động, upload HTTP (`results/uploads/`) và file tạm `results/.incoming/`
  cũ hơn `UPLOAD_TTL_HOURS` (mặc định 24) bị xoá.
- `changes.txt`: mỗi dòng `OP<TAB>PATH`, `OP` là `A|M|D`, `PATH` là đường dẫn tương đối kiểu posix, UTF-8, không bắt đầu
  bằng `/`, không có thành phần rỗng / `.` / `..`, không chứa `\n` `\r` `\t`. File nào có tên vi phạm (vd. tên chứa xuống
  dòng, tên không phải UTF-8) không được ghi vào `changes.txt` mà được liệt kê trong `skipped_paths` của `status.json`,
  nên không được sync về `--workspace`. Đổi quyền thực thi (`chmod +x`) cũng tính là `M`.
- Số sandbox chạy cùng lúc (`MAX_PARALLEL_SANDBOXES`) tính chung cho HTTP API và mọi lệnh `./agent run/chat/review`
  (khoá file trong `results/.slots/`). Task chờ slot có trạng thái `queued`.
- Orchestrator khởi động lại (hoặc bị kill) giữa chừng: task đang chạy được ghi `status: error`,
  `error: "orchestrator restarted"` và sandbox của nó bị xoá khi orchestrator lên lại. Task bị `SIGTERM`/`SIGHUP`
  ghi `error: "interrupted (SIGTERM)"` (hoặc `SIGHUP`).
- Dừng `tqt-agent run/chat/review` (Ctrl-C, `kill`, đóng terminal) cũng dừng task trong container: `docker compose exec`
  không chuyển tín hiệu vào container, nên CLI giữ một "lease" `results/.leases/<id>` (gia hạn mỗi 5 giây). Khi CLI nhận
  tín hiệu, nó ghi `stop <SIGNAL>`; orchestrator thấy ngay, ghi `error: "interrupted (SIGINT)"`, xoá sandbox và trả slot.
  Với `run`, Ctrl-C lần đầu chờ việc dọn dẹp xong (vài giây), lần thứ hai thoát ngay (task vẫn được dừng). Nếu CLI chết
  hẳn (`kill -9`, mất máy), sau `CLIENT_LEASE_SECONDS` giây (mặc định 60) không gia hạn, task bị dừng với
  `error: "interrupted (the agent CLI went away: ...)"`. Task tạo qua HTTP API không có lease nên không bị ảnh hưởng.
- Hết `TASK_TIMEOUT_SECONDS`: `status: failed`, `error: "timeout"`, phần việc
  đã làm vẫn được kéo về `work/`. Câu trả lời cuối bị cắt (`stopReason: length`) cũng là `failed`; lỗi LLM (vd. 429)
  mà pi đã tự retry thành công thì không tính.
