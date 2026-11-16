---
name: run-tests
description: Detect and run a project's tests, linters and type checks, then summarize failures. Use after changing code, or when asked to verify, test or check a project.
---

# Run tests

1. Detect the stack from files in the workspace:
   - `package.json` → read its `scripts`; prefer `npm test`, then `npm run lint`, `npm run typecheck`.
   - `pyproject.toml` / `setup.cfg` / `requirements*.txt` / `test_*.py` → `python3 -m pytest -q`
     (fall back to `python3 -m unittest discover -q` if pytest is missing).
   - `go.mod` → `go test ./...`; `Cargo.toml` → `cargo test`; `Makefile` with `test` → `make test`.
2. If dependencies are missing and installing needs network, try once. If the
   install is blocked by the network policy, say so in the report; do not look
   for another way to download them.
3. Run with a timeout (`timeout 600 <cmd>`) and capture the tail of the output.
4. Report: command run, pass/fail counts, and for each failure the test name,
   file:line and one-line cause. Do not paste full logs.
