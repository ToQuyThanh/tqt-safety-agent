#!/usr/bin/env bash
# agent.ps1 `run` argument handling: one-word prompt, preflight + text output in a console,
# JSON when redirected or with --json / --yes. In a pwsh container (needs Docker); a fake
# `docker` records the orchestrator calls. Run with a TTY (-t) to cover the console branch:
#   docker run --rm -t -v "$PWD/agent.ps1:/repo/agent.ps1:ro" -v "$PWD/tests/ps:/t:ro" \
#     mcr.microsoft.com/powershell:7.4-ubuntu-22.04 bash /t/run-args.sh
# Not part of tests/run-all.sh (offline, no Docker). Windows PowerShell 5.1 is not covered.
set -u
C=$(mktemp -d); mkdir -p "$C/bin"; cp /repo/agent.ps1 "$C/agent.ps1"
printf '#!/bin/sh\nfor a in "$@"; do printf "[%%s]" "$a"; done >> %s/calls\necho >> %s/calls\n' "$C" "$C" > "$C/bin/docker"
chmod +x "$C/bin/docker"
export PATH="$C/bin:$PATH" AGENT_PROGRESS=0
fail=0; bad() { echo "FAIL: $*"; fail=1; }
call() { : > "$C/calls"; (cd "$C" && pwsh -NoProfile -File agent.ps1 "$@"); }
calls() { sed 's/\[--task-id\]\[[0-9a-f]*\]/[--task-id][ID]/' "$C/calls"; }
want() { calls | grep -qxF -- "$1" || bad "missing call: $1 (got: $(calls | tr '\n' ' '))"; }
X='[compose][exec][-T][orchestrator][python][/app/orchestrator.py]'

call run "hello world" > "$C/out" < /dev/null   # redirected: no questions, JSON
want "$X[run][hello world][--task-id][ID]"
[ "$(calls | wc -l)" -eq 1 ] || bad "redirected run should only call run"
call run "hello" --model m --json > "$C/out"
want "$X[run][hello][--model][m][--task-id][ID]"
if [ -t 0 ] && [ -t 1 ]; then
  call run "xin chao" > /dev/tty
  want "[compose][exec][orchestrator][python][/app/orchestrator.py][preflight][xin chao][--task-id][ID][--format][text][--no-color]"
  want "$X[run][xin chao][--task-id][ID][--format][text][--no-color]"
  call run "hi" --yes > /dev/tty
  want "$X[run][hi][--task-id][ID][--format][text][--no-color]"
  calls | grep -q preflight && bad "--yes must skip preflight"
else
  echo "note: no TTY (docker run without -t): console branch not tested"
fi
[ $fail -eq 0 ] && echo "run-args: all passed"
exit $fail
