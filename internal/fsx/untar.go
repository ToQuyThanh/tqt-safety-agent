package fsx

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ErrTooLarge is returned when an upload exceeds its byte limit.
type ErrTooLarge struct{ LimitMB int64 }

func (e ErrTooLarge) Error() string { return fmt.Sprintf("upload exceeds %d MB", e.LimitMB) }

// OpenTar returns a tar reader over a plain, gzip or bzip2 stream (auto-detected).
func OpenTar(r io.Reader) (*tar.Reader, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	magic, err := br.Peek(6)
	if len(magic) == 0 {
		if err == nil || errors.Is(err, io.EOF) {
			return nil, errors.New("empty file")
		}
		return nil, err
	}
	switch {
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
		return tar.NewReader(gz), nil
	case bytes.HasPrefix(magic, []byte("BZh")):
		return tar.NewReader(bzip2.NewReader(br)), nil
	case bytes.HasPrefix(magic, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		return nil, errors.New("xz archives are not supported; use tar or tar.gz")
	}
	return tar.NewReader(br), nil
}

// SafeExtract extracts a (optionally compressed) tar stream into dest with the rules of
// Python's tarfile `data` filter: leading slashes are stripped; members whose path
// would leave dest, device files and fifos fail the whole extraction; links pointing
// outside dest (absolute or via ..) are skipped and noted in warnings; setuid/sgid/
// sticky and group/other write bits are dropped; ownership is never restored.
// Returns the total member size; more than maxBytes fails with ErrTooLarge.
func SafeExtract(r io.Reader, dest string, maxBytes int64, warnings *[]string) (int64, error) {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return 0, err
	}
	dest, err := filepath.Abs(dest)
	if err != nil {
		return 0, err
	}
	if dest, err = filepath.EvalSymlinks(dest); err != nil {
		return 0, err
	}
	tr, err := OpenTar(r)
	if err != nil {
		return 0, err
	}
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
		if hdr.Size > 0 {
			total += hdr.Size
		}
		if total > maxBytes {
			return total, ErrTooLarge{LimitMB: maxBytes >> 20}
		}
		if err := extractMember(tr, hdr, dest, warnings); err != nil {
			return total, err
		}
	}
}

func warn(warnings *[]string, format string, args ...any) {
	if warnings != nil {
		*warnings = append(*warnings, fmt.Sprintf(format, args...))
	}
}

func extractMember(tr *tar.Reader, hdr *tar.Header, dest string, warnings *[]string) error {
	name := strings.TrimLeft(hdr.Name, "/")
	clean := path.Clean("/" + name)[1:] // "" for the archive root ("./")
	if strings.HasPrefix(path.Clean(name), "..") {
		return fmt.Errorf("%q would be extracted to %q, which is outside the destination", hdr.Name, filepath.Join(dest, name))
	}
	target := filepath.Join(dest, filepath.FromSlash(clean))
	if clean == "" {
		return nil // the root itself
	}
	parent := filepath.Dir(target)
	// No symlink created earlier in the archive may carry a member outside dest.
	if real, err := realParent(parent); err != nil {
		return err
	} else if !Within(dest, real) {
		return fmt.Errorf("%q would be extracted outside the destination", hdr.Name)
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := os.MkdirAll(target, 0o755); err != nil {
			return err
		}
		return nil
	case tar.TypeReg: // the reader already maps legacy '\x00' entries to TypeReg
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}
		removeNonDir(target)
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if err := os.Chmod(target, dataMode(hdr.Mode)); err != nil {
			return err
		}
		return os.Chtimes(target, hdr.ModTime, hdr.ModTime)
	case tar.TypeSymlink:
		if filepath.IsAbs(hdr.Linkname) || strings.HasPrefix(hdr.Linkname, "/") {
			warn(warnings, "skipped link %s: %s is a link to an absolute path", pyRepr(hdr.Name), pyRepr(hdr.Name))
			return nil
		}
		to := filepath.Join(parent, filepath.FromSlash(hdr.Linkname))
		if !Within(dest, to) {
			warn(warnings, "skipped link %s: %s would link to %s, which is outside the destination",
				pyRepr(hdr.Name), pyRepr(hdr.Name), pyRepr(to))
			return nil
		}
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}
		removeNonDir(target)
		return os.Symlink(hdr.Linkname, target)
	case tar.TypeLink:
		link := strings.TrimLeft(hdr.Linkname, "/")
		src := filepath.Join(dest, filepath.FromSlash(path.Clean("/" + link)[1:]))
		if strings.HasPrefix(path.Clean(link), "..") || !Within(dest, src) {
			warn(warnings, "skipped link %s: %s would link to %s, which is outside the destination",
				pyRepr(hdr.Name), pyRepr(hdr.Name), pyRepr(src))
			return nil
		}
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}
		removeNonDir(target)
		if err := os.Link(src, target); err != nil {
			st, serr := os.Lstat(src)
			if serr != nil || !st.Mode().IsRegular() {
				return err
			}
			return CopyFile(src, target, st)
		}
		return nil
	case tar.TypeXGlobalHeader, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
		return nil
	default:
		return fmt.Errorf("%q is a special file", hdr.Name)
	}
}

// dataMode: owner read/write always set, setuid/sgid/sticky and group/other write
// dropped, group/other exec removed when the owner has none.
func dataMode(m int64) os.FileMode {
	mode := os.FileMode(m) & 0o755
	mode |= 0o600
	if mode&0o100 == 0 {
		mode &^= 0o011
	}
	return mode
}

func removeNonDir(p string) {
	if st, err := os.Lstat(p); err == nil && !st.IsDir() {
		_ = os.Remove(p)
	}
}

// realParent resolves the existing part of dir through symlinks.
func realParent(dir string) (string, error) {
	cur := dir
	var rest []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			for i := len(rest) - 1; i >= 0; i-- {
				real = filepath.Join(real, rest[i])
			}
			return real, nil
		}
		next := filepath.Dir(cur)
		if next == cur {
			return dir, nil
		}
		rest = append(rest, filepath.Base(cur))
		cur = next
	}
}

// pyRepr quotes like Python's repr() of a str for the texts users already know.
func pyRepr(s string) string { return "'" + strings.ReplaceAll(s, "'", `\'`) + "'" }
