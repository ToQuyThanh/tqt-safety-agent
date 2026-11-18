package workspace

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
)

// Live is tasks/<id>/live/ for `chat --live` (applied to --workspace by the agent CLI
// while the chat runs): 000000/ = input/, then <seq>.changes (rows from snapshot seq-1
// to work/) followed by <seq>/ = hard-link snapshot of work/ (a dir's existence means
// its .changes is complete), and DONE = the final seq at chat end. Snapshots are never
// deleted here: the CLI removes the ones it applied.
//
// Pushed = {path: sha256 or "-" (deleted)} of the user's edits written into the sandbox
// by ApplyPushes. A snapshot row that only reflects such an edit is listed in
// <seq>.echo, so the CLI does not write the user's own change back over a newer local
// edit (or report it as a conflict).
type Live struct {
	Dir     string
	Seq     int
	Started bool
	Pushed  map[string]string
}

// NewLive returns the live state of a task dir.
func NewLive(taskDir string) *Live {
	return &Live{Dir: filepath.Join(taskDir, "live"), Pushed: map[string]string{}}
}

func seqName(seq int) string { return fmt.Sprintf("%06d", seq) }

func (l *Live) publish(seq int, src string, rows []Row, withRows bool, echo []string) error {
	name := seqName(seq)
	if len(echo) > 0 {
		var b strings.Builder
		for _, p := range echo {
			b.WriteString(p + "\n")
		}
		if err := replaceFile(filepath.Join(l.Dir, ".tmp-"+name+".echo"), filepath.Join(l.Dir, name+".echo"), b.String()); err != nil {
			return err
		}
	}
	if withRows {
		if err := replaceFile(filepath.Join(l.Dir, ".tmp-"+name+".changes"), filepath.Join(l.Dir, name+".changes"), FormatRows(rows)); err != nil {
			return err
		}
	}
	tmpd := filepath.Join(l.Dir, ".tmp-"+name)
	os.RemoveAll(tmpd)
	if err := fsx.LinkTree(src, tmpd); err != nil {
		return err
	}
	return os.Rename(tmpd, filepath.Join(l.Dir, name))
}

func replaceFile(tmp, dst, content string) error {
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// Start publishes snapshot 000000 (= input/).
func (l *Live) Start(inputDir string) error {
	if err := os.MkdirAll(l.Dir, 0o755); err != nil {
		return err
	}
	if !fsx.IsDir(filepath.Join(l.Dir, seqName(0))) {
		if err := l.publish(0, inputDir, nil, false, nil); err != nil {
			return err
		}
	}
	l.Started = true
	return nil
}

// Snapshot publishes a new snapshot when work/ differs from the latest one.
func (l *Live) Snapshot(work string) (bool, error) {
	if !l.Started || !fsx.IsDir(work) {
		return false, nil
	}
	rows, _, _, _, err := ChangeRows(filepath.Join(l.Dir, seqName(l.Seq)), work)
	if err != nil || len(rows) == 0 {
		return false, err
	}
	var echo []string
	for _, r := range rows {
		want, ok := l.Pushed[r.Path]
		if !ok {
			continue
		}
		cur := "-"
		if r.Op != "D" {
			if cur, err = fsx.SHA256File(filepath.Join(work, filepath.FromSlash(r.Path))); err != nil {
				return false, err
			}
		}
		if want == cur {
			echo = append(echo, r.Path) // the sandbox still holds exactly what the user pushed
		} else {
			delete(l.Pushed, r.Path) // the agent changed it since: a real change again
		}
	}
	if err := l.publish(l.Seq+1, work, rows, true, echo); err != nil {
		return false, err
	}
	l.Seq++
	return true, nil
}

// Done writes DONE (the final seq). Best effort, never fails: it also runs on failure
// and interrupt, so the CLI's loop always ends.
func (l *Live) Done() {
	if err := os.MkdirAll(l.Dir, 0o755); err == nil {
		err = replaceFile(filepath.Join(l.Dir, ".tmp-DONE"), filepath.Join(l.Dir, "DONE"), seqName(l.Seq)+"\n")
		if err == nil {
			return
		}
		fmt.Fprintf(os.Stderr, "warning: writing %s/DONE failed: %v\n", l.Dir, err)
		return
	} else {
		fmt.Fprintf(os.Stderr, "warning: writing %s/DONE failed: %v\n", l.Dir, err)
	}
}

// pushApply runs in the sandbox: python3 -c pushApply <blob.tar> <work dir>. The tar
// holds `m` (manifest: [{p: path, n: new sha256 or "-" for a delete, ok: [accepted
// current states], x: mode for new files}]) and f/<i> (content of entry i). An entry
// is written only when the sandbox file is currently in one of the `ok` states ("-" =
// absent), so an edit the agent made since the user's base is never overwritten.
// Prints one status per entry as JSON: ok | same (already the new state) | conflict |
// error. It must not contain a single quote (passed inside '...').
const pushApply = `
import hashlib, json, os, sys, tarfile
blob, root = sys.argv[1], sys.argv[2]
def sha(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()
def state(p):  # "-" absent, sha256 of a regular file, None = dir / symlink / bad parent
    cur = root
    for c in p.split("/")[:-1]:
        cur = os.path.join(cur, c)
        if os.path.islink(cur):
            return None
        if not os.path.lexists(cur):
            return "-"
        if not os.path.isdir(cur):
            return None
    dst = os.path.join(root, p)
    if not os.path.lexists(dst):
        return "-"
    if os.path.islink(dst) or not os.path.isfile(dst):
        return None
    return sha(dst)
out = []
try:
    with tarfile.open(blob) as t:
        for i, e in enumerate(json.load(t.extractfile("m"))):
            dst = os.path.join(root, e["p"])
            try:
                cur = state(e["p"])
                if cur is not None and cur == e["n"]:
                    out.append("same")
                    continue
                if cur is None or cur not in e["ok"]:
                    out.append("conflict")
                    continue
                if e["n"] == "-":
                    os.unlink(dst)
                else:
                    mode = os.stat(dst).st_mode & 0o7777 if cur != "-" else e["x"]
                    os.makedirs(os.path.dirname(dst), exist_ok=True)
                    tmp = os.path.join(os.path.dirname(dst), ".agent-push.tmp")
                    with t.extractfile("f/%d" % i) as src, open(tmp, "wb") as f:
                        for b in iter(lambda: src.read(1 << 20), b""):
                            f.write(b)
                    os.chmod(tmp, mode)
                    os.replace(tmp, dst)
                out.append("ok")
            except OSError:
                out.append("error")
finally:
    os.unlink(blob)
print(json.dumps(out))
`

func init() {
	if strings.Contains(pushApply, "'") {
		panic("pushApply must not contain a single quote")
	}
}

// PushDir is tasks/<id>/push/<seq>/: the user's edits during `chat --live`, from the CLI.
const PushDir = "push"

// PushResult is one status line of <seq>.result.
type PushResult struct{ Status, Path string }

type pushEntry struct {
	P  string   `json:"p"`
	N  string   `json:"n"`
	OK []string `json:"ok"`
	X  int      `json:"x"`
}

type pushError struct {
	results []PushResult
	why     string
}

func (e *pushError) Error() string { return e.why }

// Pusher writes the user's edits into a sandbox.
type Pusher struct {
	Shell       *openshell.Shell
	XferTimeout time.Duration
}

// pushBatch applies one batch written by the CLI (rows = changes.txt rows from its base
// snapshot to the user's workspace; new/<path> = the user's file, base/<path> = the
// base's file) to the sandbox.
func (p *Pusher) pushBatch(ctx context.Context, name, batch string, live *Live) ([]PushResult, error) {
	raw, err := os.ReadFile(filepath.Join(batch, "rows"))
	if err != nil {
		return nil, err
	}
	var results []PushResult
	var entries []pushEntry
	var files []string
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		op, pth, _ := strings.Cut(line, "\t")
		if (op != "A" && op != "M" && op != "D") || !fsx.ValidChangePath(pth) || fsx.Excluded(pth) {
			if pth == "" {
				pth = line
			}
			results = append(results, PushResult{"refused", pth})
			continue
		}
		base, hasBase := fsx.RegularUnder(filepath.Join(batch, "base"), pth)
		var newFile, newSHA string
		if op == "D" {
			if !hasBase {
				results = append(results, PushResult{"refused", pth})
				continue
			}
			newSHA = "-"
		} else {
			nf, ok := fsx.RegularUnder(filepath.Join(batch, "new"), pth)
			if !ok {
				results = append(results, PushResult{"refused", pth})
				continue
			}
			newFile = nf
			if newSHA, err = fsx.SHA256File(nf); err != nil {
				return results, err
			}
		}
		baseSHA := "-"
		if hasBase {
			if baseSHA, err = fsx.SHA256File(base); err != nil {
				return results, err
			}
		}
		if newSHA == baseSHA {
			results = append(results, PushResult{"same", pth})
			continue
		}
		okStates := map[string]bool{baseSHA: true}
		if prev, ok := live.Pushed[pth]; ok {
			okStates[prev] = true
		}
		oks := make([]string, 0, len(okStates))
		for s := range okStates {
			oks = append(oks, s)
		}
		sort.Strings(oks)
		mode := 0o644
		if newFile != "" {
			if st, err := os.Stat(newFile); err == nil && st.Mode().Perm()&0o111 != 0 {
				mode = 0o755
			}
		}
		entries = append(entries, pushEntry{P: pth, N: newSHA, OK: oks, X: mode})
		files = append(files, newFile)
	}
	if len(entries) == 0 {
		return results, nil
	}
	var buf bytes.Buffer
	if err := writePushTar(&buf, entries, files); err != nil {
		return results, err
	}
	blob := "/sandbox/.push-" + openshell.RandHex(4) + ".tar"
	if _, _, err := p.Shell.SendFile(ctx, name, blob, &buf); err != nil {
		for _, e := range entries {
			results = append(results, PushResult{"error", e.P})
		}
		return results, &pushError{results, err.Error()}
	}
	out, err := p.Shell.Sh(ctx, name, fmt.Sprintf(`exec python3 -c '%s' "%s" "%s"`, pushApply, blob, workDir), nil, p.XferTimeout)
	var states []string
	if err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if jerr := json.Unmarshal([]byte(lines[len(lines)-1]), &states); jerr != nil || len(states) != len(entries) {
			err = fmt.Errorf("bad reply")
		}
	}
	if err != nil {
		_, _ = p.Shell.Sh(ctx, name, fmt.Sprintf(`rm -f "%s"`, blob), nil, 0)
		for _, e := range entries {
			results = append(results, PushResult{"error", e.P})
		}
		return results, &pushError{results, err.Error()}
	}
	for i, e := range entries {
		st := states[i]
		if st == "ok" || st == "same" {
			live.Pushed[e.P] = e.N
		}
		if st != "ok" && st != "same" && st != "conflict" {
			st = "error"
		}
		results = append(results, PushResult{st, e.P})
	}
	return results, nil
}

func writePushTar(buf *bytes.Buffer, entries []pushEntry, files []string) error {
	tw := tar.NewWriter(buf)
	man, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "m", Mode: 0o644, Size: int64(len(man)), Typeflag: tar.TypeReg,
		ModTime: time.Now()}); err != nil {
		return err
	}
	if _, err := tw.Write(man); err != nil {
		return err
	}
	for i, f := range files {
		if f == "" {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("f/%d", i), Mode: 0o644, Size: int64(len(data)),
			Typeflag: tar.TypeReg, ModTime: time.Now()}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	return tw.Close()
}

var batchRE = regexp.MustCompile(`^\d{6}$`)

// ApplyPushes applies every pending push/<seq>/ batch in order: each one is answered
// with <seq>.result ("status<TAB>path" lines) and then removed, so the CLI can send the
// next one. Returns the number of batches handled. Never prints (it runs next to pi's
// TUI); notes go to log.
func (p *Pusher) ApplyPushes(ctx context.Context, name, taskDir string, live *Live, log string) int {
	push := filepath.Join(taskDir, PushDir)
	entries, err := os.ReadDir(push)
	if err != nil {
		return 0
	}
	done := 0
	for _, e := range entries { // ReadDir is sorted by name
		batch := filepath.Join(push, e.Name())
		st, err := os.Lstat(batch)
		if !batchRE.MatchString(e.Name()) || err != nil || !st.IsDir() {
			continue
		}
		results, perr := p.pushBatch(ctx, name, batch, live)
		why := ""
		if perr != nil {
			var pe *pushError
			if errors.As(perr, &pe) {
				results, why = pe.results, pe.why
			} else {
				results, why = nil, fmt.Sprintf("%T: %v", perr, perr)
			}
		}
		var b strings.Builder
		for _, r := range results {
			b.WriteString(r.Status + "\t" + r.Path + "\n")
		}
		_ = replaceFile(filepath.Join(push, ".tmp-"+e.Name()+".result"), filepath.Join(push, e.Name()+".result"), b.String())
		os.RemoveAll(batch)
		okN, confN := 0, 0
		for _, r := range results {
			switch r.Status {
			case "ok":
				okN++
			case "conflict":
				confN++
			}
		}
		msg := fmt.Sprintf("+ push %s batch %s: %d written, %d conflicts", name, e.Name(), okN, confN)
		if why != "" {
			msg += ", failed: " + why
		}
		note(msg, log, true)
		done++
	}
	return done
}
