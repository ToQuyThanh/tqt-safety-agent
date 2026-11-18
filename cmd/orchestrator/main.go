// Command orchestrator runs tasks in OpenShell sandboxes (see internal/orchcli).
package main

import (
	"os"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/orchcli"
)

func main() { os.Exit(orchcli.Execute()) }
