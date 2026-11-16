# Đưa file vào và lấy kết quả ra

Mỗi task có một workspace riêng là `/sandbox/work` bên trong sandbox. Mọi thứ bạn đưa vào đều nằm ở đó. `results/tasks/<id>/work/` luôn được giữ **giống hệt** `/sandbox/work`: với `run` là lúc task kết thúc, với `chat` là liên tục mỗi vài giây. Khi xong, thay đổi được đồng bộ ngược về thư mục `--workspace` của bạn, rồi sandbox bị xoá.

```
--workspace DIR ──(tar)──► results/tasks/<id>/input/ ──(tar)──► /sandbox/work
      ▲                                                            │ agent làm việc
      │ sync 3 chiều (base = input/)                               │ mirror (chat: mỗi 5s)
      └──────────────── results/tasks/<id>/work/ ◄─────────────────┘
```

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

- `input/`, `work/` và các upload dùng hard link nên không tốn thêm dung lượng đĩa.
- Bước so sánh bỏ qua việc tính hash cho file giữ nguyên kích thước và mtime (tar giữ mtime khi đẩy vào và kéo về).
- `chat` tự giãn chu kỳ mirror: thời gian kéo workspace về chiếm tối đa khoảng 1/4 thời gian.
- Với codebase lớn, nên để agent giao việc quét file cho các subagent `scout` chạy song song,
  xem [subagents.md](subagents.md).
- File tar được giải nén bằng `tarfile` với `filter="data"`. Các entry có đường dẫn tuyệt đối, `..`, link trỏ ra ngoài hoặc device file đều bị từ chối.

Kết quả nằm ở:

```
results/tasks/<id>/
├── status.json     trạng thái, model/policy/profile, summary, usage (token, cost)
├── events.jsonl    toàn bộ event của pi (tool call, message…) để audit
├── stderr.log      stderr của pi
├── input/          workspace TRƯỚC khi agent chạy (base để so sánh / merge)
├── work/           workspace SAU khi chạy = bản mirror của /sandbox/work  ← kết quả
├── changes.txt     danh sách thay đổi: A (thêm) / M (sửa) / D (xoá) <TAB> đường dẫn
├── changes.patch   unified diff của các thay đổi (để review)
├── prompt.txt      prompt đầy đủ
├── artifacts/      working files: notes/, logs/, subagents/ (KHÔNG sync về --workspace)
└── session/        session JSONL của pi
```

Xem agent đã đổi gì: `cat results/tasks/<id>/changes.patch`. Kiểm tra lại kết quả bằng
`./agent review <id>`, xem [subagents.md](subagents.md#working-files-và-review-lại).

### Đồng bộ ngược về `--workspace`

Khi `run` hoặc `chat` kết thúc, wrapper áp các thay đổi trong `changes.txt` vào thư mục `--workspace`. Cách làm là merge 3 chiều, lấy `input/` làm bản gốc:

| Agent | Bạn (trong lúc agent chạy) | Kết quả trong `--workspace` |
|---|---|---|
| Thêm / sửa file | Không đụng vào | Ghi bản của agent |
| Xoá file | Không đụng vào | Xoá |
| Thêm / sửa file | Cũng sửa file đó | **Giữ bản của bạn**; bản của agent lưu thành `<file>.agent-<id>` |
| Xoá file | Đã sửa file đó | Giữ file, báo lại |

- Các thư mục không được upload (`.git`, `node_modules`, `.venv`, `__pycache__`) không bao giờ bị động tới.
- File đưa vào bằng `--input` không được chép ngược vào workspace.
- Áp lại bằng tay, hoặc áp vào một thư mục khác: `./agent sync <task-id> <dir>` (Windows: `.\agent.bat sync <task-id> <dir>`).
- Trong lúc `chat`, `results/tasks/<id>/work/` được cập nhật mỗi `CHAT_SYNC_SECONDS` giây (mặc định 5, đặt `0` để chỉ cập nhật khi thoát). Thư mục `--workspace` chỉ được ghi **khi thoát chat**, để không ghi đè lên file bạn đang sửa.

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
curl $API/tasks/b373cdc6e26a                       # status: queued/running/done/failed/error
curl $API/tasks/b373cdc6e26a/events                # event JSONL của pi
curl $API/tasks/b373cdc6e26a/changes                # danh sách A/M/D
curl -o out.tar.gz $API/tasks/b373cdc6e26a/output.tar.gz && tar -xzf out.tar.gz   # = work/
```

Mỗi upload có thể dùng cho nhiều task. Mỗi task nhận một bản sao riêng của upload.

## 3. Lưu ý

- Agent chỉ ghi được trong `/sandbox` và `/tmp`. Context chung đã dặn agent để kết quả trong `/sandbox/work`.
- Không upload secret. Sandbox chặn egress, nhưng nội dung file vẫn được gửi cho Gemini như một phần context.
- `results/` không tự dọn. Xoá bằng tay: `rm -rf results/tasks/<id> results/uploads/<id>`.
