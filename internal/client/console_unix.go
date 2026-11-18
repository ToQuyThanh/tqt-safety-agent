//go:build !windows

package client

import (
	"os"
	"os/exec"
	"syscall"
)

func setupConsole() func() { return func() {} }

// utf8Input: Unix terminals pass bytes through; nothing to switch.
func utf8Input() func() { return func() {} }

func colorOK() bool { return true }

func forward(p *os.Process, s os.Signal) { _ = p.Signal(s) }

// ownGroup starts cmd in its own process group: the terminal's Ctrl-C reaches only us.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
