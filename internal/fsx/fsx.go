// Package fsx holds the file-tree operations every part of the orchestrator shares:
// hard-link copies, the changes.txt path contract, content comparison and atomic writes.
// Trees that came from a sandbox are untrusted: nothing here follows a symlink.
package fsx

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// PullExcludes are bulky, regenerable dirs, and .git (the sandbox's own baseline repo,
// or a --repo clone's): never pulled back, never a changes.txt row at any depth.
var PullExcludes = []string{".venv", "node_modules", "__pycache__", ".pytest_cache", ".git"}

// Excluded reports whether any component of the slash path p is in PullExcludes.
func Excluded(p string) bool {
	for _, part := range strings.Split(p, "/") {
		for _, e := range PullExcludes {
			if part == e {
				return true
			}
		}
	}
	return false
}

// ValidChangePath is the changes.txt contract (read line by line by `agent sync`): a
// relative slash path, no leading '/', no empty / '.' / '..' component, no \n \r \t,
// valid UTF-8. Anything else could forge rows or escape the workspace.
func ValidChangePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\n\r\t") || !utf8.ValidString(p) {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// Lexists reports whether p exists, without following a final symlink.
func Lexists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// IsDir reports whether p is a directory (following symlinks, like Path.is_dir).
func IsDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// IsFile reports whether p is a regular file (following symlinks, like Path.is_file).
func IsFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// DirEmpty reports whether dir has no entries (false when unreadable).
func DirEmpty(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return errors.Is(err, io.EOF)
}

// LinkTree copies src into dest (merging into an existing dest) using hard links
// (same volume: instant, no extra disk), falling back to real copies. Symlinks stay
// symlinks and are never followed: a link to e.g. /proc/self/environ in a tree from
// a sandbox would otherwise copy the orchestrator's secrets into the next sandbox.
// Safe because no step edits files in place: pulls swap in a fresh dir, so input/
// (the 3-way merge base) never changes. Special files (fifos, sockets) are skipped.
func LinkTree(src, dest string) error {
	type dirMode struct {
		path string
		mode fs.FileMode
	}
	var dirs []dirMode
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			dirs = append(dirs, dirMode{target, info.Mode().Perm()})
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if Lexists(target) {
				if err := os.Remove(target); err != nil {
					return err
				}
			}
			return os.Symlink(link, target)
		case d.Type().IsRegular():
			if Lexists(target) {
				// Replace, never write through an existing (linked) file.
				if err := os.Remove(target); err != nil {
					return err
				}
			}
			if os.Link(p, target) == nil {
				return nil
			}
			return CopyFile(p, target, info)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Directory modes last (a read-only dir must not block its own contents).
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Chmod(dirs[i].path, dirs[i].mode)
	}
	return nil
}

// CopyFile copies a regular file with its mode and modification time (shutil.copy2).
func CopyFile(src, dst string, info fs.FileInfo) error {
	if info == nil {
		var err error
		if info, err = os.Stat(src); err != nil {
			return err
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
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
	_ = os.Chmod(dst, info.Mode().Perm())
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// TreeFiles maps every regular file under root (symlinks excluded, not followed) by its
// slash path relative to root. A missing root is an empty tree.
func TreeFiles(root string) (map[string]string, error) {
	out := map[string]string{}
	if !IsDir(root) {
		return out, nil
	}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			out[filepath.ToSlash(rel)] = p
		}
		return nil
	})
	return out, err
}

// SameFile reports equal content and executable bits. Always hashes equal-size files:
// size+mtime shortcuts miss `cp -p`, `touch -r` and unarchived edits.
func SameFile(a, b string) (bool, error) {
	sa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	sb, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	if sa.Size() != sb.Size() || sa.Mode().Perm()&0o111 != sb.Mode().Perm()&0o111 {
		return false, nil
	}
	if os.SameFile(sa, sb) {
		return true, nil // hard link (work/ before any pull): identical by definition
	}
	ha, err := SHA256File(a)
	if err != nil {
		return false, err
	}
	hb, err := SHA256File(b)
	if err != nil {
		return false, err
	}
	return ha == hb, nil
}

// SHA256File returns the hex sha256 of a file's content.
func SHA256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// RegularUnder returns root/rel when it is a regular file reached through real
// directories only (no symlink at any level).
func RegularUnder(root, rel string) (string, bool) {
	cur := root
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if err != nil {
			return "", false
		}
		if i < len(parts)-1 {
			if !st.IsDir() {
				return "", false
			}
		} else if !st.Mode().IsRegular() {
			return "", false
		}
	}
	return cur, true
}

// WriteAtomic writes data to a temp file next to p and renames it over p.
func WriteAtomic(p string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, p); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// AppendLine appends one line to a log file (created when missing).
func AppendLine(p, line string) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(line + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Within reports whether the cleaned path p is root or inside it.
func Within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// SlashJoin joins slash-path parts and cleans the result.
func SlashJoin(parts ...string) string { return path.Join(parts...) }
