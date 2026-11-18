package task

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
)

// Staged marks tasks/<id>/.staged: input/ extracted by `stage`, not yet a task.
const Staged = ".staged"

// IsStaged reports a dir made by StageInput (or StageFromDir) that no task adopted yet.
func IsStaged(taskDir string) bool {
	return fsx.IsFile(filepath.Join(taskDir, Staged)) && fsx.IsDir(filepath.Join(taskDir, "input")) &&
		!fsx.Lexists(status.File(taskDir))
}

func (s *Service) newStageDir(id string) (string, error) {
	if !config.IDRE.MatchString(id) {
		return "", taskerr.New("task id must be 12 lowercase hex chars")
	}
	dir := s.TaskDir(id)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", taskerr.New("task %s already exists", id)
		}
		return "", err
	}
	return dir, nil
}

func writeStaged(dir string, warnings []string) error {
	if warnings == nil {
		warnings = []string{}
	}
	data, _ := json.Marshal(map[string]any{"warnings": warnings})
	return os.WriteFile(filepath.Join(dir, Staged), data, 0o644)
}

// badUpload turns an extraction failure into the task error users see.
func badUpload(err error) error {
	if taskerr.Is(err) {
		return taskerr.New("bad upload: %s", err.Error())
	}
	var big fsx.ErrTooLarge
	if errors.As(err, &big) {
		return taskerr.New("bad upload: %s", big.Error())
	}
	return taskerr.New("bad upload: %s", err.Error())
}

// StageInput extracts a tar stream straight into tasks/<id>/input/ (no uploads/ copy)
// and marks it staged; run/chat --task-id <id> adopt it. Returns the warnings.
func (s *Service) StageInput(id string, r io.Reader) ([]string, error) {
	dir, err := s.newStageDir(id)
	if err != nil {
		return nil, err
	}
	var warnings []string
	if _, err := fsx.SafeExtract(r, filepath.Join(dir, "input"), s.Cfg.MaxUploadBytes, &warnings); err != nil {
		os.RemoveAll(dir)
		return nil, badUpload(err)
	}
	if err := writeStaged(dir, warnings); err != nil {
		os.RemoveAll(dir)
		return nil, badUpload(err)
	}
	return warnings, nil
}

// StageFromDir stages input/ as hard links of a local dir (chat --resume: the
// previous work/).
func (s *Service) StageFromDir(id, src string) error {
	dir, err := s.newStageDir(id)
	if err != nil {
		return err
	}
	if fsx.IsDir(src) {
		err = fsx.LinkTree(src, filepath.Join(dir, "input"))
	} else {
		err = os.Mkdir(filepath.Join(dir, "input"), 0o755)
	}
	if err == nil {
		err = writeStaged(dir, nil)
	}
	if err != nil {
		os.RemoveAll(dir)
	}
	return err
}

// claimStaged adopts a staged dir: its warnings, or ok=false when it is not (or no
// longer) staged. Unlinking .staged is the claim, so two adopters cannot both win.
func claimStaged(taskDir string) ([]string, bool) {
	if !IsStaged(taskDir) {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(taskDir, Staged))
	if err != nil {
		return nil, false
	}
	if os.Remove(filepath.Join(taskDir, Staged)) != nil {
		return nil, false
	}
	var meta struct {
		Warnings []any `json:"warnings"`
	}
	if json.Unmarshal(data, &meta) != nil {
		return []string{}, true
	}
	out := []string{}
	for _, w := range meta.Warnings {
		if str, ok := w.(string); ok {
			out = append(out, str)
		} else {
			b, _ := json.Marshal(w)
			out = append(out, string(b))
		}
	}
	return out, true
}

// SaveUpload stores an upload: a tar(.gz) archive, or a single file when filename is
// set. Skipped archive members are appended to warnings.
func (s *Service) SaveUpload(r io.Reader, length int64, filename string, warnings *[]string) (string, error) {
	if length > s.Cfg.MaxUploadBytes {
		return "", taskerr.New("upload exceeds %d MB", s.Cfg.MaxUploadBytes>>20)
	}
	id := openshell.RandHex(6)
	dest := filepath.Join(s.Cfg.DataDir, "uploads", id)
	err := func() error {
		if filename == "" {
			_, err := fsx.SafeExtract(r, dest, s.Cfg.MaxUploadBytes, warnings)
			return err
		}
		name := path.Base(filename) // a posix name: "a/b.txt" -> "b.txt", "" -> "."
		if name == "" || strings.HasPrefix(name, ".") {
			return taskerr.New("invalid filename")
		}
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return err
		}
		f, err := os.Create(filepath.Join(dest, name))
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, io.LimitReader(r, length)); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}()
	if err != nil {
		os.RemoveAll(dest)
		return "", badUpload(err)
	}
	return id, nil
}
