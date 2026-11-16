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

1. Orchestrator (tuỳ chọn) `git clone` repo ở phía mình, sandbox không cần quyền GitHub.
2. `openshell sandbox create --from tqt-sandbox:0.1.0 --policy policies/coding.yaml --provider gemini --detach`.
3. Đẩy workspace vào `/sandbox/work` bằng stream `tar` qua `sandbox exec`.
4. `pi --mode json --no-session --provider google --model <model> "<prompt>"`, event lưu vào `events.jsonl`.
5. Kéo `/sandbox/work` về `results/tasks/<id>/output/`, rồi xoá sandbox.

## Chọn model

| Model | Vai trò | Ghi chú |
|---|---|---|
| `gemini-4-hydrogen` | Mặc định khi dev, sub-agent, task đơn giản | Có free tier, rẻ, nhanh |
| `gemini-4-argon` | Agent chính khi chạy thật | Frontier mặc định |
| `gemini-4-carbon` | Escalate khi fail 2 lần / task khó | Chỉ tier trả phí, tốn thinking token |

Escalate một bậc, chỉ khi có bằng chứng (fail, check đỏ). Đặt hạn mức chi phí mỗi task.

## Cấu trúc repo

```
tqt-safety-agent/
├── docker-compose.yml
├── .env.example            # GEMINI_API_KEY, model mặc định, port
├── bootstrap.sh            # setup 1 lần (idempotent)
├── agent                   # CLI wrapper: ./agent run "<prompt>"
├── gateway/gateway.toml.tmpl   # config gateway (render ra gateway.toml)
├── orchestrator/           # Dockerfile + orchestrator.py
├── sandbox-image/          # Dockerfile: node 22 + pi + git/python3/ripgrep
├── policies/coding.yaml    # policy sandbox (deny-all + Gemini)
├── providers/gemini-aistudio.yaml  # provider profile AI Studio
├── pi-config/              # models.json, AGENTS.md, settings.json cho pi
└── results/                # output task (gitignored)
```

## Cài trên máy mới

Yêu cầu: Linux, Docker Engine >= 28 + compose plugin, kernel >= 5.13, user thuộc group `docker`.

```bash
git clone <repo> tqt-safety-agent && cd tqt-safety-agent
cp .env.example .env        # điền GEMINI_API_KEY
./bootstrap.sh              # build image, khởi động, đăng ký key, kiểm tra 3 model
```

Nếu cổng 8080/3000 bị chiếm, đổi `GATEWAY_PORT` / `API_PORT` trong `.env` rồi chạy lại `./bootstrap.sh`.
Đổi key: sửa `.env` rồi chạy lại `./bootstrap.sh` (provider được cập nhật).

## Sử dụng

```bash
# CLI (đồng bộ, in JSON kết quả)
./agent run "Viết hàm fibonacci + test, chạy test"
./agent run "Sửa bug trong README" --repo https://github.com/user/repo --model gemini-4-argon
./agent status <task-id>

# HTTP API (bất đồng bộ), chỉ trên 127.0.0.1
curl -X POST localhost:3000/tasks -d '{"prompt":"...","model":"gemini-4-argon","repo":"https://..."}'
curl localhost:3000/tasks/<id>
```

Mỗi task: `results/tasks/<id>/{status.json, events.jsonl, stderr.log, output/}`.

Từ máy khác: `ssh -L 3000:127.0.0.1:3000 user@server` (hoặc Tailscale), không public port.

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
- Mở thêm mạng cho một loại task: sao chép `policies/coding.yaml` rồi bỏ comment `npm_registry`, hoặc thêm rule mới.
