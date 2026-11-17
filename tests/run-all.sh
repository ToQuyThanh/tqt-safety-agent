#!/usr/bin/env bash
# Run every offline test suite (no Docker, no LLM calls). Exit non-zero if any fails.
set -uo pipefail
cd "$(dirname "$0")/.."
rc=0
echo "== orchestrator (unittest, fake openshell)"; python3 -m unittest tests/test_orchestrator.py || rc=1
echo "== CLI sync-back (bash)";                   bash tests/test_sync.sh || rc=1
echo "== harness (node --test, local pi + fake LLM)"; bash tests/harness/run.sh || rc=1
exit $rc
