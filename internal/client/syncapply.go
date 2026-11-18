package client

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// copyRE matches conflict copies written by a sync: <file>.agent-<12 hex task id>.
// They are never uploaded again.
var copyRE = regexp.MustCompile(`\.agent-[0-9a-f]{12}$`)

var idRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// pathOK is the changes.txt contract (relative slash path, no ” / . / .. component, no
// TAB/CR/LF). Returns why it is violated, "" when fine.
func pathOK(p string) string {
	switch {
	case p == "":
		return "empty path"
	case strings.HasPrefix(p, "/"):
		return "absolute path"
	case strings.ContainsAny(p, "\t\r\n"):
		return "control character in path"
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." {
			return fmt.Sprintf("bad path component '%s'", c)
		}
	}
	return ""
}

// parentState: 0 = every parent dir of root/p below root is a real directory (or does
// not exist yet), 1 = one is a symlink, 2 = one is not a directory.
func parentState(root, p string) int {
	parts := strings.Split(p, "/")
	cur := root
	for _, c := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, c)
		st, err := os.Lstat(cur)
		switch {
		case err != nil:
			return 0 // absent: MkdirAll will create real directories
		case st.Mode()&fs.ModeSymlink != 0:
			return 1
		case !st.IsDir():
			return 2
		}
	}
	return 0
}

func isSymlink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&fs.ModeSymlink != 0
}

// regularFile: a regular file reached through real parent dirs, the final name not a
// symlink ([ -f ] && [ ! -L ] with checked parents).
func regularFile(root, p string) bool {
	if parentState(root, p) != 0 {
		return false
	}
	st, err := os.Lstat(filepath.Join(root, filepath.FromSlash(p)))
	return err == nil && st.Mode().IsRegular()
}

func lexists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func isDir(p string) bool { // follows symlinks, like [ -d ]
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func isFile(p string) bool { // follows symlinks, like [ -f ]
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// sameContent is cmp -s.
func sameContent(a, b string) bool {
	fa, err := os.Open(a)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false
	}
	defer fb.Close()
	sa, _ := fa.Stat()
	sb, _ := fb.Stat()
	if sa == nil || sb == nil || sa.Size() != sb.Size() {
		return false
	}
	ba, bb := make([]byte, 64*1024), make([]byte, 64*1024)
	for {
		na, ea := io.ReadFull(fa, ba)
		nb, eb := io.ReadFull(fb, bb)
		if na != nb || !bytes.Equal(ba[:na], bb[:nb]) {
			return false
		}
		if ea != nil || eb != nil {
			return (ea == io.EOF || ea == io.ErrUnexpectedEOF) && (eb == io.EOF || eb == io.ErrUnexpectedEOF)
		}
	}
}

// cpP is cp -p: content written into dst (created or truncated), then src's mode and
// times. Never called with a symlink or directory at dst.
func cpP(src, dst string) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, st.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Chmod(dst, st.Mode().Perm())
	return os.Chtimes(dst, st.ModTime(), st.ModTime())
}

// syncCopy copies a regular file; never writes through a symlink at dst.
func syncCopy(src, dst string) error {
	if isSymlink(dst) {
		if err := os.Remove(dst); err != nil {
			return err
		}
	} else if isDir(dst) {
		return fmt.Errorf("%s is a directory", dst)
	}
	return cpP(src, dst)
}

// SyncResult counts one sync.
type SyncResult struct{ OK, Conflicts, Failed int }

// Code is the exit code: 0 = clean, 3 = conflicts, 4 = failures.
func (r SyncResult) Code() int {
	switch {
	case r.Failed > 0:
		return 4
	case r.Conflicts > 0:
		return 3
	}
	return 0
}

// SyncApply is the 3-way merge of the agent's changes (rowsFile, changes.txt format,
// from baseDir to newDir) into dir, with baseDir as the common base:
//
//	agent changed a file you did not touch   -> written into dir
//	agent deleted a file you did not touch   -> deleted from dir (emptied dirs the
//	                                            agent removed are removed too)
//	you also changed it while the agent ran  -> yours kept; agent's copy as <file>.agent-<id>
//	you deleted a file the agent modified    -> not recreated; agent's copy as <file>.agent-<id>
//
// Top-level names in skip (the --input paths) are never written into dir, nor are the
// paths in echo (live sync: the user's own pushed edits). The rows are not trusted:
// rows that break the contract, have a .git component or do not match baseDir and
// newDir are refused, and nothing is written or deleted outside dir or through a
// symlink. Progress lines go to out.
func SyncApply(baseDir, newDir, rowsFile, dir, id string, skip []string, echo map[string]bool, out io.Writer) SyncResult {
	res := SyncResult{Failed: 1}
	if !idRE.MatchString(id) {
		fmt.Fprintf(out, "agent: sync: bad task id '%s'\n", id)
		return res
	}
	data, err := os.ReadFile(rowsFile)
	if err != nil {
		fmt.Fprintf(out, "agent: sync: no %s, nothing synced\n", rowsFile)
		return res
	}
	if !isDir(dir) {
		fmt.Fprintf(out, "agent: sync: '%s' is not a directory\n", dir)
		return res
	}
	bl, nl, rl := filepath.Base(baseDir)+"/", filepath.Base(newDir)+"/", filepath.Base(rowsFile)
	var nOK, nConf, nSkip, nEcho, nFail int
	fail := func(format string, a ...any) { fmt.Fprintf(out, "  !! "+format+"\n", a...); nFail++ }
	conf := func(format string, a ...any) { fmt.Fprintf(out, "  ! "+format+"\n", a...); nConf++ }
	done := func(op, p string) { fmt.Fprintf(out, "  %s %s\n", op, p); nOK++ }
	native := func(root, p string) string { return filepath.Join(root, filepath.FromSlash(p)) }

	// Pass 0: parse + validate every row. Deletes run first so that type swaps work
	// (dir -> file: the old tree is gone before the file lands; file -> dir likewise).
	type put struct{ op, p string }
	var dels []string
	var puts []put
	text := string(data)
	lines := strings.Split(text, "\n")
	if strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	if text == "" {
		lines = nil
	}
	for i, line := range lines {
		row := i + 1
		op, p, ok := strings.Cut(line, "\t")
		if !ok {
			fail("%s row %d refused: no TAB", rl, row)
			continue
		}
		if op != "A" && op != "M" && op != "D" {
			fail("%s row %d refused: bad op '%s'", rl, row, op)
			continue
		}
		if why := pathOK(p); why != "" {
			fail("%s row %d refused: %s", rl, row, why)
			continue
		}
		if strings.Contains("/"+p+"/", "/.git/") {
			fail("%s row %d refused: .git path component", rl, row)
			continue
		}
		top, _, _ := strings.Cut(p, "/")
		skipped := false
		for _, s := range skip {
			skipped = skipped || top == s
		}
		if skipped {
			nSkip++
			continue
		}
		if echo[p] {
			nEcho++
			continue
		}
		if op == "D" {
			dels = append(dels, p)
		} else {
			puts = append(puts, put{op, p})
		}
	}

	// prune removes parent dirs of p the agent removed too, if now empty locally.
	prune := func(p string) {
		q := p
		for {
			if !strings.Contains(q, "/") {
				return
			}
			q = path.Dir(q)
			d := native(dir, q)
			if isDir(native(newDir, q)) || isSymlink(d) || !isDir(d) {
				return
			}
			entries, err := os.ReadDir(d)
			if err != nil || len(entries) > 0 || os.Remove(d) != nil {
				return
			}
		}
	}

	// Pass 1: deletions.
	for _, p := range dels {
		dst, nw, base := native(dir, p), native(newDir, p), native(baseDir, p)
		if !regularFile(baseDir, p) {
			fail("D %s refused: not a file in %s", p, bl)
			continue
		}
		if isFile(nw) && !isSymlink(nw) {
			fail("D %s refused: still a file in %s", p, nl)
			continue
		}
		switch parentState(dir, p) {
		case 1:
			fail("D %s refused: a parent directory is a symlink", p)
			continue
		case 2:
			continue // a parent is a file locally: the file is already gone
		}
		switch {
		case isSymlink(dst):
			conf("%s deleted by agent but is a symlink locally -> kept", p)
		case isDir(dst):
			conf("%s deleted by agent but is a directory locally -> kept", p)
		case !lexists(dst):
		case !sameContent(dst, base):
			conf("%s deleted by agent but changed locally -> kept", p)
		default:
			if err := os.Remove(dst); err != nil {
				fail("D %s: rm failed", p)
				continue
			}
			done("D", p)
			prune(p)
		}
	}

	// Pass 2: additions and modifications.
	for _, pu := range puts {
		op, p := pu.op, pu.p
		dst, nw, base := native(dir, p), native(newDir, p), native(baseDir, p)
		if !regularFile(newDir, p) {
			fail("%s %s refused: not a file in %s", op, p, nl)
			continue
		}
		if op == "M" {
			if !regularFile(baseDir, p) {
				fail("M %s refused: not a file in %s", p, bl)
				continue
			}
		} else if isFile(base) {
			fail("A %s refused: already a file in %s", p, bl)
			continue
		}
		switch parentState(dir, p) {
		case 1:
			fail("%s %s refused: a parent directory is a symlink", op, p)
			continue
		case 2:
			conf("%s: a parent is a file locally -> agent's copy left in %s", p, nw)
			continue
		}
		par := filepath.Dir(dst)
		copyName := dst + ".agent-" + id
		switch {
		case !lexists(dst):
			if op == "M" { // you deleted it locally: do not resurrect
				if isDir(par) && syncCopy(nw, copyName) == nil {
					conf("%s deleted locally but modified by agent -> not recreated, agent's copy: %s.agent-%s", p, p, id)
				} else {
					conf("%s deleted locally but modified by agent -> not recreated, agent's copy left in %s", p, nw)
				}
				continue
			}
			if !isDir(par) && os.MkdirAll(par, 0o755) != nil {
				fail("%s %s: mkdir failed", op, p)
				continue
			}
			if err := cpP(nw, dst); err != nil {
				fail("%s %s: copy failed", op, p)
				continue
			}
			done(op, p)
		case !isSymlink(dst) && isFile(dst) && ((op == "M" && sameContent(dst, base)) || sameContent(dst, nw)):
			if err := cpP(nw, dst); err != nil {
				fail("%s %s: copy failed", op, p)
				continue
			}
			done(op, p)
		case syncCopy(nw, copyName) == nil:
			conf("%s changed locally too -> kept yours, agent's copy: %s.agent-%s", p, p, id)
		default:
			fail("%s %s: changed locally too, and writing %s.agent-%s failed", op, p, p, id)
		}
	}

	extra := ""
	if nSkip > 0 {
		extra = fmt.Sprintf(", %d --input files not synced", nSkip)
	}
	if nEcho > 0 {
		extra += fmt.Sprintf(", %d of your own edits", nEcho)
	}
	fmt.Fprintf(out, "synced into %s: %d applied, %d conflicts, %d failed%s\n", dir, nOK, nConf, nFail, extra)
	return SyncResult{OK: nOK, Conflicts: nConf, Failed: nFail}
}

// SyncBack applies a finished task: results/tasks/<id>/input is the base, work/ +
// changes.txt the agent's side.
func SyncBack(results, id, dir string, skip []string, out io.Writer) SyncResult {
	if !idRE.MatchString(id) {
		fmt.Fprintf(out, "agent: sync: bad task id '%s'\n", id)
		return SyncResult{Failed: 1}
	}
	t := filepath.Join(results, "tasks", id)
	if !lexists(filepath.Join(t, "changes.txt")) {
		fmt.Fprintf(out, "agent: no changes.txt for task %s (task failed early?), nothing synced\n", id)
		return SyncResult{Failed: 1}
	}
	return SyncApply(filepath.Join(t, "input"), filepath.Join(t, "work"), filepath.Join(t, "changes.txt"), dir, id, skip, nil, out)
}
