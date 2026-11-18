package task

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/lease"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/progress"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
)

// PreflightDir is preflight/<id>: a preflight pass before `run --task-id <id>`.
func (s *Service) PreflightDir(id string) string {
	return filepath.Join(s.Cfg.DataDir, "preflight", id)
}

// Reconcile (serve startup): tasks left queued/running by a process that no longer
// exists (restart, crash, kill -9) become errors. Returns their ids.
func (s *Service) Reconcile() []string {
	files, _ := filepath.Glob(filepath.Join(s.Cfg.DataDir, "tasks", "*", "status.json"))
	sort.Strings(files)
	var fixed []string
	for _, f := range files {
		dir := filepath.Dir(f)
		err := func() error {
			unlock, err := status.Lock(dir)
			if err != nil {
				return err
			}
			defer unlock()
			st, err := status.Read(dir)
			if err != nil {
				return err
			}
			if s := st.Str("status"); (s == "queued" || s == "running") && !status.Alive(st["owner"]) {
				st["status"], st["error"], st["finished"] = "error", config.Interrupted, progress.Now()
				if err := status.Write(dir, st); err != nil {
					return err
				}
				fixed = append(fixed, filepath.Base(dir))
			}
			return nil
		}()
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: reconcile %s: %v\n", filepath.Base(dir), err)
		}
	}
	if len(fixed) > 0 {
		fmt.Fprintf(os.Stderr, "+ reconcile: %d interrupted task(s) marked error: %s\n", len(fixed), strings.Join(fixed, " "))
	}
	return fixed
}

var sandboxNameRE = regexp.MustCompile(`^(task|chat|pre)-([a-f0-9]{12})$`)

// Reap deletes task-*/chat-*/pre-* sandboxes no live task owns (left by a dead
// process). Sandboxes of tasks still queued/running in a live process (e.g. a
// concurrent CLI run) are kept. Returns the deleted names.
func (s *Service) Reap(ctx context.Context) []string {
	names, err := s.Shell.List(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: sandbox list failed: %v\n", err)
		return nil
	}
	var reaped []string
	for _, name := range names {
		m := sandboxNameRE.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		st := status.Status{}
		if m[1] == "pre" { // preflight: no status.json yet: preflight/<id>/owner.json
			if data, err := os.ReadFile(filepath.Join(s.PreflightDir(m[2]), "owner.json")); err == nil {
				var owner any
				if json.Unmarshal(data, &owner) == nil {
					st = status.Status{"status": "running", "owner": owner}
				}
			}
		} else if got, err := status.Read(s.TaskDir(m[2])); err == nil {
			st = got
		}
		if v := st.Str("status"); (v == "queued" || v == "running") && status.Alive(st["owner"]) {
			continue
		}
		s.Shell.Delete(name, 0)
		reaped = append(reaped, name)
	}
	if len(reaped) > 0 {
		fmt.Fprintf(os.Stderr, "+ reaped orphan sandbox(es): %s\n", strings.Join(reaped, " "))
	}
	return reaped
}

// Sweep (serve startup) drops uploads, results/.incoming files, preflights no run
// adopted and CLI leases left behind (lease.Dir), older than UploadTTL, and `stage`
// output no run/chat adopted.
func (s *Service) Sweep(now time.Time) []string {
	cutoff := now.Add(-s.Cfg.UploadTTL)
	var removed []string
	for _, d := range []string{"uploads", ".incoming", "preflight", lease.Dir} {
		entries, _ := os.ReadDir(filepath.Join(s.Cfg.DataDir, d))
		for _, e := range entries {
			item := filepath.Join(s.Cfg.DataDir, d, e.Name())
			st, err := os.Lstat(item)
			if err != nil || !st.ModTime().Before(cutoff) {
				continue
			}
			if err := os.RemoveAll(item); err != nil {
				fmt.Fprintf(os.Stderr, "warning: sweep %s: %v\n", item, err)
				continue
			}
			removed = append(removed, item)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(s.Cfg.DataDir, "tasks"))
	for _, e := range entries {
		d := s.TaskDir(e.Name())
		if !config.IDRE.MatchString(e.Name()) || !IsStaged(d) {
			continue
		}
		st, err := os.Stat(filepath.Join(d, Staged))
		if err != nil || !st.ModTime().Before(cutoff) {
			continue
		}
		if err := os.RemoveAll(d); err != nil {
			fmt.Fprintf(os.Stderr, "warning: sweep %s: %v\n", d, err)
			continue
		}
		removed = append(removed, d)
	}
	return removed
}

// StopActive (serve shutdown): record the tasks of this process as interrupted and
// delete their sandboxes now (docker stop allows only so long).
func (s *Service) StopActive() {
	for name, dir := range s.Active() {
		_, _ = status.Update(dir, map[string]any{"status": "error", "error": config.Interrupted, "finished": progress.Now()})
		s.Shell.Delete(name, 5*time.Second)
	}
}
