// Package workspace moves workspaces between the orchestrator and a sandbox: pulls
// (full and incremental) into results/tasks/<id>/work, changes.txt / changes.patch,
// and the live snapshots + push batches of `chat --live`.
package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/trace"
)

// Puller pulls sandbox dirs into local dirs.
type Puller struct {
	Shell       *openshell.Shell
	OpTimeout   time.Duration
	XferTimeout time.Duration
}

// note is a pull progress/failure line: to the trace stream, or only to log when
// quiet (chat mirror: pi's TUI owns the terminal, any print lands in its input box).
func note(msg, log string, quiet bool) {
	if quiet && log != "" {
		_ = fsx.AppendLine(log, msg)
		return
	}
	trace.Printf("%s", msg)
}

// errSink is where tar warnings and failures go: the log, or a temp file whose tail
// is shown on stderr when the pull fails.
type errSink struct {
	f   *os.File
	log string
}

func openSink(log string) (*errSink, error) {
	if log != "" {
		f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		return &errSink{f: f, log: log}, err
	}
	f, err := os.CreateTemp("", "pull-err-")
	if err == nil {
		os.Remove(f.Name()) // unlinked: gone when closed
	}
	return &errSink{f: f}, err
}

func (e *errSink) close(failed bool) {
	if failed && e.log == "" {
		if _, err := e.f.Seek(0, io.SeekStart); err == nil {
			data, _ := io.ReadAll(e.f)
			if len(data) > 2000 {
				data = data[len(data)-2000:]
			}
			os.Stderr.Write(bytes.ToValidUTF8(data, []byte("�")))
		}
	}
	e.f.Close()
}

// prepare recovers from a pull that died between the two renames and returns a fresh tmp dir.
func prepare(dest string) (tmp, old string, err error) {
	old = filepath.Join(filepath.Dir(dest), "."+filepath.Base(dest)+".old")
	if !fsx.Lexists(dest) && fsx.Lexists(old) {
		if err := os.Rename(old, dest); err != nil {
			return "", "", err
		}
	}
	tmp = filepath.Join(filepath.Dir(dest), "."+filepath.Base(dest)+".tmp")
	os.RemoveAll(tmp)
	return tmp, old, os.MkdirAll(tmp, 0o755)
}

func swapIn(tmp, dest, old string) error {
	os.RemoveAll(old)
	if fsx.Lexists(dest) {
		if err := os.Rename(dest, old); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	os.RemoveAll(old)
	return nil
}

func excludeArgs() string {
	parts := make([]string, len(fsx.PullExcludes))
	for i, d := range fsx.PullExcludes {
		parts[i] = "--exclude=" + d
	}
	return strings.Join(parts, " ")
}

// untar starts the local GNU tar that extracts a sandbox stream into dir. Extraction
// stays with GNU tar on purpose: the stream is untrusted, and tar's member checks
// (no "..", delayed symlinks) are what protects results/.
func untar(ctx context.Context, dir string, stdin *os.File, stderr *os.File) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "tar", "-C", dir, "--no-same-owner", "-xf", "-")
	cmd.Stdin, cmd.Stderr = stdin, stderr
	return cmd
}

// PullDir mirrors a sandbox dir into dest via a tar stream. Extracts into a temp dir and
// swaps it in, so dest is never half-written and files deleted in the sandbox
// disappear here too. Unreadable or changing files are skipped (tar warnings, appended
// to log), not fatal. Returns false on failure (dest is then left untouched).
func (p *Puller) PullDir(ctx context.Context, name, dest, src, log string, quiet bool) bool {
	tmp, old, err := prepare(dest)
	if err != nil {
		note(fmt.Sprintf("+ pull %s:%s failed: %v", name, src, err), log, quiet)
		return false
	}
	// GNU tar rc 1 = "some files changed while read": the archive is still complete.
	script := fmt.Sprintf(`tar -C "%s" %s --ignore-failed-read --warning=no-file-changed -cf - .; rc=$?; [ $rc -eq 1 ] && rc=0; exit $rc`,
		src, excludeArgs())
	ok := p.stream(ctx, name, script, log, func(r *os.File, errf *os.File) error {
		return runUntar(ctx, tmp, r, errf, p.XferTimeout)
	})
	if !ok {
		note(fmt.Sprintf("+ pull %s:%s failed", name, src), log, quiet)
		os.RemoveAll(tmp)
		return false
	}
	if err := swapIn(tmp, dest, old); err != nil {
		note(fmt.Sprintf("+ pull %s:%s failed: %v", name, src, err), log, quiet)
		return false
	}
	return true
}

func runUntar(ctx context.Context, dir string, r, errf *os.File, timeout time.Duration) error {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := untar(tctx, dir, r, errf)
	if err := cmd.Run(); err != nil {
		if tctx.Err() != nil {
			return errors.New("timed out")
		}
		return err
	}
	return nil
}

// stream runs script in the sandbox (stdin /dev/null: never read the user's TTY, the
// chat mirror runs beside pi's TUI) and hands its stdout to consume. True when both
// the sandbox side and consume succeeded.
func (p *Puller) stream(ctx context.Context, name, script, log string, consume func(r, errf *os.File) error) bool {
	sink, err := openSink(log)
	if err != nil {
		return false
	}
	failed := true
	defer func() { sink.close(failed) }()
	r, w, err := os.Pipe()
	if err != nil {
		return false
	}
	// Bounds the header/list reads too: the sandbox side is killed on timeout.
	xctx, cancel := context.WithTimeout(ctx, p.XferTimeout)
	defer cancel()
	exp := exec.CommandContext(xctx, p.Shell.Bin, p.Shell.ExecArgs(name, []string{"--no-tty"}, "sh", "-c", script)[1:]...)
	exp.Stdout, exp.Stderr = w, sink.f
	if err := exp.Start(); err != nil {
		r.Close()
		w.Close()
		fmt.Fprintf(sink.f, "pull %s: %v\n", name, err)
		return false
	}
	w.Close()
	cerr := consume(r, sink.f)
	r.Close() // a consumer that stopped early must not leave the sandbox side blocked
	done := make(chan error, 1)
	go func() { done <- exp.Wait() }()
	var werr error
	select {
	case werr = <-done:
	case <-time.After(p.OpTimeout):
		_ = exp.Process.Kill()
		werr = <-done
		fmt.Fprintf(sink.f, "pull %s timed out\n", name)
	}
	if cerr != nil {
		fmt.Fprintf(sink.f, "pull %s:%s: %v\n", name, "stream", cerr)
		return false
	}
	if werr != nil {
		return false
	}
	failed = false
	return true
}

// ---- incremental workspace pull
//
// Sandbox side: generation <gen> = /sandbox/.pull/<gen>.stamp (touched before scanning)
// + <gen>.list (NUL-separated, sorted ./paths of files, symlinks and dirs, PullExcludes
// pruned). A pull "since S" sends only paths whose ctime is newer than S.stamp (ctime
// cannot be set by touch / cp -p) or that are missing from S.list (renamed dirs keep
// their files' ctime). Stdout: "<mode> <list bytes> <changed bytes>\n", the new list,
// the changed list, then a tar of the changed paths. mode=full when S's state is
// missing (or S < 0): everything is sent. Only S's and the new gen's files are kept.

func findSelect() string {
	names := make([]string, len(fsx.PullExcludes))
	for i, d := range fsx.PullExcludes {
		names[i] = "-name '" + d + "'"
	}
	return `\( ` + strings.Join(names, " -o ") + ` \) -prune -o \( -type f -o -type l -o -type d \)`
}

// PullScript is the sandbox side of generation since+1. emit=false only records the
// new generation (the baseline taken right after the workspace push).
func PullScript(src, state string, since int, emit bool) string {
	sel := findSelect()
	script := fmt.Sprintf(`set -u
W="%s"; S="%s"; since=%d; new=%d
mkdir -p "$S" && cd "$W" || exit 90
for f in "$S"/*; do
  case "${f##*/}" in "$since.stamp"|"$since.list") ;; *) rm -f "$f" ;; esac
done
# Timestamps are coarse (one clock tick): wait a tick so that every change made after
# the scan below has a ctime strictly newer than this stamp.
touch "$S/$new.stamp" && sleep 0.05 || exit 91
find . -mindepth 1 %s -print0 | LC_ALL=C sort -z > "$S/$new.list" || exit 92
`, src, state, since, since+1, sel)
	if !emit {
		return script
	}
	return script + fmt.Sprintf(`mode=full
if [ "$since" -ge 0 ] && [ -f "$S/$since.stamp" ] && [ -f "$S/$since.list" ]; then
  mode=incr
  { find . -mindepth 1 %s -cnewer "$S/$since.stamp" -print0
     LC_ALL=C comm -z -13 "$S/$since.list" "$S/$new.list"; } | LC_ALL=C sort -z -u > "$S/$new.changed" || exit 93
else
  cp "$S/$new.list" "$S/$new.changed" || exit 93
fi
printf '%%s %%s %%s\n' "$mode" "$(wc -c < "$S/$new.list")" "$(wc -c < "$S/$new.changed")" || exit 94
cat "$S/$new.list" "$S/$new.changed" || exit 94
# GNU tar rc 1 = "some files changed while read": the archive is still complete.
tar -C "$W" --ignore-failed-read --warning=no-file-changed --no-recursion --null -T "$S/$new.changed" -cf -
rc=$?; [ $rc -eq 1 ] && rc=0; exit $rc
`, sel)
}

// pullListMax is a sanity cap on the path lists read into memory.
const pullListMax = 256 * 1024 * 1024

type pullError struct{ msg string }

func (e *pullError) Error() string { return e.msg }

func pullErr(format string, args ...any) error { return &pullError{fmt.Sprintf(format, args...)} }

func readHeader(r io.Reader) (mode string, nlist, nchanged int, err error) {
	var line []byte
	b := make([]byte, 1)
	for !bytes.HasSuffix(line, []byte("\n")) {
		n, rerr := r.Read(b)
		if n == 0 || len(line) > 200 {
			if rerr == nil && n == 0 {
				continue
			}
			return "", 0, 0, pullErr("no pull header")
		}
		line = append(line, b[0])
	}
	parts := strings.Fields(string(line))
	if len(parts) != 3 || (parts[0] != "incr" && parts[0] != "full") {
		return "", 0, 0, pullErr("bad pull header %q", truncBytes(line, 80))
	}
	nl, e1 := strconv.Atoi(parts[1])
	nc, e2 := strconv.Atoi(parts[2])
	if e1 != nil || e2 != nil || nl < 0 || nc < 0 {
		return "", 0, 0, pullErr("bad pull header %q", truncBytes(line, 80))
	}
	if nl > pullListMax || nc > pullListMax {
		return "", 0, 0, pullErr("pull lists too large")
	}
	return parts[0], nl, nc, nil
}

func truncBytes(b []byte, n int) []byte {
	if len(b) > n {
		return b[:n]
	}
	return b
}

func readExact(r io.Reader, n int) ([]byte, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, pullErr("stream ended early")
	}
	return buf, nil
}

// listPath turns "./a/b" from the sandbox list into "a/b"; anything that could escape fails.
func listPath(raw []byte) (string, error) {
	if !bytes.HasPrefix(raw, []byte("./")) {
		return "", pullErr("bad list entry %q", truncBytes(raw, 80))
	}
	rel := string(raw[2:])
	if rel == "" {
		return "", pullErr("bad list entry %q", truncBytes(raw, 80))
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return "", pullErr("bad list entry %q", truncBytes(raw, 80))
		}
	}
	return rel, nil
}

// realDir makes sure root/rel is a real directory (no symlink on the way), creating it
// when create; ok caches the dirs already checked.
func realDir(root, rel string, ok map[string]bool, create bool) error {
	if ok[rel] {
		return nil
	}
	parent := path.Dir(rel)
	if parent == "." {
		parent = ""
	}
	if err := realDir(root, parent, ok, create); err != nil {
		return err
	}
	p := filepath.Join(root, filepath.FromSlash(rel))
	st, err := os.Lstat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if !create {
			return pullErr("%s: missing in the previous pull", rel)
		}
		if err := os.Mkdir(p, 0o755); err != nil {
			return err
		}
	case err != nil:
		return err
	case !st.IsDir():
		return pullErr("%s: not a directory", rel)
	}
	ok[rel] = true
	return nil
}

// linkUnchanged fills tmp (which holds the extracted changed paths) with hard links of
// every listed path that did not change, taken from the previous pull. Returns the
// number of paths reused; fails when prev does not match the sandbox's state.
func linkUnchanged(prev, tmp string, listing, changed []byte) (int, error) {
	changedSet := map[string]bool{}
	for _, c := range bytes.Split(changed, []byte{0}) {
		changedSet[string(c)] = true
	}
	tmpOK, prevOK := map[string]bool{"": true}, map[string]bool{"": true}
	reused := 0
	for _, raw := range bytes.Split(listing, []byte{0}) {
		if len(raw) == 0 || changedSet[string(raw)] {
			continue // changed: extracted from the tar (or unreadable there: skipped, as in a full pull)
		}
		rel, err := listPath(raw)
		if err != nil {
			return reused, err
		}
		parent := path.Dir(rel)
		if parent == "." {
			parent = ""
		}
		if err := realDir(tmp, parent, tmpOK, true); err != nil {
			return reused, err
		}
		if err := realDir(prev, parent, prevOK, false); err != nil {
			return reused, err
		}
		src, dst := filepath.Join(prev, filepath.FromSlash(rel)), filepath.Join(tmp, filepath.FromSlash(rel))
		st, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) {
			return reused, pullErr("%s: missing in the previous pull", rel)
		} else if err != nil {
			return reused, err
		}
		if fsx.Lexists(dst) {
			continue
		}
		switch {
		case st.IsDir():
			if err := os.Mkdir(dst, 0o755); err != nil {
				return reused, err
			}
			tmpOK[rel] = true
		case st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0:
			if os.Link(src, dst) != nil { // new name for the same inode (never follows a link)
				if st.Mode()&os.ModeSymlink != 0 {
					to, err := os.Readlink(src)
					if err != nil {
						return reused, err
					}
					if err := os.Symlink(to, dst); err != nil {
						return reused, err
					}
				} else if err := fsx.CopyFile(src, dst, st); err != nil {
					return reused, err
				}
			}
		default:
			continue
		}
		reused++
	}
	return reused, nil
}

// pullGen is one pull since generation since (-1 = full). Returns the new generation,
// or -1 on failure (dest untouched).
func (p *Puller) pullGen(ctx context.Context, name, dest string, since int, log string, quiet bool) int {
	tmp, old, err := prepare(dest)
	if err != nil {
		note(fmt.Sprintf("+ pull %s:%s (since %d) failed: %v", name, workDir, since, err), log, quiet)
		return -1
	}
	script := PullScript(workDir, pullState, since, true)
	var msg string
	ok := p.stream(ctx, name, script, log, func(r, errf *os.File) error {
		mode, nlist, nchanged, err := readHeader(r)
		if err != nil {
			return err
		}
		listing, err := readExact(r, nlist)
		if err != nil {
			return err
		}
		changed, err := readExact(r, nchanged)
		if err != nil {
			return err
		}
		if err := runUntar(ctx, tmp, r, errf, p.XferTimeout); err != nil {
			return err
		}
		if mode == "incr" {
			n, err := linkUnchanged(dest, tmp, listing, changed)
			if err != nil {
				return err
			}
			msg = fmt.Sprintf("+ pull %s: %d changed path(s), %d reused", name, bytes.Count(changed, []byte{0}), n)
		}
		return nil
	})
	if !ok {
		note(fmt.Sprintf("+ pull %s:%s (since %d) failed", name, workDir, since), log, quiet)
		os.RemoveAll(tmp)
		return -1
	}
	if msg != "" {
		note(msg, log, quiet)
	}
	if err := swapIn(tmp, dest, old); err != nil {
		note(fmt.Sprintf("+ pull %s: swap failed: %v", name, err), log, quiet)
		return -1
	}
	return since + 1
}

const (
	workDir   = "/sandbox/work"
	pullState = "/sandbox/.pull"
	// PullStateFile is tasks/<id>/.pull-gen: {"sandbox": name, "gen": last applied gen}.
	PullStateFile = ".pull-gen"
)

func readPullGen(state, name string) int {
	data, err := os.ReadFile(state)
	if err != nil {
		return -1
	}
	var st struct {
		Sandbox string   `json:"sandbox"`
		Gen     *float64 `json:"gen"`
	}
	if json.Unmarshal(data, &st) != nil || st.Sandbox != name || st.Gen == nil ||
		*st.Gen < 0 || *st.Gen != float64(int(*st.Gen)) {
		return -1
	}
	return int(*st.Gen)
}

// WritePullGen records the last applied generation of a sandbox.
func WritePullGen(state, name string, gen int) error {
	data, _ := json.Marshal(map[string]any{"sandbox": name, "gen": gen})
	return fsx.WriteAtomic(state, data, 0o644)
}

// PullWork mirrors /sandbox/work into taskDir/work, transferring only what changed since
// the last applied generation; unchanged files are hard links of the previous pull (so
// they keep sharing inodes with input/). Any problem falls back to a full pull.
// Returns false when even that failed (work/ then left untouched).
func (p *Puller) PullWork(ctx context.Context, name, taskDir, log string, quiet bool) bool {
	dest, state := filepath.Join(taskDir, "work"), filepath.Join(taskDir, PullStateFile)
	since := -1
	if fsx.IsDir(dest) {
		since = readPullGen(state, name)
	}
	gen := -1
	if since >= 0 {
		gen = p.pullGen(ctx, name, dest, since, log, quiet)
		if gen < 0 {
			note(fmt.Sprintf("+ pull %s: incremental pull failed, falling back to a full pull", name), log, quiet)
		}
	}
	if gen < 0 {
		gen = p.pullGen(ctx, name, dest, -1, log, quiet)
	}
	if gen < 0 {
		return false
	}
	if err := WritePullGen(state, name, gen); err != nil {
		note(fmt.Sprintf("+ pull %s: writing %s failed: %v", name, PullStateFile, err), log, quiet)
	}
	return true
}
