#!/usr/bin/env bash
# PowerShell live progress for agent.ps1 (issue #14), in a pwsh container (needs Docker):
#   docker run --rm -v "$PWD/agent.ps1:/repo/agent.ps1:ro" -v "$PWD/tests/ps:/t:ro" \
#     mcr.microsoft.com/powershell:7.4-ubuntu-22.04 bash /t/progress.sh
# Not part of tests/run-all.sh (offline, no Docker). Windows PowerShell 5.1 is not covered.
set -u
ID=0123456789ab; C=$(mktemp -d); T=$C/results/tasks/$ID
fail=0; bad() { echo "FAIL: $*"; fail=1; }
st() {  # st STATUS STATE ELAPSED LINE: status.json as the orchestrator writes it
  printf '{\n  "id": "%s",\n  "status": "%s",\n  "state": "%s",\n  "progress": {\n    "elapsed_s": %s,\n    "line": "%s"\n  }\n}\n' \
    "$ID" "$1" "$2" "$3" "$4" > "$T/status.json.tmp" && mv "$T/status.json.tmp" "$T/status.json"
}
mkdir -p "$T"; cp /repo/agent.ps1 "$C/agent.ps1"
st running running 1.2 "turn 1: running bash | turns 1"

# status --follow: one line per change, then "status: <state>" on stdout
AGENT_PROGRESS_INTERVAL=0.1 pwsh -NoProfile -File "$C/agent.ps1" status $ID --follow > "$C/out" 2> "$C/err" &
pid=$!
sleep 4  # pwsh start-up
st running retrying 63 "retrying (1/3) in 2s: 429 quota | turns 1, retries 1"; sleep 1
st "done" "done" 75.9 "done | turns 1"
n=0; while kill -0 $pid 2>/dev/null && [ $n -lt 100 ]; do sleep 0.1; n=$((n + 1)); done
kill -0 $pid 2>/dev/null && { kill $pid; bad "--follow did not stop at a final state"; }
grep -qF "[00:01] running  turn 1: running bash | turns 1" "$C/err" || bad "no running line"
grep -qF "[01:03] retrying retrying (1/3) in 2s: 429 quota" "$C/err" || bad "no retrying line"
grep -qF "[01:15] done     done | turns 1" "$C/err" || bad "no final line"
grep -qxF "status: done" "$C/out" || bad "no 'status: done' on stdout"

# plain status: status.json as is
pwsh -NoProfile -File "$C/agent.ps1" status $ID > "$C/plain" 2>&1
grep -qF '"state": "done"' "$C/plain" || bad "plain status should print status.json"

# _progress (inside run): stops by itself at a final state, prints nothing for it
st running running 2 "turn 2: waiting for model | turns 2"
sleep 300 & wrapper=$!
AGENT_PROGRESS_INTERVAL=0.1 pwsh -NoProfile -File "$C/agent.ps1" _progress $ID $wrapper > "$C/out2" 2> "$C/err2" &
pid=$!
sleep 4
st "done" "done" 9 "done | turns 2"
n=0; while kill -0 $pid 2>/dev/null && [ $n -lt 100 ]; do sleep 0.1; n=$((n + 1)); done
kill -0 $pid 2>/dev/null && { kill $pid; bad "_progress did not stop at a final state"; }
grep -qF "turn 2: waiting for model" "$C/err2" || bad "_progress printed no line"
grep -qF "] done" "$C/err2" && bad "_progress must not print the final state"
# ... and when the wrapper is gone
st running running 3 "turn 3: waiting for model | turns 3"
AGENT_PROGRESS_INTERVAL=0.1 pwsh -NoProfile -File "$C/agent.ps1" _progress $ID $wrapper > /dev/null 2>&1 &
pid=$!
sleep 4; kill $wrapper
n=0; while kill -0 $pid 2>/dev/null && [ $n -lt 100 ]; do sleep 0.1; n=$((n + 1)); done
kill -0 $pid 2>/dev/null && { kill $pid; bad "_progress did not stop when the wrapper exited"; }

rm -rf "$C"
[ $fail -eq 0 ] && echo "PASS progress.sh"
exit $fail
