// Package openshell wraps the `openshell` CLI: sandbox create/exec/delete/list, shell
// snippets inside a sandbox and directory pushes. Every sandbox operation of the
// orchestrator goes through Shell, so tests swap in a fake binary on PATH.
package openshell

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/textutil"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/trace"
)

// PushChunk: `sandbox exec` rejects piped stdin over 4 MiB (OpenShell 0.1.8) and
// `sandbox upload` needs ssh plus a passwd entry for our uid, so pushes go in chunks
// below that cap.
const PushChunk = 3 * 1024 * 1024

// Cmd is one command run by Run.
type Cmd struct {
	Args    []string
	Stdin   io.Reader // nil: /dev/null
	Stdout  io.Writer // nil: the trace stream
	Stderr  io.Writer // nil: the trace log when active, else stderr
	Capture bool      // collect stdout/stderr in the Result instead
	Timeout time.Duration
	Quiet   bool // no "+ ..." trace line
	// Tty: stdin/stdout/stderr are the process's own (interactive pi TUI).
	Tty bool
}

// Result of a finished command.
type Result struct {
	Code           int
	Stdout, Stderr []byte
	TimedOut       bool
}

// Run starts the command and waits for it. err is set only when it could not run;
// a non-zero exit is Result.Code. On timeout (or ctx cancel) the process is killed.
func Run(ctx context.Context, c Cmd) (Result, error) {
	if !c.Quiet {
		trace.Printf("+ %s", strings.Join(c.Args, " "))
	}
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Args[0], c.Args[1:]...)
	cmd.WaitDelay = 5 * time.Second // a grandchild holding our pipes must not hang us
	var out, errb bytes.Buffer
	switch {
	case c.Tty:
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	case c.Capture:
		cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, &out, &errb
	default:
		cmd.Stdin = c.Stdin
		cmd.Stdout, cmd.Stderr = c.Stdout, c.Stderr
		if f := trace.File(); f != nil {
			if cmd.Stdout == nil {
				cmd.Stdout = f
			}
			if cmd.Stderr == nil {
				cmd.Stderr = f // openshell's spinners and notes
			}
		}
		if cmd.Stdout == nil {
			cmd.Stdout = os.Stderr // keep our own stdout clean (JSON result)
		}
		if cmd.Stderr == nil {
			cmd.Stderr = os.Stderr
		}
	}
	err := cmd.Run()
	res := Result{Stdout: out.Bytes(), Stderr: errb.Bytes()}
	if ctx.Err() != nil {
		res.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		res.Code = -1
		if !res.TimedOut {
			return res, ctx.Err()
		}
		return res, nil
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		res.Code = exit.ExitCode()
	default:
		return res, err
	}
	return res, nil
}

// Shell runs openshell.
type Shell struct {
	Bin       string // "openshell"
	OpTimeout time.Duration
}

// New returns a Shell for the openshell binary on PATH.
func New(opTimeout time.Duration) *Shell { return &Shell{Bin: "openshell", OpTimeout: opTimeout} }

// Args prefixes the openshell binary.
func (s *Shell) Args(args ...string) []string { return append([]string{s.Bin}, args...) }

// ExecArgs is `openshell sandbox exec -n NAME <opts> -- <argv>`.
func (s *Shell) ExecArgs(name string, opts []string, argv ...string) []string {
	a := s.Args("sandbox", "exec", "-n", name)
	a = append(a, opts...)
	a = append(a, "--")
	return append(a, argv...)
}

// Sh runs a shell snippet in the sandbox (quietly), optionally feeding data (< 4 MiB).
// Returns its stdout. timeout 0 = the default operation timeout.
func (s *Shell) Sh(ctx context.Context, name, script string, data []byte, timeout time.Duration) ([]byte, error) {
	if timeout == 0 {
		timeout = s.OpTimeout
	}
	res, err := Run(ctx, Cmd{Args: s.ExecArgs(name, []string{"--no-tty"}, "sh", "-c", script),
		Stdin: bytes.NewReader(data), Capture: true, Timeout: timeout, Quiet: true})
	short := textutil.Truncate(script, 80)
	if err != nil {
		return nil, fmt.Errorf("sandbox exec failed: %s: %w", short, err)
	}
	if res.TimedOut {
		return nil, fmt.Errorf("sandbox exec timed out after %ss: %s", textutil.Num(timeout.Seconds()), short)
	}
	if res.Code != 0 {
		return nil, fmt.Errorf("sandbox exec failed (%d): %s: %s", res.Code, short, tail(string(res.Stderr), 500))
	}
	return res.Stdout, nil
}

func tail(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[len(r)-n:])
	}
	return s
}

// SendFile writes r into a file in the sandbox in PushChunk pieces (the first one
// creates the file, even when r is empty). Returns bytes and chunks sent.
func (s *Shell) SendFile(ctx context.Context, name, blob string, r io.Reader) (int64, int, error) {
	buf := make([]byte, PushChunk)
	var sent int64
	chunks := 0
	for {
		n, err := io.ReadFull(r, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return sent, chunks, err
		}
		if n == 0 && chunks > 0 {
			break
		}
		op := ">>"
		if chunks == 0 {
			op = ">"
		}
		if _, err := s.Sh(ctx, name, fmt.Sprintf(`cat %s "%s"`, op, blob), buf[:n], 0); err != nil {
			return sent, chunks, err
		}
		sent += int64(n)
		chunks++
		if n < PushChunk {
			break
		}
	}
	return sent, chunks, nil
}

// PushDir copies a local dir into the sandbox: a gzip'd tar sent in chunks, appended
// to a file under /sandbox, then extracted. Works for any size. Returns compressed
// bytes sent.
func (s *Shell) PushDir(ctx context.Context, name, src, dest string, xferTimeout time.Duration) (int64, error) {
	blob := "/sandbox/.push-" + RandHex(4) + ".tgz"
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(WriteTarGz(pw, src)) }()
	sent, chunks, err := s.SendFile(ctx, name, blob, pr)
	pr.CloseWithError(errors.New("push aborted")) // stops the packer on failure
	if err != nil {
		return sent, fmt.Errorf("pushing %s: %w", src, err)
	}
	script := fmt.Sprintf(`mkdir -p "%s" && tar -C "%s" -xzf "%s"; rc=$?; rm -f "%s"; exit $rc`, dest, dest, blob, blob)
	if _, err := s.Sh(ctx, name, script, nil, xferTimeout); err != nil {
		return sent, err
	}
	trace.Printf("+ pushed %s -> %s:%s (%.1f MiB gz, %d chunk(s))", src, name, dest, float64(sent)/(1<<20), chunks)
	return sent, nil
}

// WriteTarGz writes src as a gzip'd tar of "./<path>" entries (symlinks kept as links).
func WriteTarGz(w io.Writer, src string) error {
	gz, err := gzip.NewWriterLevel(w, 1)
	if err != nil {
		return err
	}
	if err := WriteTar(gz, src, "."); err != nil {
		return err
	}
	return gz.Close()
}

// WriteTar writes the tree under src with entry names under prefix ("." -> "./a").
func WriteTar(w io.Writer, src, prefix string) error {
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		return AddTarEntry(tw, p, TarName(prefix, filepath.ToSlash(rel)), d)
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// TarName is the entry name of rel under prefix: "." keeps GNU tar's "./a" form.
func TarName(prefix, rel string) string {
	if prefix == "." {
		if rel == "." {
			return "./"
		}
		return "./" + rel
	}
	if rel == "." {
		return prefix
	}
	return prefix + "/" + rel
}

// AddTarEntry adds one file system entry (regular file, dir or symlink) as name.
func AddTarEntry(tw *tar.Writer, p, name string, d fs.DirEntry) error {
	info, err := d.Info()
	if err != nil {
		return err
	}
	link := ""
	if d.Type()&fs.ModeSymlink != 0 {
		if link, err = os.Readlink(p); err != nil {
			return err
		}
	} else if !d.IsDir() && !d.Type().IsRegular() {
		return nil // fifos, sockets, devices: never packed
	}
	hdr, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	if d.IsDir() && !strings.HasSuffix(name, "/") {
		name += "/"
	}
	hdr.Name = name
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if hdr.Typeflag == tar.TypeReg {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := io.CopyN(tw, f, hdr.Size); err != nil {
			return err
		}
	}
	return nil
}

// RandHex returns n random bytes as hex.
func RandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// EnsureGateway registers the compose gateway (cheap, idempotent, not persisted).
func (s *Shell) EnsureGateway(ctx context.Context, url string) {
	_, _ = Run(ctx, Cmd{Args: s.Args("gateway", "add", url, "--local", "--name", "compose"), Capture: true})
	_, _ = Run(ctx, Cmd{Args: s.Args("gateway", "select", "compose"), Capture: true})
}

// Create starts a sandbox from image with a policy and provider credentials.
func (s *Shell) Create(ctx context.Context, name, image, policyFile string, providers []string) error {
	args := s.Args("sandbox", "create", "--name", name, "--from", image, "--policy", policyFile)
	for _, p := range providers {
		args = append(args, "--provider", p)
	}
	args = append(args, "--detach", "--", "sleep", "infinity")
	res, err := Run(ctx, Cmd{Args: args, Timeout: s.OpTimeout})
	if err != nil {
		return err
	}
	if res.TimedOut {
		return fmt.Errorf("sandbox create %s timed out after %ss", name, textutil.Num(s.OpTimeout.Seconds()))
	}
	if res.Code != 0 {
		return fmt.Errorf("command '%s' returned non-zero exit status %d", strings.Join(args, " "), res.Code)
	}
	return nil
}

// Delete removes a sandbox. Best effort; never fails (runs in cleanup paths).
// timeout 0 = the default operation timeout.
func (s *Shell) Delete(name string, timeout time.Duration) {
	if timeout == 0 {
		timeout = s.OpTimeout
	}
	// A fresh context: deletion must happen even when the task's context is cancelled.
	res, err := Run(context.Background(), Cmd{Args: s.Args("sandbox", "delete", name), Capture: true, Timeout: timeout})
	if err != nil || res.TimedOut {
		why := "timed out"
		if err != nil {
			why = err.Error()
		}
		fmt.Fprintf(os.Stderr, "warning: deleting sandbox %s failed: %s\n", name, why)
	}
}

// List returns the sandbox names.
func (s *Shell) List(ctx context.Context) ([]string, error) {
	res, err := Run(ctx, Cmd{Args: s.Args("sandbox", "list", "--names"), Capture: true, Timeout: s.OpTimeout})
	if err != nil {
		return nil, err
	}
	if res.TimedOut {
		return nil, errors.New("timed out")
	}
	if res.Code != 0 {
		return nil, errors.New(tail(strings.TrimSpace(string(res.Stderr)), 300))
	}
	return strings.Fields(string(res.Stdout)), nil
}
