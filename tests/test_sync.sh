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
AGENT=$ROOT/agent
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
# FAKE_MODE: clean | conflict | fail | taskfail | nochanges. Records the uploaded tar listing.
make_fake_docker() {
  mkdir -p "$TMP/fakebin"
  cat > "$TMP/fakebin/docker" <<'EOF'
#!/usr/bin/env bash
id=""; prev=""; for a in "$@"; do [ "$prev" = --task-id ] && id=$a; prev=$a; done
[ -n "$id" ] || exit 99
tar -tf - > "$FAKE_UPLOAD" 2>/dev/null
t="$FAKE_RESULTS/tasks/$id"; mkdir -p "$t/input" "$t/work"
printf base > "$t/input/f.txt"; printf agent > "$t/work/f.txt"
case $FAKE_MODE in
  clean|conflict|taskfail) printf 'M\tf.txt\n' > "$t/changes.txt" ;;
  fail) printf 'A\t../escape\n' > "$t/changes.txt" ;;
  nochanges) ;;
esac
[ "$FAKE_MODE" = taskfail ] && exit 1
exit 0
EOF
  chmod +x "$TMP/fakebin/docker"
}
# run_case MODE ARGS...: ./agent run with the fake docker; agent copied next to a fake results/
run_case() {
  local mode=$1; shift
  mkdir -p "$C/bin/results"; cp "$AGENT" "$C/bin/agent"
  FAKE_MODE=$mode FAKE_RESULTS="$C/bin/results" FAKE_UPLOAD="$C/uploaded.txt" \
    PATH="$TMP/fakebin:$PATH" "$C/bin/agent" run "prompt" "$@" > "$C/out" 2>&1
  RC=$?
}

# ------------------------------------------------------------------ tests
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
