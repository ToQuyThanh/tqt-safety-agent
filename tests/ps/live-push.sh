#!/usr/bin/env bash
# PowerShell live-push round trip for agent.ps1 (issue #8), in a pwsh container (needs Docker):
#   docker run --rm -v "$PWD/agent.ps1:/repo/agent.ps1:ro" -v "$PWD/tests/ps:/t:ro" \
#     mcr.microsoft.com/powershell:7.4-ubuntu-22.04 bash /t/live-push.sh
# Not part of tests/run-all.sh (offline, no Docker). Windows PowerShell 5.1 is not covered.
set -u
ID=0123456789ab; C=$(mktemp -d); R=$C/res; T=$R/tasks/$ID; L=$T/live; P=$T/push; WS=$C/ws
put() { mkdir -p "$(dirname "$1")"; printf '%s' "$2" > "$1"; }
fail=0; bad() { echo "FAIL: $*"; fail=1; }
has() { [ "$(cat "$1" 2>/dev/null)" = "$2" ] || bad "$1 should be '$2' (is '$(cat "$1" 2>/dev/null)')"; }
mkdir -p "$L/000000" "$WS"
put "$L/000000/f" base; put "$L/000000/h" h0; put "$L/000000/keep" k
put "$WS/f" base; put "$WS/h" h0; put "$WS/keep" k
cp /repo/agent.ps1 "$C/agent.ps1"
AGENT_RESULTS_DIR=$R AGENT_LIVE_INTERVAL=0.1 pwsh -NoProfile -File "$C/agent.ps1" _live-sync $ID "$WS" $$ inp > "$C/out" 2> "$C/log" &
pid=$!
sleep 4  # pwsh start-up + first round
put "$WS/f" mine; put "$WS/sub/n.txt" n; rm "$WS/h"
put "$WS/f.agent-$ID" copy; put "$WS/node_modules/m.js" m; put "$WS/inp/i" i
n=0; while [ ! -d "$P/000001" ] && [ $n -lt 150 ]; do sleep 0.1; n=$((n + 1)); done
[ -d "$P/000001" ] || bad "no push batch"
rows=$(LC_ALL=C sort "$P/000001/rows" | tr '\t\n' ' |')
[ "$rows" = "A sub/n.txt|D h|M f|" ] || bad "rows: $rows"
has "$P/000001/new/f" mine; has "$P/000001/base/f" base; has "$P/000001/new/sub/n.txt" n; has "$P/000001/base/h" h0
printf 'ok\tf\nok\tsub/n.txt\nconflict\th\n' > "$P/000001.result"; rm -rf "$P/000001"
n=0; while ! grep -qF "pushed batch 000001" "$C/log" && [ $n -lt 150 ]; do sleep 0.1; n=$((n + 1)); done
sleep 0.5
[ -d "$P/000002" ] && bad "unchanged files pushed again"
put "$WS/f" mine2
mkdir -p "$L/.tmp-000001"; put "$L/.tmp-000001/f" mine; put "$L/.tmp-000001/h" h0
put "$L/.tmp-000001/keep" k; put "$L/.tmp-000001/sub/n.txt" n
printf 'f\nsub/n.txt\n' > "$L/000001.echo"; printf 'M\tf\nA\tsub/n.txt\n' > "$L/000001.changes"
mv "$L/.tmp-000001" "$L/000001"; echo 000001 > "$L/DONE"
wait $pid; rc=$?
[ $rc -eq 0 ] || bad "exit $rc"
has "$WS/f" mine2; has "$WS/sub/n.txt" n; [ -e "$WS/h" ] && bad "h came back"
has "$WS/f.agent-$ID" copy
grep -qF "summary: 1 snapshots, 0 applied, 0 conflicts, 0 failed; 2 of your edits sent to the agent" "$C/log" || bad "summary"
grep -qF "h: changed in the sandbox too" "$C/log" || bad "push conflict not logged"
grep -qF "2 of your own edits" "$C/log" || bad "echo count not logged"
if [ $fail -ne 0 ]; then echo "--- log"; cat "$C/log"; echo "--- out"; cat "$C/out"; exit 1; fi
echo "PS LIVE PUSH: PASS"
