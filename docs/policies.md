# Policy sandbox

Policy là file YAML của OpenShell, quyết định sandbox **được đọc/ghi gì** và **được kết nối mạng tới đâu**. Mỗi task dùng đúng một policy.

## Các template có sẵn

| Policy | Mạng được phép (ngoài Gemini API) | Dùng khi |
|---|---|---|
| `offline` | Không có | **Mặc định.** Review, refactor, viết code không cần tải dependency |
| `node` | `registry.npmjs.org` (GET) | Cần `npm install` |
| `python` | `pypi.org`, `files.pythonhosted.org` (GET) | Cần `pip install` (trong venv) |
| `git-readonly` | `github.com`, `codeload.github.com` | Agent tự clone/fetch repo public |
| `full-dev` | npm + PyPI + GitHub | Project nhiều stack. Chỉ dùng khi thật cần |
| `web-research` | Một danh sách site tài liệu (GET) | Tra cứu docs |

Mọi policy đều có chung các điểm sau:
- **Filesystem:** chỉ ghi được `/sandbox` (workspace và state của pi) và `/tmp`. `/usr`, `/lib`, `/etc`, `/bin`, `/opt` là read-only.
- **Process:** chạy bằng uid/gid 1500, không phải root.
- **LLM:** `aiplatform.googleapis.com:443` (Vertex, mặc định), `generativelanguage.googleapis.com:443` (AI Studio) và `api.deepseek.com:443` (DeepSeek: subagent `scout`, `--provider deepseek`), chỉ binary `node` (tức pi) được gọi. Key do gateway gắn vào; sandbox chỉ thấy placeholder.

Chọn policy theo thứ tự ưu tiên: tham số của request, rồi `policy` trong `harness/<profile>/profile.json`, rồi `offline`.

```bash
./agent run "npm test và sửa lỗi" --workspace ./web --policy node
curl -X POST $API/tasks -d '{"prompt":"...","policy":"python","upload_id":"..."}'
```

## Viết policy mới

Cách nhanh nhất là sao chép template gần nhất rồi thêm endpoint:

```bash
cp policies/python.yaml policies/python-hf.yaml
```

```yaml
  # Hugging Face model downloads
  huggingface:
    endpoints:
      - host: huggingface.co
        port: 443
        protocol: rest          # rest = kiểm tra ở tầng HTTP (L7)
        enforcement: enforce    # enforce = chặn thật; audit = chỉ ghi log
        access: read-only       # read-only = GET/HEAD; read-write; full
    binaries:                   # chỉ các process này được dùng rule
      - path: /usr/bin/python3.11
```

Tên file chính là tên policy (`python-hf`). Tên chỉ gồm `[a-z0-9-]`. Không cần restart: orchestrator đọc thư mục `policies/` mỗi khi tạo task.

### Quy tắc

1. **Mở hẹp nhất có thể:** host cụ thể, không dùng wildcard; giới hạn `binaries`; ưu tiên `read-only`.
2. **`binaries` là đường dẫn thật** của process mở kết nối, sau khi đã resolve symlink. Ví dụ:
   - npm/npx/pi → `/usr/local/bin/node`
   - pip, kể cả trong venv → `/usr/bin/python3.11`
   - git clone qua https → `/usr/lib/git-core/git-remote-http`
   - curl → `/usr/bin/curl`
3. **Không mở trực tiếp host của LLM** cho binary khác ngoài `node`.
4. Phần `filesystem_policy`, `landlock` và `process` chỉ có hiệu lực **lúc tạo sandbox**. Phần `network_policies` thì đổi nóng được.

### Kiểm tra policy

```bash
./agent shell
openshell sandbox create --name t --from tqt-sandbox:0.2.0 --policy /app/policies/python-hf.yaml \
  --provider vertex --detach -- sleep infinity
openshell sandbox exec -n t -- curl -sS -m 8 -o /dev/null -w '%{http_code}\n' https://huggingface.co
openshell logs t --since 5m --source sandbox      # xem kết nối bị chặn/cho phép
openshell sandbox delete t
```

Khi một kết nối bị chặn, `curl` báo `Couldn't connect to server` (exit 7). Agent được dặn là phải báo lại host nó cần, không tìm cách vượt qua.

### Đổi policy của sandbox đang chạy (chỉ phần mạng)

```bash
openshell policy set task-<id> --policy /app/policies/node.yaml --wait
```

Tham khảo schema đầy đủ: https://docs.nvidia.com/openshell/latest/how-it-works/policies/schema
