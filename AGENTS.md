# AGENTS.md

Hướng dẫn cho coding agent (Claude Code, pi, Codex, ...) khi làm việc **trên repo này**.
Kiến trúc tổng quan: xem [README.md](README.md).

## Bối cảnh

Repo xây dựng hệ thống chạy agent trong sandbox OpenShell, harness là pi, model Gemini 4
qua Google AI Studio. Toàn bộ cụm dựng bằng một `docker compose`.

## Nguyên tắc bắt buộc

1. **Không bao giờ đưa secret vào sandbox.** `GOOGLE_CLOUD_API_KEY` / `GEMINI_API_KEY` chỉ nằm ở `.env` → service `gateway`.
   Không hardcode key, không log key, không commit `.env`.
2. **Policy mặc định là deny-all (`offline`).** Mọi thay đổi trong `policies/` mở thêm quyền (FS ghi, host mạng,
   binary) phải có comment giải thích lý do. Không dùng wildcard host (`*`) trừ khi được yêu cầu rõ.
3. **Không mở egress trực tiếp tới `aiplatform.googleapis.com` / `generativelanguage.googleapis.com` từ sandbox**; LLM call đi qua
   inference routing của gateway.
4. **Pin version** cho mọi image và dependency (OpenShell, pi, base image, postgres). Không dùng `latest`.
5. **Không bịa** tên image, flag CLI, field policy hay model ID. Nếu chưa chắc, kiểm tra docs/`--help`
   hoặc ghi `TODO(verify): ...` rõ ràng.
6. Port chỉ bind `127.0.0.1`. Không expose dịch vụ ra internet.

## Cấu trúc

| Thư mục | Nội dung |
|---|---|
| `orchestrator/` | Service điều khiển: tạo/huỷ sandbox, chạy `pi --mode json`, lưu kết quả vào `results/` |
| `sandbox-image/` | Dockerfile của sandbox: base + pi + toolchain |
| `policies/` | Policy OpenShell (YAML), mỗi file một template. Mặc định `offline` (chỉ Gemini) |
| `harness/` | Cấu hình pi: `_shared/` (settings, models, context, skills, extensions) + overlay theo profile |
| `docs/` | Hướng dẫn: upload file, policy, harness |
| `providers/` | Provider profile OpenShell (Vertex, AI Studio, DeepSeek) |
| `gateway/` | Template config gateway (`gateway.toml.tmpl`, render bởi bootstrap) |
| `bootstrap.sh` | Setup idempotent: build, khởi động, đăng ký provider, xác minh model ID |
| `agent` | CLI wrapper gọi orchestrator |

## Model

- Mặc định ở mọi nơi là `gemini-4-hydrogen` (`DEFAULT_MODEL`). Profile không đặt `model` riêng.
  Argon và Carbon chỉ dùng khi người dùng chỉ định rõ `--model`.
- Provider mặc định là Vertex AI bằng API key (`DEFAULT_PROVIDER=vertex`, `GOOGLE_CLOUD_API_KEY`);
  AI Studio (`GEMINI_API_KEY`) chỉ dùng khi chỉ định `--provider aistudio`. Bảng `PROVIDERS` trong
  `orchestrator.py` là nguồn duy nhất ánh xạ provider → OpenShell provider / env key / pi provider.
- Code chọn model phải đọc từ config/env, không hardcode rải rác.
- Xử lý 429 bằng retry + exponential backoff; giới hạn số sandbox song song.

## Quy trình làm việc

- Thay đổi nhỏ, đúng phạm vi yêu cầu; không refactor ngoài lề.
- Trước khi báo xong, chạy các check có sẵn:
  - `docker compose config` (compose hợp lệ)
  - `python3 -m py_compile orchestrator/orchestrator.py`
  - `bash -n bootstrap.sh agent` (và `shellcheck` nếu có)
  - smoke test: `./agent run "Create hello.py printing hi, run it"` → `status: done`
- Báo cáo trung thực check nào fail; không che giấu.
- Commit message ngắn, mô tả *tại sao*; không commit lên `main` nếu chưa được yêu cầu.

## Ngôn ngữ

Tài liệu viết tiếng Việt; tên biến, code, comment trong code dùng tiếng Anh.
