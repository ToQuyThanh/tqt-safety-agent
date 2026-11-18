package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Live sync during `chat --workspace` (orchestrator `chat --live`). The orchestrator keeps
// <task>/live/: 000000/ = input/, then after each mirror pull that changed work/ it
// writes <seq>.echo (optional: rows that only carry back your own pushed edits),
// <seq>.changes (rows from snapshot seq-1 to seq) and then the snapshot dir <seq>/ (a
// dir's existence means its .changes is complete); at chat end it writes DONE = the
// final seq. The loop applies the snapshots in order (base = previous snapshot),
// deletes each applied base, sends your own edits the other way (push), and stops once
// the seq in DONE is applied. All its output goes to live-sync.log: it must never
// write to the terminal (pi's TUI owns it).

// pruneNames are skipped by the live push scan (and never pulled back by the orchestrator).
var pruneNames = map[string]bool{".git": true, "node_modules": true, ".venv": true, "__pycache__": true, ".pytest_cache": true}

// LiveSync is one live sync run.
type LiveSync struct {
	TaskDir, Dir, ID string
	Skip             []string
	AllFiles         bool
	Stamp0           time.Time // taken before the upload: your edits from then on count
	Interval         time.Duration
	Push             bool
	Log              io.Writer

	mu                            sync.Mutex
	cur, n, ok, conf, fail, worst int
	drained                       bool
	pushed                        int

	wait     string    // push batch in flight
	settling time.Time // first postponed round of the current burst of edits
	nextN    int
	stamp    time.Time
	git      bool
	prev     []string
	scanDir  string
	done     chan struct{}
	cancel   context.CancelFunc
}

// settleTime: a batch waits until no file changed for this long (at most maxSettle).
const (
	settleTime = 300 * time.Millisecond
	maxSettle  = 5 * time.Second
)

func seq(n int) string { return fmt.Sprintf("%06d", n) }

func (l *LiveSync) logf(format string, a ...any) { fmt.Fprintf(l.Log, format+"\n", a...) }

// Start runs the loop in the background.
func (l *LiveSync) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel, l.done = cancel, make(chan struct{})
	l.nextN = 1
	l.scanDir = filepath.Join(l.TaskDir, ".push-scan")
	if l.Push {
		os.RemoveAll(l.scanDir)
		_ = os.MkdirAll(l.scanDir, 0o755)
		l.stamp = l.Stamp0
		if !l.AllFiles && gitWorkTree(l.Dir) {
			l.git = true
		}
	}
	go func() {
		defer close(l.done)
		l.loop(ctx)
	}()
}

// FileStamp is the modification time a file created now in dir gets (dir "" = the
// temp dir): the same clock as the files it is compared with.
func FileStamp(dir string) time.Time {
	f, err := os.CreateTemp(dir, ".stamp-")
	if err != nil {
		return time.Now()
	}
	defer os.Remove(f.Name())
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return time.Now()
	}
	return st.ModTime()
}

func gitWorkTree(dir string) bool {
	out, err := exec.CommandContext(context.Background(), "git", "-C", dir, "rev-parse", "--is-inside-work-tree").Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func (l *LiveSync) loop(ctx context.Context) {
	live := filepath.Join(l.TaskDir, "live")
	for {
		for {
			a, b := seq(l.cur), seq(l.cur+1)
			if !isDir(filepath.Join(live, b)) {
				break
			}
			l.logf("== snapshot %s (%s)", b, time.Now().Format("15:04:05"))
			echo := map[string]bool{}
			if data, err := os.ReadFile(filepath.Join(live, b+".echo")); err == nil {
				for _, p := range strings.Split(string(data), "\n") {
					if p != "" {
						echo[p] = true
					}
				}
			}
			r := SyncApply(filepath.Join(live, a), filepath.Join(live, b), filepath.Join(live, b+".changes"), l.Dir, l.ID, l.Skip, echo, l.Log)
			l.mu.Lock()
			l.worst = max(l.worst, r.Code())
			l.n++
			l.ok += r.OK
			l.conf += r.Conflicts
			l.fail += r.Failed
			l.cur++
			l.mu.Unlock()
			for _, f := range []string{a, a + ".changes", a + ".echo"} {
				os.RemoveAll(filepath.Join(live, f))
			}
		}
		if data, err := os.ReadFile(filepath.Join(live, "DONE")); err == nil {
			digits := strings.Map(func(r rune) rune {
				if r >= '0' && r <= '9' {
					return r
				}
				return -1
			}, string(data))
			if d, err := strconv.Atoi(digits); err == nil && d <= l.cur {
				l.mu.Lock()
				l.drained = true
				l.mu.Unlock()
				if l.wait != "" {
					l.logf("== push batch %s not answered before the chat ended (your files are unchanged)", l.wait)
				}
				l.logf("== done: snapshot %s applied", seq(l.cur))
				return
			}
		} else if l.Push && isDir(filepath.Join(live, seq(l.cur))) {
			if err := l.push(filepath.Join(live, seq(l.cur))); err != nil {
				l.logf("  !! push round failed: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(l.Interval):
		}
	}
}

// Finish waits (up to drain) for the loop to apply the seq in live/DONE, prints a
// summary on out, removes live/; returns the worst SyncApply code (4 if not drained).
func (l *LiveSync) Finish(drain time.Duration, out io.Writer, logPath string) int {
	select {
	case <-l.done:
	case <-time.After(drain):
		l.cancel()
		<-l.done
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	os.RemoveAll(filepath.Join(l.TaskDir, "push"))
	os.RemoveAll(l.scanDir)
	if l.drained {
		os.RemoveAll(filepath.Join(l.TaskDir, "live"))
		fmt.Fprintf(out, "live sync into %s: %d snapshots, %d applied, %d conflicts, %d failed; %d of your edits sent to the agent (log: %s)\n",
			l.Dir, l.n, l.ok, l.conf, l.fail, l.pushed, logPath)
		return l.worst
	}
	fmt.Fprintf(out, "agent: live sync did not finish (applied through snapshot %s); unapplied snapshots kept in %s (log: %s)\n",
		seq(l.cur), filepath.Join(l.TaskDir, "live"), logPath)
	return 4
}

// Stop ends a still-running loop (Ctrl-C, errors); unapplied snapshots stay in live/.
func (l *LiveSync) Stop(out io.Writer, logPath string) {
	select {
	case <-l.done:
		return
	default:
	}
	l.cancel()
	<-l.done
	fmt.Fprintf(out, "agent: live sync stopped; unapplied snapshots kept in %s (log: %s)\n", filepath.Join(l.TaskDir, "live"), logPath)
}

// scan lists the files under root (slash paths, sorted), pruning the bulky dirs.
// keep decides which entries are listed.
func scan(root string, prune bool, keep func(d fs.DirEntry) bool) []string {
	var out []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p == root {
			return nil
		}
		if prune && pruneNames[d.Name()] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if keep(d) {
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func regularOnly(d fs.DirEntry) bool { return d.Type().IsRegular() }

func fileOrLink(d fs.DirEntry) bool { return d.Type().IsRegular() || d.Type()&fs.ModeSymlink != 0 }

// gitIgnored returns the paths of list that git ignores in dir.
func gitIgnored(dir string, list []string) map[string]bool {
	cmd := exec.CommandContext(context.Background(), "git", "-C", dir, "check-ignore", "--stdin", "-z")
	cmd.Stdin = strings.NewReader(strings.Join(list, "\x00") + "\x00")
	out, _ := cmd.Output() // exit 1 = nothing ignored
	ign := map[string]bool{}
	for _, p := range bytes.Split(out, []byte{0}) {
		if len(p) > 0 {
			ign[string(p)] = true
		}
	}
	return ign
}

func linkOrCopy(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if os.Link(src, dst) == nil {
		return nil
	}
	return cpP(src, dst)
}

func writeList(p string, list []string) {
	var b strings.Builder
	for _, s := range list {
		b.WriteString(s + "\n")
	}
	_ = os.WriteFile(p, []byte(b.String()), 0o644)
}

// push is one round of the other direction: your edits in Dir while chatting are sent
// to /sandbox/work. A round picks the regular files modified since the previous round
// that differ from base (the snapshot last applied), plus files of base that were in Dir
// last round and are gone now, and hands them to the orchestrator as a batch (one in
// flight at a time):
//
//	<task>/push/<n>/rows         changes.txt rows (A|M|D <TAB> path)
//	<task>/push/<n>/new/<path>   your version (A, M)
//	<task>/push/<n>/base/<path>  base's version (M, D)
//
// The orchestrator writes a file into the sandbox only while the sandbox copy still
// equals the base (or your previous push), i.e. the agent has not changed it since;
// otherwise it is a conflict: nothing is overwritten, and the agent's version arrives
// through live sync as <file>.agent-<id>. It answers in push/<n>.result.
func (l *LiveSync) push(base string) error {
	pushDir := filepath.Join(l.TaskDir, "push")
	if l.wait != "" {
		resFile := filepath.Join(pushDir, l.wait+".result")
		data, err := os.ReadFile(resFile)
		if err != nil {
			return nil // still in flight
		}
		sent, nconf, nbad := 0, 0, 0
		for _, line := range strings.Split(string(data), "\n") {
			if line == "" {
				continue
			}
			st, p, _ := strings.Cut(line, "\t")
			switch st {
			case "ok":
				sent++
				l.logf("  > %s", p)
			case "same":
			case "conflict":
				nconf++
				l.logf("  ! %s: changed in the sandbox too -> not sent (yours kept here, the agent's version arrives as %s.agent-<id>)", p, p)
			default:
				nbad++
				l.logf("  !! %s: not sent (%s)", p, st)
			}
		}
		l.logf("pushed batch %s: %d sent, %d conflicts, %d failed", l.wait, sent, nconf, nbad)
		os.Remove(resFile)
		l.wait = ""
		l.mu.Lock()
		l.pushed += sent
		l.mu.Unlock()
	}
	baseFiles := scan(base, false, regularOnly)
	if l.prev == nil { // first round: the base itself
		l.prev = baseFiles
		writeList(filepath.Join(l.scanDir, "prev"), l.prev)
	}
	// Taken before the scan: edits made during it are seen next round. A stamp file, not
	// time.Now(): file times come from the kernel's coarse clock, which can lag behind.
	next := FileStamp(l.scanDir)
	var mod []string
	for _, p := range scan(l.Dir, true, regularOnly) {
		if st, err := os.Lstat(filepath.Join(l.Dir, filepath.FromSlash(p))); err == nil && st.ModTime().After(l.stamp) {
			mod = append(mod, p)
		}
	}
	// Debounce: while files are still being written (an editor's "save all", a
	// formatter), wait until they settle so one burst of edits is one batch.
	var newest time.Time
	for _, p := range mod {
		if st, err := os.Lstat(filepath.Join(l.Dir, filepath.FromSlash(p))); err == nil && st.ModTime().After(newest) {
			newest = st.ModTime()
		}
	}
	if len(mod) > 0 && next.Sub(newest) < settleTime {
		if l.settling.IsZero() {
			l.settling = time.Now()
		}
		if time.Since(l.settling) < maxSettle {
			return nil // next round: same stamp, nothing lost
		}
	}
	l.settling = time.Time{}
	if l.git && len(mod) > 0 {
		ign := gitIgnored(l.Dir, mod)
		kept := mod[:0]
		for _, p := range mod {
			if !ign[p] {
				kept = append(kept, p)
			}
		}
		mod = kept
	}
	now := scan(l.Dir, true, fileOrLink)
	nowSet := map[string]bool{}
	for _, p := range now {
		nowSet[p] = true
	}
	baseSet := map[string]bool{}
	for _, p := range baseFiles {
		baseSet[p] = true
	}
	var del []string
	for _, p := range l.prev {
		if baseSet[p] && !nowSet[p] {
			del = append(del, p)
		}
	}
	skipped := func(p string) bool {
		top, _, _ := strings.Cut(p, "/")
		for _, s := range l.Skip {
			if top == s {
				return true
			}
		}
		return false
	}
	bt := filepath.Join(pushDir, ".tmp-"+seq(l.nextN))
	os.RemoveAll(bt)
	if err := os.MkdirAll(filepath.Join(bt, "new"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(bt, "base"), 0o755); err != nil {
		return err
	}
	var rows strings.Builder
	nrows := 0
	for _, p := range mod {
		if pathOK(p) != "" || copyRE.MatchString(p) || skipped(p) {
			continue
		}
		src := filepath.Join(l.Dir, filepath.FromSlash(p))
		if !isFile(src) || isSymlink(src) {
			continue
		}
		op := "A"
		if regularFile(base, p) {
			bp := filepath.Join(base, filepath.FromSlash(p))
			if sameContent(src, bp) {
				continue // e.g. an agent change applied by live sync
			}
			op = "M"
			if linkOrCopy(bp, filepath.Join(bt, "base", filepath.FromSlash(p))) != nil {
				continue
			}
		}
		dst := filepath.Join(bt, "new", filepath.FromSlash(p))
		if os.MkdirAll(filepath.Dir(dst), 0o755) != nil || cpP(src, dst) != nil {
			continue
		}
		rows.WriteString(op + "\t" + p + "\n")
		nrows++
	}
	for _, p := range del {
		if pathOK(p) != "" || skipped(p) || !regularFile(base, p) {
			continue
		}
		if linkOrCopy(filepath.Join(base, filepath.FromSlash(p)), filepath.Join(bt, "base", filepath.FromSlash(p))) != nil {
			continue
		}
		rows.WriteString("D\t" + p + "\n")
		nrows++
	}
	if err := os.WriteFile(filepath.Join(bt, "rows"), []byte(rows.String()), 0o644); err != nil {
		return err
	}
	if nrows > 0 {
		if err := os.Rename(bt, filepath.Join(pushDir, seq(l.nextN))); err != nil {
			return err
		}
		l.wait = seq(l.nextN)
		l.nextN++
		l.logf("== push batch %s (%s): %d of your changes", l.wait, time.Now().Format("15:04:05"), nrows)
	} else {
		os.RemoveAll(bt)
	}
	l.stamp = next
	l.prev = now
	writeList(filepath.Join(l.scanDir, "prev"), l.prev)
	return nil
}
