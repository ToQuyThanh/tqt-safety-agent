#!/usr/bin/env bash
# Runs every harness test (unit + offline pi end-to-end). Exit code != 0 on failure.
# Needs node >= 23.6 (native TypeScript type stripping); e2e tests need `pi` on PATH.
set -euo pipefail
cd "$(dirname "$0")/../.."

node_major=$(node -p 'process.versions.node.split(".")[0]')
if [ "$node_major" -lt 23 ]; then
  echo "node >= 23.6 required (found $(node --version))" >&2
  exit 2
fi
python3 -m json.tool harness/_shared/settings.json >/dev/null
python3 -m json.tool harness/_shared/models.json >/dev/null
node --test --test-concurrency=1 \
  tests/harness/guard.test.mjs \
  tests/harness/subagent-helpers.test.mjs \
  tests/harness/truncation.test.mjs \
  tests/harness/harness-e2e.test.mjs
