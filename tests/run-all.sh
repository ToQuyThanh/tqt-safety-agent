#!/usr/bin/env bash
# Run every offline test suite (no Docker, no LLM calls). Exit non-zero if any fails.
# Needs a Go toolchain (go on PATH) for the orchestrator tests and the agent CLI build.
set -uo pipefail
cd "$(dirname "$0")/.."
rc=0
echo "== go vet";                                 go vet ./... || rc=1
echo "== orchestrator + CLI (go test, fake openshell)"; go test -race -count=1 -timeout 15m ./... || rc=1
echo "== CLI sync-back (bash, against bin/tqt-agent)"
CGO_ENABLED=0 go build -o bin/tqt-agent ./cmd/agent && bash tests/test_sync.sh || rc=1
echo "== harness (node --test, local pi + fake LLM)"; bash tests/harness/run.sh || rc=1
exit $rc
