# tqt-safety-agent

Hệ thống chạy coding/safety agent trong **sandbox cô lập**:

- **[OpenShell](https://github.com/NVIDIA/OpenShell)**: gateway + sandbox (Landlock, seccomp, network namespace, egress proxy theo policy).
- **[pi](https://github.com/badlogic/pi-mono)**: agent harness chạy *bên trong* sandbox, điều khiển qua RPC mode.
- **Google AI Studio / Gemini 4**: `gemini-4-hydrogen`, `gemini-4-argon`, `gemini-4-carbon`.
- Cả cụm chạy bằng **một `docker compose`** trên VPS Linux, không phụ thuộc máy cá nhân.

> Trạng thái: **chạy được** (đã test end-to-end với OpenShell 0.1.8, pi 1.5.2, Gemini 4 qua AI Studio). LLM mặc định đi qua **Vertex AI bằng API key** (express mode); AI Studio vẫn dùng được với `--provider aistudio`.

## Kiến trúc

```
docker compose (máy Linux có Docker Engine >= 28)
├── gateway-init / gateway-pki   one-shot: quyền volume + khoá ký JWT cho sandbox
├── gateway        OpenShell 0.1.8, Docker driver (dùng /var/run/docker.sock)
│                  - provider "vertex": giữ GOOGLE_CLOUD_API_KEY thật (mặc định)
│                  - provider "gemini": giữ GEMINI_API_KEY thật (AI Studio, tuỳ chọn)
│                  - cấp sandbox, áp policy, proxy egress
├── orchestrator   binary Go: HTTP API :3000 + CLI, gọi openshell CLI
└── ./results      kết quả từng task (bind mount, thuộc user của bạn)
       │
       └── sandbox (gateway tạo động qua Docker, 1 task = 1 sandbox, xoá sau khi xong)
            ├── pi --mode json (uid 1500, chỉ ghi được /sandbox và /tmp)
            ├── key trong sandbox chỉ là placeholder "openshell:..."
            │   proxy thay bằng key thật ở header x-goog-api-key khi ra ngoài
            └── mọi egress khác bị chặn (chỉ aiplatform / generativelanguage.googleapis.com và api.deepseek.com, từ node)
```

### Luồng 1 task

1. Chọn `profile` (harness), `policy`, `provider` và `model`. Thứ tự ưu tiên: tham số của request, rồi `profile.json`, rồi `.env`.
2. Stage đầu vào vào `results/tasks/<id>/input/` (bản gốc, làm base để so sánh): file upload, `--workspace`, `--input`, hoặc `--repo` (orchestrator tự clone). Với CLI, wrapper stream tar thẳng vào `input/` (`orchestrator stage`), không còn bước trung gian `results/.incoming/<id>.tar` hay `uploads/`.
3. `openshell sandbox create --from tqt-sandbox:0.2.0 --policy policies/<policy>.yaml --provider <của task> [--provider <provider khác có key>] --detach`. Provider phụ dành cho subagent, ví dụ scout dùng DeepSeek.
4. Đẩy harness đã gộp (`_shared` + `<profile>`) vào `/sandbox/.pi/agent`, và workspace vào `/sandbox/work` (tar.gz chia khúc 3 MiB qua `sandbox exec`, nên không bị giới hạn 4 MiB). Nếu workspace chưa có `.git`, orchestrator tạo một git repo trong sandbox với commit đầu "workspace snapshot (before task)" để agent dùng `git status` / `git diff`. `.git` này không bao giờ được kéo về.
5. `pi --mode json --session-dir … --model <model> "<prompt>"`. Event lưu vào `events.jsonl`; agent có thể giao việc cho subagent (xem [docs/subagents.md](docs/subagents.md)).
6. Mirror `/sandbox/work` về `work/` theo kiểu tăng dần (chỉ kéo file đổi; file không đổi dùng chung hard link với `input/`), `/sandbox/artifacts` về `artifacts/`, session về `session/`, ghi `changes.txt` + `changes.patch`, rồi xoá sandbox. Wrapper đồng bộ thay đổi ngược về `--workspace` (merge 3 chiều). `./agent review <id>` kiểm tra lại kết quả trong một sandbox mới.

## Chọn model

| Model | Vai trò | Ghi chú |
|---|---|---|
| `gemini-4-hydrogen` | **Mặc định cho mọi profile và task** | Có free tier, rẻ, nhanh |
| `gemini-4-argon` | Chỉ dùng khi chỉ định `--model gemini-4-argon` | Mạnh hơn, đắt hơn |
| `gemini-4-carbon` | Chỉ dùng khi chỉ định, cho task khó hoặc khi Hydrogen fail lặp lại | Chỉ có ở tier trả phí, tốn thinking token |

Model được chọn theo thứ tự: `--model` của request, rồi `model` trong `harness/<profile>/profile.json` (hiện không profile nào đặt), rồi `DEFAULT_MODEL` trong `.env` (= hydrogen).
Chỉ nâng model khi có bằng chứng (task fail, check đỏ).

### Chọn provider (backend LLM)

| `--provider` | Key trong `.env` | Endpoint | Ghi chú |
|---|---|---|---|
| `vertex` | `GOOGLE_CLOUD_API_KEY` | `aiplatform.googleapis.com` | **Mặc định** (`DEFAULT_PROVIDER=vertex`). Vertex AI API key (express mode), không cần project/ADC |
| `aistudio` | `GEMINI_API_KEY` | `generativelanguage.googleapis.com` | Google AI Studio |
| `deepseek` | `DEEPSEEK_API_KEY` | `api.deepseek.com` | Tuỳ chọn. Subagent `scout` (quét file) mặc định dùng `deepseek/deepseek-flash`; làm model chính với `--provider deepseek` (`deepseek-flash` / `deepseek-v4-pro`) |

Điền ít nhất một key. `./bootstrap.sh` đăng ký provider nào có key và kiểm tra 3 model ID trên từng provider.
Với Vertex, nên đặt thêm `GOOGLE_CLOUD_PROJECT` (project id hoặc project number của key). Khi có biến này, request đi tới
`projects/<project>/locations/global`, là nơi có Gemini 4. Nếu không đặt, Vertex tự chọn region mặc định của project
(ví dụ `asia-southeast1`), và ở đó `gemini-4-hydrogen` / `gemini-4-carbon` trả 404. Host vẫn là `aiplatform.googleapis.com`, nên policy giữ nguyên.
Thứ tự chọn: `--provider` của request, rồi `provider` trong `profile.json` (hiện không profile nào đặt), rồi `DEFAULT_PROVIDER`.
Nếu provider được chọn không có key, task bị từ chối ngay với lỗi rõ ràng.

```bash
./agent run "Create hello.py printing hi, run it"                      # Vertex (mặc định)
./agent run "Create hello.py printing hi, run it" --provider aistudio  # AI Studio
```

## Cấu trúc repo

```
tqt-safety-agent/
├── docker-compose.yml
├── .env.example                 # GOOGLE_CLOUD_API_KEY / GEMINI_API_KEY, provider + model mặc định, port
├── bootstrap.sh / bootstrap.bat # setup 1 lần (idempotent): build image + CLI, đăng ký provider
├── agent / agent.bat            # launcher trong repo của CLI Go bin/tqt-agent (bin\tqt-agent.exe)
├── go.mod, go.sum               # module Go (go 1.27.4), dependency đã pin
├── cmd/orchestrator, cmd/agent  # main.go của hai binary
├── internal/                    # mã Go: config, task, workspace, openshell, status, progress,
│                                #   preflight, server (HTTP API), orchcli, client (CLI agent)
├── scripts/build-agent.sh       # build bin/tqt-agent (Go trên máy, hoặc image golang đã pin)
├── gateway/gateway.toml.tmpl    # config gateway (render ra gateway.toml)
├── orchestrator/Dockerfile      # image orchestrator: build Go, chạy trên debian slim
├── sandbox-image/               # node 22 + pi + git/python3/pip/ripgrep/jq/make
├── policies/                    # 6 template: offline, node, python, git-readonly, full-dev, web-research
├── harness/                     # cấu hình pi: _shared/ (+ subagent, agents/) + profile (default, security-review, review)
├── providers/                   # vertex-express.yaml (mặc định), gemini-aistudio.yaml, deepseek.yaml
├── docs/                        # files.md, policies.md, harness.md, subagents.md
└── results/                     # uploads + output task (gitignored)
```

## Cài trên máy mới

Yêu cầu: **Docker Engine >= 28** trên Linux (user thuộc group `docker`), hoặc **Docker Desktop** (macOS, Windows, Linux) bản dùng engine >= 28. Kernel của engine phải >= 5.13 (bootstrap tự in ra để bạn kiểm tra).

```bash
git clone <repo> tqt-safety-agent && cd tqt-safety-agent
cp .env.example .env        # điền GOOGLE_CLOUD_API_KEY (Vertex) và/hoặc GEMINI_API_KEY
./bootstrap.sh              # build image, khởi động, đăng ký key, kiểm tra 3 model
```

Nếu cổng 8080/3000 bị chiếm, đổi `GATEWAY_PORT` / `API_PORT` trong `.env` rồi chạy lại `./bootstrap.sh`.
Đổi key: sửa `.env` rồi chạy lại `./bootstrap.sh` (provider được cập nhật).
Bootstrap cài luôn lệnh **`tqt-agent`** vào `PATH` (đặt tên riêng để không trùng với các CLI `agent` khác, ví dụ của Cursor), nên từ thư mục dự án nào cũng gọi được, không cần mở repo này. `tqt-agent` có đúng các lệnh và cờ của `./agent`. Đường dẫn tương đối tính từ thư mục hiện tại:
```bash
cd ~/code/myapp
tqt-agent run "Chạy test và sửa lỗi" --workspace .
tqt-agent chat --workspace . --policy python
```
- Linux/macOS: tạo symlink `~/.local/bin/tqt-agent` trỏ tới `./agent`, nên vẫn tự build lại sau `git pull`; link `~/.local/bin/agent` do bootstrap cũ tạo sẽ được gỡ. Đổi thư mục bằng `AGENT_INSTALL_DIR=<dir>`, bỏ qua bước này bằng `AGENT_INSTALL=0`. Nếu đã có file `tqt-agent` khác ở đó, bootstrap không ghi đè mà báo lại; `AGENT_INSTALL_FORCE=1` thì thay symlink cũ. Nếu `~/.local/bin` chưa có trong `PATH`, bootstrap in dòng `export PATH=...` để bạn thêm vào `~/.bashrc` / `~/.zshrc`.
- Windows: thêm `<repo>\bin` vào `PATH` của user (không cần quyền admin). Mở terminal mới rồi gõ `tqt-agent ...` như trên. `bin\agent.exe` của bản cũ bị xoá để không trùng.
- Không dùng bootstrap: `ln -s <repo>/agent ~/.local/bin/tqt-agent`, hoặc đặt `AGENT_ROOT=<repo>` cho một bản copy của binary.

Sau khi `git pull`: chạy lại bootstrap để build lại image orchestrator (hoặc chỉ `docker compose up -d --build orchestrator`). `./agent` và `tqt-agent` tự build lại `bin/tqt-agent` khi mã nguồn mới hơn; `agent.bat` thì in cảnh báo và cần chạy lại `bootstrap.bat`.
Không cần cài Go: CLI và orchestrator được build trong image `golang:1.27.4-bookworm`. Nếu máy có sẵn Go thì `scripts/build-agent.sh` dùng luôn Go trên máy.

### Docker Desktop

- **macOS:** chạy `./bootstrap.sh` và `./agent` ngay trong Terminal. Các script tương thích với bash 3.2 và các lệnh BSD có sẵn trên macOS.
- **Windows (PowerShell / cmd):** chạy `bootstrap.bat`. Có thể double-click file này, hoặc gõ `.\bootstrap.bat` trong thư mục repo. File `.bat` gọi `bootstrap.ps1` với `-ExecutionPolicy Bypass`, nên không cần sửa execution policy. Yêu cầu Docker Desktop đang chạy ở chế độ *Linux containers*.
  ```powershell
  git clone https://github.com/ToQuyThanh/tqt-safety-agent.git; cd tqt-safety-agent
  .\bootstrap.bat          # lần đầu sẽ tạo .env rồi dừng lại
  notepad .env             # điền GOOGLE_CLOUD_API_KEY (Vertex) và/hoặc GEMINI_API_KEY
  .\bootstrap.bat
  .\agent.bat run "Create hello.py printing hi, run it"
  .\agent.bat run "Chạy test và sửa lỗi" --workspace C:\code\myapp --policy python
  .\agent.bat run "Tóm tắt" --input .\report.pdf --input .\data.csv
  .\agent.bat config; .\agent.bat status <task-id>
  ```
  `agent.bat` gọi `bin\tqt-agent.exe`, chính là CLI Go của `./agent` build cho Windows (bootstrap tự build). Hai bên có cùng lệnh, cùng cờ và cùng hành vi: một mã nguồn cho mọi nền tảng, không còn bản PowerShell riêng. CLI tự đóng gói file đầu vào (không cần `tar.exe`), đặt console sang UTF-8 (nên tiếng Việt và câu trả lời preflight đi đúng, xem #21), bật màu ANSI khi console hỗ trợ, và chạy live sync của `chat --workspace` ngay trong tiến trình (log: `results\tasks\<id>\live-sync.log`).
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
./agent chat --workspace ~/code/myapp --policy python   # TUI của pi trong sandbox
./agent chat --resume <task-id>                         # tiếp tục chat cũ (cùng workspace + session)
./agent status <task-id>     # hoặc: ./agent logs <task-id>
./agent status <task-id> --follow  # tiến độ live: bước hiện tại, tool, turn, token, retry (429)
./agent sync <task-id> <dir> # áp lại thay đổi của một task vào thư mục
```

Trên terminal, `./agent run` hỏi trước khi chạy: agent viết lại prompt cho rõ, đề xuất phạm vi, tiêu chí xong,
giới hạn và tối đa 3 câu hỏi (Enter = đáp án mặc định). Bạn xác nhận, sau đó task chạy đến xong mà không hỏi gì thêm.
Bỏ qua bằng `--yes` hoặc `AGENT_PREFLIGHT=0` (script/pipe tự bỏ qua). Xem [docs/harness.md](docs/harness.md#hỏi-trước-khi-chạy-không-hỏi-trong-lúc-chạy-preflight).

Trên terminal, kết quả cuối được in dạng dễ đọc: trạng thái, thời gian, token, báo cáo của agent và danh sách
file thực sự thay đổi. Log lệnh (`+ openshell ...`) nằm ở `results/tasks/<id>/orchestrator.log` thay vì làm rối màn
hình (`AGENT_VERBOSE=1` để hiện lại, `NO_COLOR=1` để tắt màu). Khi pipe/redirect hoặc có `--json`, `run` vẫn in
status JSON như trước để script dùng được.

`./agent run` in tiến độ ra stderr trong lúc chạy (`[00:09] running  turn 1: running bash | ...`, `retrying` khi pi tự retry lỗi 429). Chi tiết các field `state` / `progress` trong `status.json`: [docs/files.md](docs/files.md#theo-dõi-tiến-độ).

Với `--workspace`, thay đổi của agent được **ghi ngược về thư mục của bạn** khi task kết thúc. File bạn tự sửa trong lúc đó không bị ghi đè; xem [docs/files.md](docs/files.md#đồng-bộ-ngược-về---workspace). Dùng `--no-sync` nếu chỉ muốn xem kết quả trong `results/`.

`chat` mở TUI đầy đủ của pi (gõ lệnh như `/model`, `/skill:...`, `/fix-tests`) bên trong một sandbox, dùng cùng policy, harness và key như `run`. Thoát bằng Ctrl+D; session được lưu ở `results/tasks/<id>/session/` và được cập nhật liên tục trong lúc chat.

Với `chat --workspace DIR`, thay đổi của agent được **đồng bộ vào DIR ngay trong lúc chat** (khoảng vài giây một lần), không phải đợi thoát. Snapshot nằm ở `results/tasks/<id>/live/`, log ở `results/tasks/<id>/live-sync.log` (không in ra terminal để không làm hỏng TUI). Xung đột được xử lý như đồng bộ ngược thường: file của bạn được giữ, bản của agent lưu thành `<file>.agent-<id>`. Chi tiết: [docs/files.md](docs/files.md#live-sync-trong-lúc-chat).

`./agent chat --resume <task-id>` tiếp tục một chat trước đó: dùng lại đường dẫn workspace đã ghi (`workspace.path`, nếu không đưa `--workspace`) hoặc `work/` của task cũ, đẩy lại `session/` vào sandbox và chạy pi với `--continue`. Profile, policy, provider, model, thinking kế thừa từ task cũ trừ khi bạn đặt lại bằng cờ.

HTTP API (`127.0.0.1:3000`; từ máy khác dùng `ssh -L 3000:127.0.0.1:3000 user@server` hoặc Tailscale):

| Method | Path | Mô tả |
|---|---|---|
| `GET` | `/config` | Danh sách profile, policy, model |
| `POST` | `/uploads` | Body là tar/tar.gz, hoặc raw file kèm `?filename=`. Trả về `upload_id` |
| `POST` | `/tasks` | `{"prompt", "profile"?, "policy"?, "provider"?, "model"?, "thinking"?, "upload_id"?, "repo"?}` |
| `GET` | `/tasks/<id>` | `status.json` (gồm `state` và `progress` khi đang chạy) |
| `GET` | `/tasks/<id>/events` | Event JSONL của pi |
| `GET` | `/tasks/<id>/output.tar.gz` | Workspace sau khi task chạy xong (`work/`) |
| `GET` | `/tasks/<id>/changes` | Danh sách thay đổi A/M/D |

Hướng dẫn chi tiết:
- [docs/files.md](docs/files.md): upload file/thư mục, lấy kết quả
- [docs/policies.md](docs/policies.md): các policy template, cách viết và kiểm tra policy mới
- [docs/harness.md](docs/harness.md): context, skill, extension, prompt template, profile

## Bảo mật

- 1 task = 1 sandbox, huỷ sau khi xong; không dùng chung giữa task/user.
- Policy network **deny-all** mặc định; mở theo task (host + binary + L7 nếu cần).
- Không mở `aiplatform.googleapis.com` / `generativelanguage.googleapis.com` cho binary nào khác ngoài `node`; key thật chỉ nằm ở gateway.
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
