package client

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// uploadExcludes: .git, node_modules, .venv and __pycache__ are skipped at any depth to
// keep uploads small; <file>.agent-<id> conflict copies from earlier syncs stay home too.
var uploadExcludes = map[string]bool{".git": true, "node_modules": true, ".venv": true, "__pycache__": true}

func excludedUpload(name string) bool { return uploadExcludes[name] || copyRE.MatchString(name) }

// gitListed returns the files git does not ignore (tracked + untracked) of a workspace
// in a git work tree, nil when it is not one. Tracked files already deleted on disk and
// conflict copies are left out.
func gitListed(ws string) []string {
	if !gitWorkTree(ws) {
		return nil
	}
	out, err := exec.CommandContext(context.Background(), "git", "-C", ws, "ls-files", "-co", "--exclude-standard", "-z").Output()
	if err != nil {
		return nil
	}
	var list []string
	for _, f := range bytes.Split(out, []byte{0}) {
		p := string(f)
		if p == "" || copyRE.MatchString(p) || !lexists(filepath.Join(ws, filepath.FromSlash(p))) {
			continue
		}
		list = append(list, p)
	}
	return list
}

type tarBuilder struct{ tw *tar.Writer }

// add packs root/rel (recursively for dirs) under the name prefix+rel, skipping
// excluded names at any depth. Symlinks are kept as links.
func (b *tarBuilder) add(abs, name string) error {
	return filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != abs && excludedUpload(d.Name()) || p == abs && name != "." && excludedUpload(filepath.Base(abs)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(abs, p)
		if err != nil {
			return err
		}
		entry := filepath.ToSlash(filepath.Join(name, rel))
		if name == "." {
			entry = "./" + filepath.ToSlash(rel)
			if rel == "." {
				entry = "./"
			}
		}
		return b.entry(p, entry, d)
	})
}

func (b *tarBuilder) entry(p, name string, d fs.DirEntry) error {
	info, err := d.Info()
	if err != nil {
		return err
	}
	link := ""
	switch {
	case d.Type()&fs.ModeSymlink != 0:
		if link, err = os.Readlink(p); err != nil {
			return err
		}
	case !d.IsDir() && !d.Type().IsRegular():
		return nil
	}
	hdr, err := tar.FileInfoHeader(info, filepath.ToSlash(link))
	if err != nil {
		return err
	}
	hdr.Name = name
	if d.IsDir() && !strings.HasSuffix(name, "/") {
		hdr.Name += "/"
	}
	hdr.Uname, hdr.Gname = "", ""
	if err := b.tw.WriteHeader(hdr); err != nil {
		return err
	}
	if hdr.Typeflag == tar.TypeReg {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.CopyN(b.tw, f, hdr.Size)
		return err
	}
	return nil
}

// writeUpload streams the upload tar: workspace contents at the root (only listed when
// list != nil: a git work tree), each --input under its basename.
func writeUpload(w io.Writer, ws string, list []string, inputs []string) error {
	b := &tarBuilder{tw: tar.NewWriter(w)}
	if ws != "" {
		if list != nil {
			for _, p := range list {
				parts := strings.Split(p, "/")
				skip := false
				for _, part := range parts {
					skip = skip || excludedUpload(part)
				}
				if skip {
					continue
				}
				if err := b.add(filepath.Join(ws, filepath.FromSlash(p)), p); err != nil {
					return err
				}
			}
		} else if err := b.add(ws, "."); err != nil {
			return err
		}
	}
	for _, in := range inputs {
		abs, err := filepath.Abs(in)
		if err != nil {
			return err
		}
		if err := b.add(abs, filepath.Base(abs)); err != nil {
			return err
		}
	}
	return b.tw.Close()
}
