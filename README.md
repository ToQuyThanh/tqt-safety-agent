# tqt-safety-agent

Hệ thống chạy coding/safety agent trong **sandbox cô lập**:

- **[OpenShell](https://github.com/NVIDIA/OpenShell)**: gateway + sandbox (Landlock, seccomp, network namespace, egress proxy theo policy).
- **[pi](https://github.com/badlogic/pi-mono)**: agent harness chạy *bên trong* sandbox, điều khiển qua RPC mode.
- **Google AI Studio / Gemini 4**: `gemini-4-hydrogen`, `gemini-4-argon`, `gemini-4-carbon`.
- Cả cụm chạy bằng **một `docker compose`** trên VPS Linux, không phụ thuộc máy cá nhân.

> Trạng thái: **chạy được** (đã test end-to-end với OpenShell 0.1.8, pi 1.5.2, Gemini 4 qua AI Studio).

## Kiến trúc

```
docker compose (máy Linux có Docker Engine >= 28)
├── gateway-init / gateway-pki   one-shot: quyền volume + khoá ký JWT cho sandbox
├── gateway        OpenShell 0.1.8, Docker driver (dùng /var/run/docker.sock)
│                  - provider "gemini": giữ GEMINI_API_KEY thật
│                  - cấp sandbox, áp policy, proxy egress
├── orchestrator   Python stdlib: HTTP API :3000 + CLI, gọi openshell CLI
└── ./results      kết quả từng task (bind mount, thuộc user của bạn)
       │
       └── sandbox (gateway tạo động qua Docker, 1 task = 1 sandbox, xoá sau khi xong)
            ├── pi --mode json (uid 1500, chỉ ghi được /sandbox và /tmp)
            ├── GEMINI_API_KEY trong sandbox chỉ là placeholder "openshell:..."
            │   proxy thay bằng key thật ở header x-goog-api-key khi ra ngoài
            └── mọi egress khác bị chặn (chỉ generativelanguage.googleapis.com, từ node)
```

### Luồng 1 task

1. Chọn `profile` (harness), `policy` và `model`. Thứ tự ưu tiên: tham số của request, rồi `profile.json`, rồi `.env`.
2. Stage đầu vào vào `results/tasks/<id>/work/`: file upload, `--workspace`, `--input`, hoặc `--repo` (orchestrator tự clone).
3. `openshell sandbox create --from tqt-sandbox:0.2.0 --policy policies/<policy>.yaml --provider gemini --detach`.
4. Đẩy `harness/_shared` + `harness/<profile>` vào `/sandbox/.pi/agent`, và workspace vào `/sandbox/work` (stream `tar` qua `sandbox exec`).
5. `pi --mode json --no-session --model <model> "<prompt>"`, event lưu vào `events.jsonl`.
6. Kéo `/sandbox/work` về `results/tasks/<id>/output/`, rồi xoá sandbox.

## Chọn model

| Model | Vai trò | Ghi chú |
|---|---|---|
| `gemini-4-hydrogen` | **Mặc định cho mọi profile và task** | Có free tier, rẻ, nhanh |
| `gemini-4-argon` | Chỉ dùng khi chỉ định `--model gemini-4-argon` | Mạnh hơn, đắt hơn |
| `gemini-4-carbon` | Chỉ dùng khi chỉ định, cho task khó hoặc khi Hydrogen fail lặp lại | Chỉ có ở tier trả phí, tốn thinking token |

Model được chọn theo thứ tự: `--model` của request, rồi `model` trong `harness/<profile>/profile.json` (hiện không profile nào đặt), rồi `DEFAULT_MODEL` trong `.env` (= hydrogen).
Chỉ nâng model khi có bằng chứng (task fail, check đỏ).

## Cấu trúc repo

```
tqt-safety-agent/
├── docker-compose.yml
├── .env.example                 # GEMINI_API_KEY, model mặc định, port, giới hạn
├── bootstrap.sh                 # setup 1 lần (idempotent)
├── agent                        # CLI wrapper
├── gateway/gateway.toml.tmpl    # config gateway (render ra gateway.toml)
├── orchestrator/                # HTTP API + CLI (Python stdlib)
├── sandbox-image/               # node 22 + pi + git/python3/pip/ripgrep/jq/make
├── policies/                    # 6 template: offline, node, python, git-readonly, full-dev, web-research
├── harness/                     # cấu hình pi: _shared/ + profile (default, security-review)
├── providers/gemini-aistudio.yaml
├── docs/                        # files.md, policies.md, harness.md
└── results/                     # uploads + output task (gitignored)
```

## Cài trên máy mới

Yêu cầu: **Docker Engine >= 28** trên Linux (user thuộc group `docker`), hoặc **Docker Desktop** (macOS, Windows, Linux) bản dùng engine >= 28. Kernel của engine phải >= 5.13 (bootstrap tự in ra để bạn kiểm tra).

```bash
git clone <repo> tqt-safety-agent && cd tqt-safety-agent
cp .env.example .env        # điền GEMINI_API_KEY
./bootstrap.sh              # build image, khởi động, đăng ký key, kiểm tra 3 model
```

Nếu cổng 8080/3000 bị chiếm, đổi `GATEWAY_PORT` / `API_PORT` trong `.env` rồi chạy lại `./bootstrap.sh`.
Đổi key: sửa `.env` rồi chạy lại `./bootstrap.sh` (provider được cập nhật).

### Docker Desktop

- **macOS:** chạy `./bootstrap.sh` và `./agent` ngay trong Terminal. Các script tương thích với bash 3.2 và các lệnh BSD có sẵn trên macOS.
- **Windows (PowerShell / cmd):** chạy `bootstrap.bat`. Có thể double-click file này, hoặc gõ `.\bootstrap.bat` trong thư mục repo. File `.bat` gọi `bootstrap.ps1` với `-ExecutionPolicy Bypass`, nên không cần sửa execution policy. Yêu cầu Docker Desktop đang chạy ở chế độ *Linux containers*.
  ```powershell
  git clone https://github.com/ToQuyThanh/tqt-safety-agent.git; cd tqt-safety-agent
  .\bootstrap.bat          # lần đầu sẽ tạo .env rồi dừng lại
  notepad .env             # điền GEMINI_API_KEY
  .\bootstrap.bat
  .\agent.bat run "Create hello.py printing hi, run it"
  .\agent.bat run "Chạy test và sửa lỗi" --workspace C:\code\myapp --policy python
  .\agent.bat run "Tóm tắt" --input .\report.pdf --input .\data.csv
  .\agent.bat config; .\agent.bat status <task-id>
  ```
  `agent.bat`/`agent.ps1` có cùng các lệnh và cờ với `./agent`. File đầu vào được đóng gói bằng `tar.exe` (có sẵn từ Windows 10) vào `results\.incoming\`, không đi qua pipe, vì PowerShell 5.1 làm hỏng dữ liệu nhị phân khi pipe giữa hai lệnh native. Nếu prompt có dấu `"`, hãy chạy `.\agent.ps1` trực tiếp trong PowerShell thay vì qua `.bat`.
  Bootstrap tự chuẩn hoá `.env` (bỏ BOM, đổi CRLF thành LF) nếu bạn sửa file bằng Notepad. `.gitattributes` giữ đúng kiểu xuống dòng cho các file khi clone trên Windows.
- **Windows (WSL2):** cũng có thể chạy `./bootstrap.sh` và `./agent` trong shell WSL2. Khi đó bật *Settings → Resources → WSL integration* cho distro và clone repo vào `~/` của WSL.
- `DOCKER_GID` và `GATEWAY_UID` do bootstrap **tự xác định**: nó đọc quyền của `docker.sock` từ bên trong một container, vì trên Docker Desktop socket nằm trong VM chứ không phải trên host. Nếu socket không cho group ghi, gateway sẽ chạy bằng root trong container của nó.
- Phải bật chia sẻ thư mục repo (*Settings → Resources → File sharing*, mặc định đã chia sẻ `/Users`), vì `./results` là bind mount.
- Sandbox supervisor gọi về gateway qua `127.0.0.1:${GATEWAY_PORT}` trong network namespace của VM. Nếu sandbox kẹt ở `Provisioning` hoặc báo lỗi kết nối gateway, xem log bằng `docker compose logs gateway` và báo lại để chỉnh `grpc_endpoint` trong `gateway/gateway.toml.tmpl`.

## Sử dụng

```bash
./agent config                                   # profile / policy / model hiện có
./agent run "Viết hàm fibonacci + test, chạy test"
./agent run "Chạy test và sửa lỗi" --workspace ~/code/myapp --policy python
./agent run "Tóm tắt" --input ./report.pdf --input ./data.csv
./agent run "Review bảo mật" --workspace ./myapp --profile security-review
./agent status <task-id>     # hoặc: ./agent logs <task-id>
```

HTTP API (`127.0.0.1:3000`; từ máy khác dùng `ssh -L 3000:127.0.0.1:3000 user@server` hoặc Tailscale):

| Method | Path | Mô tả |
|---|---|---|
| `GET` | `/config` | Danh sách profile, policy, model |
| `POST` | `/uploads` | Body là tar/tar.gz, hoặc raw file kèm `?filename=`. Trả về `upload_id` |
| `POST` | `/tasks` | `{"prompt", "profile"?, "policy"?, "model"?, "thinking"?, "upload_id"?, "repo"?}` |
| `GET` | `/tasks/<id>` | `status.json` |
| `GET` | `/tasks/<id>/events` | Event JSONL của pi |
| `GET` | `/tasks/<id>/output.tar.gz` | Workspace sau khi task chạy xong |

Hướng dẫn chi tiết:
- [docs/files.md](docs/files.md): upload file/thư mục, lấy kết quả
- [docs/policies.md](docs/policies.md): các policy template, cách viết và kiểm tra policy mới
- [docs/harness.md](docs/harness.md): context, skill, extension, prompt template, profile

## Bảo mật

- 1 task = 1 sandbox, huỷ sau khi xong; không dùng chung giữa task/user.
- Policy network **deny-all** mặc định; mở theo task (host + binary + L7 nếu cần).
- Không mở `generativelanguage.googleapis.com` trực tiếp từ sandbox.
- Gateway/orchestrator chỉ bind `127.0.0.1`; truy cập qua SSH tunnel hoặc Tailscale.
- Container gateway là `privileged` → coi VPS là máy chuyên dụng cho hệ thống này.
- Pi extensions (chặn lệnh nguy hiểm) chỉ là lớp phụ; ranh giới thật là OpenShell.

## Ghi chú kỹ thuật (OpenShell 0.1.8)

- Gateway bắt buộc có cấu hình xác thực. Ở đây dùng `allow_unauthenticated_users = true` vì chỉ bind 127.0.0.1.
- Docker driver bắt buộc có bundle ký JWT, do service `gateway-pki` sinh ra trong volume `openshell-state`.
- `grpc_endpoint` phải trỏ đúng port host của gateway. Nếu không, supervisor có thể gọi nhầm vào một gateway OpenShell khác trên máy.
- `sandbox upload/download` lỗi với Docker driver, nên dùng stream `tar` qua `sandbox exec`.
- ENV của image không được truyền vào `sandbox exec`, nên orchestrator truyền `--env` cho pi.
- Chạy pi với `stdin=/dev/null`. Nếu không, pi chờ stdin và task bị treo.
- Mở thêm mạng cho một loại task: xem [docs/policies.md](docs/policies.md).
