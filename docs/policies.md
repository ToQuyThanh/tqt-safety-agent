# Sandbox policies

A policy is an OpenShell YAML file that decides what the sandbox **may read and write** and **which network destinations it may reach**. Each task uses exactly one policy.

## Built-in templates

| Policy | Allowed network (besides the LLM APIs) | Use when |
|---|---|---|
| `offline` | None | **Default.** Review, refactoring, writing code that needs no downloaded dependencies |
| `node` | `registry.npmjs.org` (GET) | You need `npm install` |
| `python` | `pypi.org`, `files.pythonhosted.org` (GET) | You need `pip install` (in a venv) |
| `git-readonly` | `github.com`, `codeload.github.com` | The agent clones/fetches public repos itself |
| `full-dev` | npm + PyPI + GitHub | Multi-stack projects. Use only when really needed |
| `web-research` | A list of documentation sites (GET) | Looking up docs |

Every policy shares these rules:
- **Filesystem:** only `/sandbox` (the workspace and pi's state) and `/tmp` are writable. `/usr`, `/lib`, `/etc`, `/bin`, `/opt` are read-only.
- **Process:** runs as uid/gid 1500, not root.
- **LLM:** `aiplatform.googleapis.com:443` (Vertex, the default), `generativelanguage.googleapis.com:443` (AI Studio) and `api.deepseek.com:443` (DeepSeek: the `scout` subagent, `--provider deepseek`), reachable only by the `node` binary (that is, pi). The gateway attaches the key; the sandbox only sees a placeholder.

Policy precedence: the request parameter, then `policy` in `harness/<profile>/profile.json`, then `offline`.

```bash
./agent run "Run npm test and fix the failures" --workspace ./web --policy node
curl -X POST $API/tasks -d '{"prompt":"...","policy":"python","upload_id":"..."}'
```

## Writing a new policy

The quickest way is to copy the closest template and add an endpoint:

```bash
cp policies/python.yaml policies/python-hf.yaml
```

```yaml
  # Hugging Face model downloads
  huggingface:
    endpoints:
      - host: huggingface.co
        port: 443
        protocol: rest          # rest = inspected at the HTTP layer (L7)
        enforcement: enforce    # enforce = really block; audit = log only
        access: read-only       # read-only = GET/HEAD; read-write; full
    binaries:                   # only these processes may use the rule
      - path: /usr/bin/python3.11
```

The file name is the policy name (`python-hf`). Names may contain only `[a-z0-9-]`. No restart is needed: the orchestrator reads the `policies/` folder every time it creates a task.

### Rules

1. **Open as narrowly as possible:** specific hosts, no wildcards; restrict `binaries`; prefer `read-only`.
2. **`binaries` are the real paths** of the processes that open the connection, after symlinks are resolved. For example:
   - npm/npx/pi → `/usr/local/bin/node`
   - pip, including inside a venv → `/usr/bin/python3.11`
   - git clone over https → `/usr/lib/git-core/git-remote-http`
   - curl → `/usr/bin/curl`
3. **Never open the LLM hosts directly** to any binary other than `node`.
4. The `filesystem_policy`, `landlock` and `process` sections take effect only **when the sandbox is created**. The `network_policies` section can be changed live.

### Testing a policy

```bash
./agent shell
openshell sandbox create --name t --from tqt-sandbox:0.2.0 --policy /app/policies/python-hf.yaml \
  --provider vertex --detach -- sleep infinity
openshell sandbox exec -n t -- curl -sS -m 8 -o /dev/null -w '%{http_code}\n' https://huggingface.co
openshell logs t --since 5m --source sandbox      # see blocked/allowed connections
openshell sandbox delete t
```

When a connection is blocked, `curl` reports `Couldn't connect to server` (exit 7). The agent is instructed to report the host it needs rather than try to get around the block.

### Changing the policy of a running sandbox (network only)

```bash
openshell policy set task-<id> --policy /app/policies/node.yaml --wait
```

Full schema reference: https://docs.nvidia.com/openshell/latest/how-it-works/policies/schema
