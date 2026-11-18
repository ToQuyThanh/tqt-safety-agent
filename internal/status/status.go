// Package status reads and writes results/tasks/<id>/status.json. Writes are atomic
// renames; read-modify-write callers hold a per-task flock (shared with every CLI
// process on the same volume), so the server and `docker compose exec ... run`
// never lose each other's fields.
package status

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/jsonx"
)

// Status is the decoded status.json. Fields are open-ended (results, progress,
// review links), so it stays a map; numbers decode as float64.
type Status map[string]any

// Str returns a string field ("" when missing or not a string).
func (s Status) Str(key string) string {
	v, _ := s[key].(string)
	return v
}

// File is the path of a task's status.json.
func File(taskDir string) string { return filepath.Join(taskDir, "status.json") }

// Exists reports whether the task has a status.json.
func Exists(taskDir string) bool {
	_, err := os.Stat(File(taskDir))
	return err == nil
}

// Read decodes status.json.
func Read(taskDir string) (Status, error) {
	data, err := os.ReadFile(File(taskDir))
	if err != nil {
		return nil, err
	}
	var st Status
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("%s: %w", File(taskDir), err)
	}
	if st == nil {
		return nil, fmt.Errorf("%s: not a JSON object", File(taskDir))
	}
	return st, nil
}

// Write replaces status.json atomically. `state` follows `status` except while
// running, where it may be `retrying`.
func Write(taskDir string, st Status) error {
	if st.Str("status") != "running" || (st.Str("state") != "running" && st.Str("state") != "retrying") {
		st["state"] = st["status"]
	}
	data, err := jsonx.Indent(st)
	if err != nil {
		return err
	}
	tmp := filepath.Join(taskDir, "status.json."+strconv.Itoa(os.Getpid())+"."+randSuffix()+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, File(taskDir)); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Lock takes the task's exclusive status lock; call the returned func to release it.
func Lock(taskDir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(taskDir, ".status.lock"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil // closing releases the lock
}

// Update is a locked read-modify-write; returns the new status.
func Update(taskDir string, fields map[string]any) (Status, error) {
	unlock, err := Lock(taskDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := Read(taskDir)
	if err != nil {
		return nil, err
	}
	for k, v := range fields {
		st[k] = v
	}
	return st, Write(taskDir, st)
}

// Owner identifies a process across PID reuse (container restarts, reboots).
type Owner struct {
	PID   int     `json:"pid"`
	Start *string `json:"start"`
	Boot  string  `json:"boot"`
}

// Self is this process's owner marker.
func Self() Owner {
	return Owner{PID: os.Getpid(), Start: procStart(os.Getpid()), Boot: bootID()}
}

// Map is the marker as a status.json value.
func (o Owner) Map() map[string]any {
	var start any
	if o.Start != nil {
		start = *o.Start
	}
	return map[string]any{"pid": o.PID, "start": start, "boot": o.Boot}
}

// Alive reports whether the owner marker (decoded JSON) names a live process.
func Alive(owner any) bool {
	m, ok := owner.(map[string]any)
	if !ok {
		return false
	}
	pid, ok := m["pid"].(float64)
	start, _ := m["start"].(string)
	if !ok || pid != float64(int(pid)) || start == "" {
		return false
	}
	boot, _ := m["boot"].(string)
	cur := procStart(int(pid))
	return boot == bootID() && cur != nil && *cur == start
}

// procStart is the start time (clock ticks since boot) of a live process, nil if gone.
func procStart(pid int) *string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil
	}
	s := string(data)
	i := strings.LastIndex(s, ")") // comm may contain spaces
	if i < 0 {
		return nil
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 20 || fields[0] == "Z" {
		return nil
	}
	return &fields[19] // field 22 of proc(5)
}

func bootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func randSuffix() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
