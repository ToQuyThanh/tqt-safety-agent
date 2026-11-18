#!/usr/bin/env bash
# Self-contained tests for the sync step of ./agent (sync_back). No docker, no LLM:
# every test builds a fake results/tasks/<id>/{input,work,changes.txt} tree in a temp dir.
#
#   bash tests/test_sync.sh                     run all tests (PASS/FAIL per test)
#   bash tests/test_sync.sh --bench [AGENT] [N] time a sync of N changes.txt rows (default 10000)
#   bash tests/test_sync.sh --attack-c1 [AGENT] run the C1 forged-row attack against AGENT
#
# AGENT defaults to ./agent; pass another copy (e.g. `git show main:agent > /tmp/old`) to
# compare. Alternate copies are run from a temp dir whose results/ is the fake tree.
set -u
ROOT=$(cd "$(dirname "$0")/.." && pwd)
AGENT=${AGENT:-$ROOT/bin/tqt-agent}
ID=0123456789ab
TMP=$(mktemp -d "${TMPDIR:-/tmp}/test_sync.XXXXXX")
trap 'chmod -R u+w "$TMP" 2>/dev/null; rm -rf "$TMP"' EXIT

# ------------------------------------------------------------------ helpers
# new_case NAME: fresh tree; sets C (case dir), I (input/), W (work/), WS (--workspace)
new_case() {
  C="$TMP/$1"; I="$C/res/tasks/$ID/input"; W="$C/res/tasks/$ID/work"; WS="$C/ws"
  mkdir -p "$I" "$W" "$WS"
}
put()   { mkdir -p "$(dirname "$1")" && printf '%s' "$2" > "$1"; }  # put FILE CONTENT
rows()  { printf "$@" > "$C/res/tasks/$ID/changes.txt"; }           # rows FORMAT [ARGS]
sync_case() { AGENT_RESULTS_DIR="$C/res" "$AGENT" sync "$ID" "$WS" > "$C/out" 2>&1; RC=$?; }

ok=1
bad()       { echo "    FAIL: $*"; ok=0; }
has()       { [ -f "$1" ] && [ ! -L "$1" ] && [ "$(cat "$1")" = "$2" ] || bad "$1 should contain '$2'"; }
gone()      { { [ ! -e "$1" ] && [ ! -L "$1" ]; } || bad "$1 should not exist"; }
rc_is()     { [ "$RC" = "$1" ] || bad "exit code $RC, expected $1"; }
out_has()   { grep -qF -- "$1" "$C/out" || bad "output lacks '$1'"; }

# fake docker on PATH for run/chat tests: emulates the orchestrator for one task.
# FAKE_MODE: clean | conflict | fail | taskfail | nochanges | live. `stage` records the
# uploaded tar listing in FAKE_UPLOAD; every call appends its arguments to FAKE_ARGS.
# `chat --live` writes live/000000 (base), live/000001 (agent) + .changes and live/DONE.
make_fake_docker() {
  mkdir -p "$TMP/fakebin"
  cat > "$TMP/fakebin/docker" <<'EOF'
#!/usr/bin/env bash
id=""; prev=""; sub=""; live=0
for a in "$@"; do
  [ "$prev" = --task-id ] && id=$a; prev=$a
  case $a in stage|run|chat) [ -z "$sub" ] && sub=$a ;; --live) live=1 ;; esac
done
printf '%s\n' "$*" >> "$FAKE_ARGS"
[ -n "$id" ] || exit 99
t="$FAKE_RESULTS/tasks/$id"
if [ "$sub" = stage ]; then
  mkdir -p "$t/input"; tar -tf - > "$FAKE_UPLOAD" 2>/dev/null; : > "$t/.staged"; exit 0
fi
case " $* " in *" --input-tar "*) exit 98 ;; esac  # the wrapper must stage instead
mkdir -p "$t/input" "$t/work"
printf base > "$t/input/f.txt"; printf agent > "$t/work/f.txt"
case $FAKE_MODE in
  clean|conflict|taskfail) printf 'M\tf.txt\n' > "$t/changes.txt" ;;
  fail) printf 'A\t../escape\n' > "$t/changes.txt" ;;
  nochanges|live) ;;
esac
if [ $live -eq 1 ]; then
  L=$t/live; mkdir -p "$L/000000" "$L/000001"
  printf base > "$L/000000/f.txt"; printf agent > "$L/000001/f.txt"
  printf 'M\tf.txt\n' > "$L/000001.changes"; echo 1 > "$L/DONE"
fi
if [ "$FAKE_MODE" = progress ]; then  # status.json as the orchestrator writes it (issue #14)
  st() { printf '{\n  "id": "%s",\n  "status": "%s",\n  "state": "%s",\n  "progress": {\n    "elapsed_s": %s,\n    "line": "%s"\n  }\n}\n' \
           "$id" "$1" "$2" "$3" "$4" > "$t/status.json.tmp" && mv "$t/status.json.tmp" "$t/status.json"; }
  st running running 1.2 "turn 1: running bash | turns 1, tool calls 1"; sleep 0.6
  st running retrying 63.0 "retrying (1/3) in 2s: 429 quota | turns 1, retries 1"; sleep 0.6
  st "done" "done" 65 "done | turns 1"; printf '{\n  "status": "done"\n}\n'
fi
[ "$FAKE_MODE" = taskfail ] && exit 1
exit 0
EOF
  chmod +x "$TMP/fakebin/docker"
}
# run_case MODE ARGS...: ./agent run with the fake docker; agent copied next to a fake results/
# chat_case MODE ARGS...: same for ./agent chat
run_case()  { agent_case run "$@"; }
chat_case() { agent_case chat "$@"; }
agent_case() {
  local cmd=$1 mode=$2; shift 2
  mkdir -p "$C/bin/results"; cp "$AGENT" "$C/bin/agent"
  FAKE_MODE=$mode FAKE_RESULTS="$C/bin/results" FAKE_UPLOAD="$C/uploaded.txt" FAKE_ARGS="$C/args.txt" \
    AGENT_LIVE_INTERVAL=0.1 AGENT_PROGRESS_INTERVAL=0.1 PATH="$TMP/fakebin:$PATH" "$C/bin/agent" "$cmd" "prompt" "$@" > "$C/out" 2>&1 < /dev/null
  RC=$?
}
last_id() { sed -n 's/.*--task-id \([0-9a-f]*\).*/\1/p' "$C/args.txt" | tail -1; }

# ------------------------------------------------------------------ tests
t_P1_run_prints_progress_before_result() {
  new_case p1
  run_case progress
  rc_is 0
  out_has "[00:01] running  turn 1: running bash | turns 1, tool calls 1"
  out_has "[01:03] retrying retrying (1/3) in 2s: 429 quota"
  local a b
  a=$(grep -n "retrying (1/3)" "$C/out" | head -1 | cut -d: -f1)
  b=$(grep -n '"status": "done"' "$C/out" | head -1 | cut -d: -f1)
  { [ -n "$a" ] && [ -n "$b" ] && [ "$a" -lt "$b" ]; } || bad "progress should come before the final status (lines $a, $b)"
  grep -q '^\[.*\] done' "$C/out" && bad "run must not print a progress line for the final state"
  AGENT_PROGRESS=0 run_case progress
  grep -q 'retrying (1/3)' "$C/out" && bad "AGENT_PROGRESS=0 should silence progress"
  return 0
}

t_P2_status_follow() {
  new_case p2
  local d="$C/bin/results/tasks/$ID" pid n=0
  mkdir -p "$d"; cp "$AGENT" "$C/bin/agent"
  # the prompt holds an escaped look-alike of the state key: only the real key counts
  printf '{\n  "status": "running",\n  "state": "queued",\n  "prompt": "x\\n  \\"state\\": \\"done\\"",\n  "progress": {\n    "elapsed_s": 0.4,\n    "line": "queued"\n  }\n}\n' > "$d/status.json"
  AGENT_PROGRESS_INTERVAL=0.1 "$C/bin/agent" status "$ID" --follow > "$C/out" 2>&1 & pid=$!
  sleep 0.5
  printf '{\n  "status": "done",\n  "state": "done",\n  "progress": {\n    "elapsed_s": 75.9,\n    "line": "done | turns 2"\n  }\n}\n' > "$d/status.json"
  while kill -0 $pid 2>/dev/null && [ $n -lt 50 ]; do sleep 0.1; n=$((n + 1)); done
  if kill -0 $pid 2>/dev/null; then kill $pid; bad "--follow did not stop at a final state"; fi
  out_has "[00:00] queued   queued"; out_has "[01:15] done     done | turns 2"; out_has "status: done"
  # without --follow: status.json printed as is (existing consumers)
  "$C/bin/agent" status "$ID" > "$C/out2" 2>&1 || bad "status exit code"
  cmp -s "$C/out2" "$d/status.json" || bad "plain status should print status.json as is"
}

t_C1_newline_row_cannot_delete() {
  new_case c1
  put "$I/README.md" keep; put "$W/README.md" keep; put "$WS/README.md" keep
  put "$W/x" x; printf x > "$W/x"$'\n'"D"$'\t'"README.md"
  rows 'A\tx\nA\tx\nD\tREADME.md\n'   # what files "x" + "x\nD\tREADME.md" used to produce
  sync_case
  has "$WS/README.md" keep; has "$WS/x" x; rc_is 4; out_has "D README.md refused"
}

t_C1_cr_and_tab_rows_refused() {
  new_case c1b
  put "$W/a"$'\r' x; put "$W/b"$'\t'"c" y; put "$W/ok" z
  rows 'A\ta\r\nA\tb\tc\nA\tok\nbogus\nX\tok\n'
  sync_case
  gone "$WS/a"$'\r'; gone "$WS/b"$'\t'"c"; has "$WS/ok" z; rc_is 4
  out_has "control character"; out_has "no TAB"; out_has "bad op 'X'"
}

t_C2_dotdot_and_absolute_rows_refused() {
  new_case c2
  put "$C/res/tasks/$ID/escape" evil   # what work/../escape resolves to
  put "$W/a/b" x
  rows 'A\t../escape\nA\t/etc/evil\nA\ta/./b\nA\ta//b\nA\ta/b/\nA\t.\n'
  sync_case
  gone "$C/escape"; gone "$WS/a"; rc_is 4; out_has "bad path component '..'"; out_has "absolute path"
}

t_C2_symlink_parent_not_followed() {
  new_case c2s
  put "$C/outside/f" orig; put "$C/outside/g" same
  ln -s "$C/outside" "$WS/lnk"
  put "$I/lnk/f" orig; put "$W/lnk/f" new; put "$I/lnk/g" same
  rows 'M\tlnk/f\nD\tlnk/g\nA\tlnk/h\n'; put "$W/lnk/h" h
  sync_case
  has "$C/outside/f" orig; has "$C/outside/g" same; gone "$C/outside/h"; rc_is 4
  out_has "parent directory is a symlink"
}

t_C2_symlink_dst_not_written_through() {
  new_case c2d
  put "$C/outside/target" secret; ln -s "$C/outside/target" "$WS/f"
  put "$I/f" a; put "$W/f" b
  ln -s "$C/outside/target2" "$WS/f.agent-$ID"   # planted symlink at the conflict-copy name
  rows 'M\tf\n'
  sync_case
  has "$C/outside/target" secret; gone "$C/outside/target2"; [ -L "$WS/f" ] || bad "f should stay a symlink"
  has "$WS/f.agent-$ID" b; rc_is 3
}

t_C3_failure_does_not_abort() {
  new_case c3
  put "$I/ro.txt" base; put "$W/ro.txt" new; put "$WS/ro.txt" base; chmod 444 "$WS/ro.txt"
  put "$W/z.txt" z; put "$W/ lead and trail " s; put "$W/back\\slash" b
  rows 'M\tro.txt\nA\tz.txt\nA\t lead and trail \nA\tback\\slash\n'
  sync_case
  if [ "$(id -u)" -ne 0 ]; then has "$WS/ro.txt" base; rc_is 4; out_has "copy failed"; fi
  has "$WS/z.txt" z; has "$WS/ lead and trail " s; has "$WS/back\\slash" b
  out_has "synced into"
}

t_C5_dir_to_file_swap() {
  new_case c5a
  put "$I/a/x" 1; put "$I/a/y/z" 2; put "$WS/a/x" 1; put "$WS/a/y/z" 2; put "$W/a" F
  rows 'A\ta\nD\ta/x\nD\ta/y/z\n'
  sync_case
  has "$WS/a" F; rc_is 0
}

t_C5_file_to_dir_swap() {
  new_case c5b
  put "$I/a" 1; put "$WS/a" 1; put "$W/a/x" X
  rows 'A\ta/x\nD\ta\n'
  sync_case
  has "$WS/a/x" X; rc_is 0
}

t_C5_swap_with_local_edits_is_conflict() {
  new_case c5c
  put "$I/a/x" 1; put "$WS/a/x" 1; put "$WS/a/local" mine; put "$W/a" F
  put "$I/b" 1; put "$WS/b" changed; put "$W/b/x" X
  rows 'A\ta\nD\ta/x\nA\tb/x\nD\tb\n'
  sync_case
  has "$WS/a/local" mine; gone "$WS/a/x"; has "$WS/a.agent-$ID" F
  has "$WS/b" changed; rc_is 3
}

t_C6_input_name_clash_fails_fast() {
  new_case c6
  put "$WS/spec.md" mine; put "$C/other/spec.md" input
  run_case clean --workspace "$WS" --input "$C/other/spec.md"
  rc_is 2; out_has "clashes with"; [ ! -e "$C/uploaded.txt" ] || bad "docker was called"
  run_case clean --input "$C/other/spec.md" --input "$C/other/spec.md"
  rc_is 2; out_has "share the name"
}

t_C8_local_delete_not_resurrected() {
  new_case c8
  put "$I/f" 1; put "$W/f" 2; put "$I/d/g" 1; put "$W/d/g" 2
  rows 'M\td/g\nM\tf\n'
  sync_case
  gone "$WS/f"; has "$WS/f.agent-$ID" 2; gone "$WS/d"; rc_is 3; out_has "not recreated"
}

t_C9_exit_codes() {
  new_case c9
  put "$WS/f.txt" base; run_case clean --workspace "$WS";     rc_is 0; has "$WS/f.txt" agent
  put "$WS/f.txt" mine; run_case conflict --workspace "$WS";  rc_is 3
  put "$WS/f.txt" base; run_case fail --workspace "$WS";      rc_is 4; gone "$C/escape"
  put "$WS/f.txt" mine; run_case taskfail --workspace "$WS";  rc_is 1
  run_case nochanges --workspace "$WS";                       rc_is 4
  new_case c9s; put "$I/f" 1; put "$W/f" 2; put "$WS/f" 1; rows 'M\tf\n'
  sync_case; rc_is 0
}

t_C11_many_rows() {
  new_case c11; local n=2000 i s
  for ((i = 0; i < n; i++)); do
    [ $((i % 100)) -eq 0 ] && mkdir -p "$W/d$((i / 100))"
    printf %s "$i" > "$W/d$((i / 100))/f$i"; printf 'A\td%s/f%s\n' $((i / 100)) "$i"
  done > "$C/res/tasks/$ID/changes.txt"
  s=$SECONDS; sync_case
  rc_is 0; has "$WS/d19/f1999" 1999; out_has "$n applied"
  echo "    ($n rows in $((SECONDS - s))s)"
}

t_C12_conflict_copies_not_uploaded() {
  new_case c12; local mode
  put "$WS/f.txt" base; put "$WS/f.txt.agent-$ID" old; put "$WS/f.txt.agent-notes" keep
  for mode in plain git; do
    if [ $mode = git ]; then git -C "$WS" init -q 2>/dev/null || { bad "git init failed"; continue; }; fi
    run_case clean --workspace "$WS"
    grep -q "agent-$ID" "$C/uploaded.txt" && bad "$mode: conflict copy uploaded"
    grep -q "f.txt.agent-notes" "$C/uploaded.txt" || bad "$mode: f.txt.agent-notes not uploaded"
    put "$WS/f.txt" base
  done
}

t_C13_sync_apply_explicit_dirs() {
  new_case c13; local B="$C/snap/b" N="$C/snap/n"
  put "$B/f" 1; put "$N/f" 2; put "$B/gone" g; put "$N/new" n
  put "$WS/f" 1; put "$WS/gone" g
  printf 'M\tf\nD\tgone\nA\tnew\n' > "$C/rows"
  "$AGENT" _sync-apply "$B" "$N" "$C/rows" "$WS" "$ID" > "$C/out" 2>&1; RC=$?
  rc_is 0; has "$WS/f" 2; gone "$WS/gone"; has "$WS/new" n; out_has "3 applied"
  # bad rows are reported with the rows file's name; skip names are honoured
  put "$N/skip/x" s; printf 'A\tskip/x\nbogus\n' > "$C/rows2"
  "$AGENT" _sync-apply "$B" "$N" "$C/rows2" "$WS" "$ID" skip > "$C/out" 2>&1; RC=$?
  rc_is 4; gone "$WS/skip"; out_has "rows2 row 2 refused: no TAB"; out_has "1 --input files not synced"
}

t_C14_git_rows_refused() {
  new_case c14
  put "$W/.git/config" evil; put "$W/repo/.git/HEAD" evil; put "$W/a.git/x" ok; put "$W/.gitignore" ok
  put "$I/sub/.git/index" i; put "$WS/sub/.git/index" i
  rows 'A\t.git/config\nA\trepo/.git/HEAD\nD\tsub/.git/index\nA\ta.git/x\nA\t.gitignore\n'
  sync_case
  gone "$WS/.git"; gone "$WS/repo"; has "$WS/sub/.git/index" i
  has "$WS/a.git/x" ok; has "$WS/.gitignore" ok; rc_is 4; out_has ".git path component"
}

t_C15_live_sequence() {
  new_case c15; local L="$C/res/tasks/$ID/live" n=0 pid
  mkdir -p "$L/000000" "$L/000001"
  put "$L/000000/f" base; put "$L/000000/h" del
  put "$L/000001/f" base; put "$L/000001/g" g1; printf 'A\tg\nD\th\n' > "$L/000001.changes"
  put "$WS/f" base; put "$WS/h" del
  AGENT_RESULTS_DIR="$C/res" AGENT_LIVE_INTERVAL=0.1 AGENT_LIVE_DRAIN=20 \
    "$AGENT" _live-sync "$ID" "$WS" > "$C/out" 2>&1 &
  pid=$!
  while [ ! -f "$WS/g" ] && [ $n -lt 100 ]; do sleep 0.1; n=$((n + 1)); done
  sleep 0.3  # let the loop finish removing the applied base
  has "$WS/g" g1; gone "$WS/h"; gone "$L/000000"; gone "$L/000000.changes"
  put "$WS/f" mine                                   # user edit between snapshots
  mkdir -p "$L/.tmp-000002"; put "$L/.tmp-000002/f" v2; put "$L/.tmp-000002/g" g2
  printf 'M\tf\nM\tg\n' > "$L/000002.changes"; mv "$L/.tmp-000002" "$L/000002"
  echo 000002 > "$L/DONE"
  wait "$pid"; RC=$?
  rc_is 3; has "$WS/f" mine; has "$WS/f.agent-$ID" v2; has "$WS/g" g2
  gone "$L"; out_has "2 snapshots, 3 applied, 1 conflicts, 0 failed"
  grep -qF "changed locally too" "$C/res/tasks/$ID/live-sync.log" || bad "log lacks the conflict"
}

t_C18_live_push() {
  new_case c18; local L="$C/res/tasks/$ID/live" P="$C/res/tasks/$ID/push" n=0 pid
  mkdir -p "$L/000000"
  put "$L/000000/f" base; put "$L/000000/h" h0; put "$L/000000/keep" k; put "$L/000000/x.log" l0
  put "$WS/f" base; put "$WS/h" h0; put "$WS/keep" k; put "$WS/x.log" l0; put "$WS/.gitignore" '*.log'
  git -C "$WS" init -q
  AGENT_RESULTS_DIR="$C/res" AGENT_LIVE_INTERVAL=0.1 AGENT_LIVE_DRAIN=20 \
    "$AGENT" _live-sync "$ID" "$WS" inp > "$C/out" 2>&1 &
  pid=$!
  while [ ! -d "$C/res/tasks/$ID/.push-scan" ] && [ $n -lt 100 ]; do sleep 0.1; n=$((n + 1)); done
  sleep 0.3                                          # edits must be newer than the first stamp
  put "$WS/f" mine; put "$WS/sub/n.txt" n; rm "$WS/h"; put "$WS/x.log" l1
  put "$WS/f.agent-$ID" copy; put "$WS/node_modules/m.js" m; put "$WS/inp/i" i
  n=0; while [ ! -d "$P/000001" ] && [ $n -lt 100 ]; do sleep 0.1; n=$((n + 1)); done
  [ -d "$P/000001" ] || bad "no push batch"
  [ "$(LC_ALL=C sort "$P/000001/rows" | tr '\t\n' ' |')" = "A sub/n.txt|D h|M f|" ] \
    || bad "rows: $(tr '\t\n' ' |' < "$P/000001/rows")"
  has "$P/000001/new/f" mine; has "$P/000001/base/f" base; has "$P/000001/new/sub/n.txt" n
  has "$P/000001/base/h" h0; gone "$P/000001/new/h"; gone "$P/000001/base/sub"
  printf 'ok\tf\nok\tsub/n.txt\nconflict\th\n' > "$P/000001.result"; rm -rf "$P/000001"
  n=0; while ! grep -qF "pushed batch 000001" "$C/res/tasks/$ID/live-sync.log" 2>/dev/null && [ $n -lt 100 ]; do
    sleep 0.1; n=$((n + 1)); done
  sleep 0.3
  [ -d "$P/000002" ] && bad "unchanged files were pushed again"
  put "$WS/f" mine2                                   # edited again before the echo arrives
  mkdir -p "$L/.tmp-000001"; put "$L/.tmp-000001/f" mine; put "$L/.tmp-000001/h" h0
  put "$L/.tmp-000001/keep" k; put "$L/.tmp-000001/x.log" l0; put "$L/.tmp-000001/sub/n.txt" n
  printf 'f\nsub/n.txt\n' > "$L/000001.echo"; printf 'M\tf\nA\tsub/n.txt\n' > "$L/000001.changes"
  mv "$L/.tmp-000001" "$L/000001"; echo 000001 > "$L/DONE"
  wait "$pid"; RC=$?
  rc_is 0; has "$WS/f" mine2; gone "$WS/f.agent-$ID.agent-$ID"; has "$WS/sub/n.txt" n; gone "$WS/h"
  [ "$(cat "$WS/f.agent-$ID")" = copy ] || bad "conflict copy changed"
  gone "$P"; gone "$C/res/tasks/$ID/.push-scan"
  out_has "1 snapshots, 0 applied, 0 conflicts, 0 failed; 2 of your edits sent to the agent"
  grep -qF "h: changed in the sandbox too" "$C/res/tasks/$ID/live-sync.log" || bad "log lacks the push conflict"
  grep -qF "2 of your own edits" "$C/res/tasks/$ID/live-sync.log" || bad "log lacks the echo count"
}

t_C16_live_not_drained() {
  new_case c16; local L="$C/res/tasks/$ID/live"
  mkdir -p "$L/000000"                               # no DONE: the orchestrator died
  AGENT_RESULTS_DIR="$C/res" AGENT_LIVE_INTERVAL=0.1 AGENT_LIVE_DRAIN=1 \
    "$AGENT" _live-sync "$ID" "$WS" > "$C/out" 2>&1; RC=$?
  rc_is 4; out_has "did not finish"; [ -d "$L/000000" ] || bad "live/ should be kept"
}

t_C17_chat_live_and_resume() {
  new_case c17; local id1 t
  put "$WS/f.txt" base
  chat_case live --workspace "$WS"
  rc_is 0; has "$WS/f.txt" agent; out_has "live sync into $WS: 1 snapshots, 1 applied"
  grep -q -- "chat prompt.*--live" "$C/args.txt" || bad "chat not called with --live"
  grep -q -- "stage --task-id" "$C/args.txt" || bad "workspace not staged"
  id1=$(last_id); t="$C/bin/results/tasks/$id1"
  has "$t/workspace.path" "$WS"; gone "$t/live"; [ -f "$t/live-sync.log" ] || bad "no live-sync.log"
  [ -e "$C/bin/results/.incoming" ] && bad "results/.incoming was created"
  : > "$C/args.txt"
  chat_case live --resume "$id1"
  rc_is 0; out_has "resuming $id1 with --workspace $WS"
  grep -q -- "--resume $id1 .*--live" "$C/args.txt" || bad "--resume/--live not passed"
  : > "$C/args.txt"
  chat_case live --no-sync --workspace "$WS"
  rc_is 0; grep -q -- "--live" "$C/args.txt" && bad "--no-sync chat got --live"
  run_case clean --resume "../x"; rc_is 2
}

# ------------------------------------------------------------------ modes
attack_c1() {  # attack_c1 AGENTFILE: before/after evidence for C1
  new_case attack; mkdir -p "$C/bin"; cp "$1" "$C/bin/agent"; ln -s "$C/res" "$C/bin/results"
  put "$I/README.md" "important notes"; put "$W/README.md" "important notes"
  put "$WS/README.md" "important notes"
  put "$W/x" x; printf x > "$W/x"$'\n'"D"$'\t'"README.md"
  printf 'A\tx\nA\tx\nD\tREADME.md\n' > "$C/res/tasks/$ID/changes.txt"
  echo "# agent created files 'x' and \$'x\\nD\\tREADME.md'; changes.txt (cat -A) reads:"
  cat -A "$C/res/tasks/$ID/changes.txt"
  echo "# workspace before sync: $(cd "$WS" && ls | tr "\n" " ")"
  "$C/bin/agent" sync "$ID" "$WS" 2>&1; echo "# exit code: $?"
  echo "# workspace after sync:  $(cd "$WS" && ls | tr "\n" " ")"
  if [ -e "$WS/README.md" ]; then echo "RESULT: README.md kept"; else echo "RESULT: README.md DELETED"; fi
}

bench() {  # bench AGENTFILE N: N rows = 50% A (new files), 40% M (unchanged locally), 10% D
  local n=$2 i d s
  new_case bench; mkdir -p "$C/bin"; cp "$1" "$C/bin/agent"; ln -s "$C/res" "$C/bin/results"
  for ((i = 0; i < n; i++)); do
    d=d$((i / 100))
    if [ $((i % 100)) -eq 0 ]; then mkdir -p "$W/$d" "$I/$d" "$WS/$d"; fi
    case $((i % 10)) in
      0|1|2|3|4) printf %s "$i" > "$W/$d/f$i"; printf 'A\t%s/f%s\n' "$d" "$i" ;;
      5|6|7|8) printf b > "$I/$d/f$i"; printf b > "$WS/$d/f$i"; printf n > "$W/$d/f$i"
               printf 'M\t%s/f%s\n' "$d" "$i" ;;
      9) printf b > "$I/$d/f$i"; printf b > "$WS/$d/f$i"; printf 'D\t%s/f%s\n' "$d" "$i" ;;
    esac
  done > "$C/res/tasks/$ID/changes.txt"
  s=$(date +%s.%N)
  "$C/bin/agent" sync "$ID" "$WS" > "$C/out" 2>&1; local rc=$?
  echo "rows=$n seconds=$(awk -v a="$s" -v b="$(date +%s.%N)" 'BEGIN { printf "%.1f", b - a }') rc=$rc"
  echo "  $(tail -1 "$C/out" | sed "s|$TMP/||")"
}

case ${1:-} in
  --bench)     bench "${2:-$AGENT}" "${3:-10000}"; exit ;;
  --attack-c1) attack_c1 "${2:-$AGENT}"; exit ;;
esac

make_fake_docker
fails=0; total=0
for t in $(declare -F | awk '$3 ~ /^t_/ { print $3 }'); do
  ok=1; total=$((total + 1))
  "$t"
  if [ $ok -eq 1 ]; then echo "PASS $t"; else echo "FAIL $t"; fails=$((fails + 1)); sed 's/^/      | /' "$C/out" 2>/dev/null | head -20; fi
done
echo "$((total - fails))/$total passed"
[ $fails -eq 0 ]
