// Package orchtest holds the orchestrator's stability tests, without Docker. A fake
// `openshell` (this test binary, re-executed through a symlink first on PATH) emulates
// sandbox create/exec/list/delete: each sandbox is a local dir and "/sandbox" in exec
// arguments is rewritten to <dir>/sandbox. `pi` is emulated by $FAKE_PI_SCRIPT (a shell
// snippet run in the workdir) followed by one assistant message_end event. The same
// binary also runs as `orchestrator` and `agent` for CLI-level tests.
package orchtest

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/client"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/orchcli"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/task"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/trace"
)

var repo, binDir string

func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "openshell":
		os.Exit(fakeOpenshell(os.Args[1:]))
	case "orchestrator":
		os.Exit(orchcli.Execute())
	case "agent":
		os.Exit(client.Execute())
	}
	wd, _ := os.Getwd()
	repo = filepath.Clean(filepath.Join(wd, "..", ".."))
	base, err := os.MkdirTemp("", "orch-test-")
	if err != nil {
		panic(err)
	}
	exe, _ := os.Executable()
	binDir = filepath.Join(base, "bin")
	_ = os.MkdirAll(binDir, 0o755)
	for _, n := range []string{"openshell", "orchestrator", "agent"} {
		if err := os.Symlink(exe, filepath.Join(binDir, n)); err != nil {
			panic(err)
		}
	}
	os.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	for k, v := range map[string]string{"HARNESS_DIR": filepath.Join(repo, "harness"),
		"POLICY_DIR": filepath.Join(repo, "policies"), "PROVIDER_DIR": filepath.Join(repo, "providers"),
		"DEFAULT_PROVIDER": "vertex", "GOOGLE_CLOUD_API_KEY": "fake-test-value",
		// git in the fake sandbox must not see the developer's global config (signing, hooks).
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1"} {
		os.Setenv(k, v)
	}
	for _, k := range []string{"GEMINI_API_KEY", "DEEPSEEK_API_KEY", "GOOGLE_CLOUD_PROJECT", "DEFAULT_MODEL"} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(base)
	os.Exit(code)
}

// ------------------------------------------------------------------ fake openshell

func fakeOpenshell(argv []string) int {
	root := os.Getenv("FAKE_OS_ROOT")
	if f, err := os.OpenFile(filepath.Join(root, "calls.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644); err == nil {
		line := strings.ReplaceAll(strings.Join(argv, " "), "\n", `\n`)
		if len(line) > 400 {
			line = line[:400]
		}
		fmt.Fprintln(f, line)
		f.Close()
	}
	hang := func(op string) {
		if os.Getenv("FAKE_HANG") == op {
			time.Sleep(time.Hour)
		}
	}
	if len(argv) == 0 || argv[0] != "sandbox" {
		return 0 // gateway add/select, status, provider ...
	}
	cmd, rest := argv[1], argv[2:]
	boxes := filepath.Join(root, "boxes")
	_ = os.MkdirAll(boxes, 0o755)
	box := func(n string) string { return filepath.Join(boxes, n) }
	switch cmd {
	case "create":
		hang("create")
		for i, a := range rest {
			if a == "--name" {
				_ = os.MkdirAll(filepath.Join(box(rest[i+1]), "sandbox", "work"), 0o755)
			}
		}
		return 0
	case "delete":
		hang("delete")
		os.RemoveAll(box(rest[0]))
		return 0
	case "list":
		entries, _ := os.ReadDir(boxes)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		fmt.Println(strings.Join(names, "\n"))
		return 0
	case "exec":
	default:
		return 2
	}
	var name, workdir string
	timeout := 0
	env := os.Environ()
	i := 0
	for rest[i] != "--" {
		switch rest[i] {
		case "-n":
			name = rest[i+1]
			i += 2
		case "--workdir":
			workdir = rest[i+1]
			i += 2
		case "--timeout":
			timeout, _ = strconv.Atoi(rest[i+1])
			i += 2
		case "--env":
			env = append(env, rest[i+1])
			i += 2
		default:
			i++ // --tty / --no-tty
		}
	}
	cmdv := append([]string(nil), rest[i+1:]...)
	if !fsx.IsDir(box(name)) {
		fmt.Fprintf(os.Stderr, "sandbox %s not found\n", name)
		return 1
	}
	rootDir := box(name)
	fix := func(s string) string { return strings.ReplaceAll(s, "/sandbox", rootDir+"/sandbox") }
	for i := range cmdv {
		cmdv[i] = fix(cmdv[i])
	}
	for i := range env {
		env[i] = fix(env[i])
	}
	if fail := os.Getenv("FAKE_FAIL"); fail != "" {
		for _, a := range cmdv {
			if strings.Contains(a, fail) {
				fmt.Fprintln(os.Stderr, "injected failure")
				return 255
			}
		}
	}
	if cmdv[0] == "pi" {
		if f, err := os.OpenFile(filepath.Join(root, "pi-args.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644); err == nil {
			b, _ := json.Marshal(cmdv)
			fmt.Fprintln(f, string(b))
			f.Close()
		}
		ev, _ := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
			"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "fake done"}},
			"usage": map[string]any{"input": 1, "output": 2, "cost": map[string]any{"total": 0}}}})
		env = append(env, "FAKE_PI_EVENT="+string(ev))
		cmdv = []string{"sh", "-c", os.Getenv("FAKE_PI_SCRIPT") + "\nprintf \"%s\\n\" \"$FAKE_PI_EVENT\"; exit ${FAKE_PI_RC:-0}"}
	}
	cwd := rootDir
	if workdir != "" {
		cwd = fix(workdir)
	}
	_ = os.MkdirAll(cwd, 0o755)
	if timeout == 0 {
		path, err := exec.LookPath(cmdv[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 127
		}
		_ = os.Chdir(cwd)
		err = syscall.Exec(path, cmdv, env)
		fmt.Fprintln(os.Stderr, err)
		return 127
	}
	c := exec.Command(cmdv[0], cmdv[1:]...)
	c.Dir, c.Env = cwd, env
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		return 127
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
		return c.ProcessState.ExitCode()
	case <-time.After(time.Duration(timeout) * time.Second):
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		<-done
		return 124
	}
}

// ------------------------------------------------------------------ per-test env

type env struct {
	t               *testing.T
	tmp, data, fake string
	svc             *task.Service
	stderrPath      string
}

func setup(t *testing.T) *env {
	t.Helper()
	tmp := t.TempDir()
	e := &env{t: t, tmp: tmp, data: filepath.Join(tmp, "data"), fake: filepath.Join(tmp, "os")}
	must(t, os.MkdirAll(e.data, 0o755))
	must(t, os.MkdirAll(filepath.Join(e.fake, "boxes"), 0o755))
	for _, k := range []string{"FAKE_PI_SCRIPT", "FAKE_HANG", "FAKE_FAIL", "FAKE_PI_RC", "FAKE_TASK_DIR"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("FAKE_OS_ROOT", e.fake)
	t.Setenv("DATA_DIR", e.data)
	cfg, err := config.Load(nil)
	must(t, err)
	cfg.SlotPoll = 50 * time.Millisecond
	e.svc = task.New(cfg)
	// Orchestrator chatter (+ commands, warnings) goes to a per-test file, not the report.
	e.stderrPath = filepath.Join(tmp, "orchestrator-stderr.log")
	f, err := os.Create(e.stderrPath)
	must(t, err)
	saved := os.Stderr
	os.Stderr = f
	t.Cleanup(func() {
		os.Stderr = saved
		_ = trace.SetLog("")
		f.Close()
	})
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) box(name string) string { return filepath.Join(e.fake, "boxes", name) }

func (e *env) makeBox(name string) string {
	work := filepath.Join(e.box(name), "sandbox", "work")
	must(e.t, os.MkdirAll(work, 0o755))
	return work
}

func (e *env) opts(profile string) config.Options {
	o, err := e.svc.Cfg.ResolveOptions(profile, "", "", "", "")
	must(e.t, err)
	return o
}

func (e *env) taskDir(id string) string { return filepath.Join(e.data, "tasks", id) }

func (e *env) status(id string) status.Status {
	st, err := status.Read(e.taskDir(id))
	must(e.t, err)
	return st
}

func (e *env) newTask(prompt string, opts config.Options, mode, id string) string {
	id, err := e.svc.NewTask(prompt, opts, "", "", mode, id)
	must(e.t, err)
	return id
}

func (e *env) stderrText() string {
	data, _ := os.ReadFile(e.stderrPath)
	return string(data)
}

// cli runs the orchestrator binary (this test binary under that name).
func (e *env) cli(stdin []byte, args ...string) (stdout, stderr string, code int) {
	cmd := exec.Command(filepath.Join(binDir, "orchestrator"), args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	err := cmd.Run()
	code = 0
	if err != nil {
		var ee *exec.ExitError
		if ok := asExit(err, &ee); ok {
			code = ee.ExitCode()
		} else {
			e.t.Fatal(err)
		}
	}
	return out.String(), errb.String(), code
}

func asExit(err error, target **exec.ExitError) bool { return errors.As(err, target) }

func randID() string {
	b := make([]byte, 6)
	f, _ := os.Open("/dev/urandom")
	defer f.Close()
	_, _ = io.ReadFull(f, b)
	return fmt.Sprintf("%x", b)
}

func write(t *testing.T, p, content string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(content), 0o644))
}

func read(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	must(t, err)
	return string(data)
}

func exists(p string) bool { return fsx.Lexists(p) }

// tarOf packs a dir as "./..." entries plus extra raw members.
func tarOf(t *testing.T, src string, extra ...tarMember) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if src != "" {
		must(t, filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(src, p)
			name := "./" + filepath.ToSlash(rel)
			if rel == "." {
				name = "./"
			}
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = name
			if info.IsDir() && !strings.HasSuffix(name, "/") {
				hdr.Name += "/"
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				data, _ := os.ReadFile(p)
				_, err = tw.Write(data)
			}
			return err
		}))
	}
	for _, m := range extra {
		hdr := &tar.Header{Name: m.name, Mode: 0o644, ModTime: time.Now()}
		if m.link != "" {
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, m.link
		} else {
			hdr.Typeflag, hdr.Size = tar.TypeReg, int64(len(m.data))
		}
		must(t, tw.WriteHeader(hdr))
		if m.link == "" {
			_, err := tw.Write(m.data)
			must(t, err)
		}
	}
	must(t, tw.Close())
	return buf.Bytes()
}

type tarMember struct {
	name, link string
	data       []byte
}

func file(name, data string) tarMember { return tarMember{name: name, data: []byte(data)} }
func link(name, to string) tarMember   { return tarMember{name: name, link: to} }

func ino(t *testing.T, p string) [2]uint64 {
	t.Helper()
	st, err := os.Lstat(p)
	must(t, err)
	s := st.Sys().(*syscall.Stat_t)
	return [2]uint64{uint64(s.Dev), s.Ino}
}

func treeText(t *testing.T, root string) map[string]string {
	t.Helper()
	files, err := fsx.TreeFiles(root)
	must(t, err)
	out := map[string]string{}
	for p, f := range files {
		out[p] = read(t, f)
	}
	return out
}

func eq[T comparable](t *testing.T, got, want T, msg ...any) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v %v", got, want, fmt.Sprint(msg...))
	}
}

func contains(t *testing.T, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Fatalf("%q not in:\n%s", sub, s)
	}
}

func notContains(t *testing.T, s, sub string) {
	t.Helper()
	if strings.Contains(s, sub) {
		t.Fatalf("%q unexpectedly in:\n%s", sub, s)
	}
}

func mapEq(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// roundTrip passes a value through JSON, as it is stored in status.json.
func roundTrip(v any) map[string]any {
	var out map[string]any
	_ = json.Unmarshal([]byte(jsonOf(v)), &out)
	return out
}

func waitFor(t *testing.T, d time.Duration, cond func() bool, why func() string) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	msg := "timed out"
	if why != nil {
		msg += ": " + why()
	}
	t.Fatal(msg)
}

func inherit(given map[string]string, prev status.Status) map[string]string {
	return task.InheritOptions(given, prev)
}
