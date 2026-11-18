//go:build !windows

package client

import "os"

func setupConsole() func() { return func() {} }

// utf8Input: Unix terminals pass bytes through; nothing to switch.
func utf8Input() func() { return func() {} }

func colorOK() bool { return true }

func forward(p *os.Process, s os.Signal) { _ = p.Signal(s) }
