package workspace

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/pmezard/go-difflib/difflib"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/trace"
)

// patchMaxFile: larger files are listed, not diffed, in changes.patch.
const patchMaxFile = 2 * 1024 * 1024

// Row is one changes.txt line: A (added), M (modified) or D (deleted).
type Row struct{ Op, Path string }

// ChangeRows returns the rows turning before into after, sorted by path. Paths under
// fsx.PullExcludes (.git, caches) are never rows; paths failing fsx.ValidChangePath are
// dropped and returned quoted in skipped. Also returns both file maps.
func ChangeRows(beforeDir, afterDir string) (rows []Row, skipped []string, before, after map[string]string, err error) {
	if before, err = fsx.TreeFiles(beforeDir); err != nil {
		return
	}
	if after, err = fsx.TreeFiles(afterDir); err != nil {
		return
	}
	var all []Row
	for p := range after {
		if _, ok := before[p]; !ok {
			all = append(all, Row{"A", p})
		}
	}
	for p, b := range before {
		a, ok := after[p]
		if !ok {
			all = append(all, Row{"D", p})
			continue
		}
		same, serr := fsx.SameFile(b, a)
		if serr != nil {
			err = serr
			return
		}
		if !same {
			all = append(all, Row{"M", p})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Path < all[j].Path })
	for _, r := range all {
		if fsx.Excluded(r.Path) {
			continue
		}
		if !fsx.ValidChangePath(r.Path) {
			skipped = append(skipped, PyRepr(r.Path))
			continue
		}
		rows = append(rows, r)
	}
	return
}

// FormatRows renders rows as changes.txt ("OP<TAB>path\n" each).
func FormatRows(rows []Row) string {
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(r.Op + "\t" + r.Path + "\n")
	}
	return b.String()
}

// Counts returns {"A": n, "M": n, "D": n}.
func Counts(rows []Row) map[string]int {
	c := map[string]int{"A": 0, "M": 0, "D": 0}
	for _, r := range rows {
		c[r.Op]++
	}
	return c
}

// WriteChanges compares input/ (before) with work/ (after): changes.txt (read by
// `agent sync`) and changes.patch (unified diff, for review). Returns the counts
// and the skipped (unsafe) paths.
func WriteChanges(taskDir string) (map[string]int, []string, error) {
	rows, skipped, before, after, err := ChangeRows(filepath.Join(taskDir, "input"), filepath.Join(taskDir, "work"))
	if err != nil {
		return nil, nil, err
	}
	if len(skipped) > 0 {
		trace.Printf("+ changes: skipped %d unsafe path(s): %s", len(skipped), strings.Join(skipped[:min(5, len(skipped))], ", "))
	}
	if err := os.WriteFile(filepath.Join(taskDir, "changes.txt"), []byte(FormatRows(rows)), 0o644); err != nil {
		return nil, nil, err
	}
	if err := WritePatch(filepath.Join(taskDir, "changes.patch"), rows, before, after); err != nil {
		return nil, nil, err
	}
	return Counts(rows), skipped, nil
}

// textLines is the file as lines (each ending in \n), [] when absent, nil when binary,
// not UTF-8 or too large to diff.
func textLines(f string) ([]string, bool) {
	if f == "" {
		return []string{}, true
	}
	st, err := os.Stat(f)
	if err != nil || st.Size() > patchMaxFile {
		return nil, false
	}
	data, err := os.ReadFile(f)
	if err != nil || bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, false
	}
	lines := strings.SplitAfter(string(data), "\n")
	if last := len(lines) - 1; lines[last] == "" {
		lines = lines[:last]
	} else {
		lines[last] += "\n" // keep diff lines separate; a missing final newline is not shown
	}
	return lines, true
}

// WritePatch writes changes.patch: one unified diff per row.
func WritePatch(out string, rows []Row, before, after map[string]string) error {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, r := range rows {
		a, b := before[r.Path], after[r.Path]
		old, ok1 := textLines(a)
		cur, ok2 := textLines(b)
		if !ok1 || !ok2 {
			what := "changed"
			switch r.Op {
			case "A":
				what = "added"
			case "D":
				what = "deleted"
			}
			fmt.Fprintf(w, "Binary or large file %s: %s\n", what, r.Path)
			continue
		}
		from, to := "a/"+r.Path, "b/"+r.Path
		if a == "" {
			from = "/dev/null"
		}
		if b == "" {
			to = "/dev/null"
		}
		if err := difflib.WriteUnifiedDiff(w, difflib.UnifiedDiff{A: old, B: cur, FromFile: from, ToFile: to,
			Context: 3, Eol: "\n"}); err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// PyRepr quotes a path like Python's repr() (single quotes, escapes, \x for bad bytes).
func PyRepr(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\'':
			b.WriteString(`\'`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
		i += size
	}
	b.WriteByte('\'')
	return b.String()
}
