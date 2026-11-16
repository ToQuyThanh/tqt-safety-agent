# Đưa file vào và lấy kết quả ra

Mỗi task có một workspace riêng là `/sandbox/work` bên trong sandbox. Mọi thứ bạn đưa vào đều nằm ở đó. Khi task kết thúc, toàn bộ `/sandbox/work` được kéo về `results/tasks/<id>/output/`, sau đó sandbox bị xoá.

```
máy bạn ──(tar)──► orchestrator ──(tar qua sandbox exec)──► /sandbox/work
                                                                │ agent làm việc
results/tasks/<id>/output/ ◄──────────(tar)────────────────────┘
```

## 1. CLI (`./agent`), chạy trên máy đặt stack

| Cờ | Ý nghĩa | Vị trí trong sandbox |
|---|---|---|
| `--workspace DIR` | Nội dung của DIR trở thành workspace (dùng cho project) | `/sandbox/work/*` |
| `--input PATH` | Thêm một file hoặc thư mục, dùng lặp lại được | `/sandbox/work/<tên>` |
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
- Giới hạn dung lượng mặc định là 200 MB, đổi bằng `MAX_UPLOAD_MB` trong `.env`.
- File tar được giải nén bằng `tarfile` với `filter="data"`. Các entry có đường dẫn tuyệt đối, `..`, link trỏ ra ngoài hoặc device file đều bị từ chối.

Kết quả nằm ở:

```
results/tasks/<id>/
├── status.json     trạng thái, model/policy/profile, summary, usage (token, cost)
├── events.jsonl    toàn bộ event của pi (tool call, message…) để audit
├── stderr.log      stderr của pi
├── work/           bản đầu vào đã stage (để so sánh)
└── output/         workspace sau khi agent chạy xong  ← kết quả
```

Xem agent đã đổi gì: `diff -ru results/tasks/<id>/work results/tasks/<id>/output`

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
curl -o out.tar.gz $API/tasks/b373cdc6e26a/output.tar.gz && tar -xzf out.tar.gz
```

Mỗi upload có thể dùng cho nhiều task. Mỗi task nhận một bản sao riêng của upload.

## 3. Lưu ý

- Agent chỉ ghi được trong `/sandbox` và `/tmp`. Context chung đã dặn agent để kết quả trong `/sandbox/work`.
- Không upload secret. Sandbox chặn egress, nhưng nội dung file vẫn được gửi cho Gemini như một phần context.
- `results/` không tự dọn. Xoá bằng tay: `rm -rf results/tasks/<id> results/uploads/<id>`.
