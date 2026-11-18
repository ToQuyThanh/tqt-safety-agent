//go:build windows

package client

import (
	"os"

	"golang.org/x/sys/windows"
)

var vtEnabled bool

const cpUTF8 = 65001

// setupConsole switches the console output to UTF-8 (the orchestrator writes Vietnamese
// text and check marks) and enables ANSI sequences, restoring both on exit.
func setupConsole() func() {
	oldOut, _ := windows.GetConsoleOutputCP()
	_ = windows.SetConsoleOutputCP(cpUTF8)
	h := windows.Handle(os.Stdout.Fd())
	var mode uint32
	restoreMode := func() {}
	if windows.GetConsoleMode(h, &mode) == nil {
		if windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil {
			vtEnabled = true
			restoreMode = func() { _ = windows.SetConsoleMode(h, mode) }
		}
	}
	return func() {
		restoreMode()
		if oldOut != 0 {
			_ = windows.SetConsoleOutputCP(oldOut)
		}
	}
}

// utf8Input: answers typed into the container's TTY must arrive as UTF-8, or a
// non-UTF-8 console (cp1252/cp1258) sends bytes the orchestrator refuses (issue #21).
func utf8Input() func() {
	old, err := windows.GetConsoleCP()
	if err != nil || old == 0 || windows.SetConsoleCP(cpUTF8) != nil {
		return func() {}
	}
	return func() { _ = windows.SetConsoleCP(old) }
}

// colorOK: ANSI colours only where the console renders them.
func colorOK() bool { return vtEnabled }

// forward: Windows has no SIGTERM for children; Ctrl-C already reached the console group.
func forward(p *os.Process, s os.Signal) {}
