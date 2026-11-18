// Command agent is the CLI around the orchestrator container (see internal/client).
package main

import (
	"os"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/client"
)

func main() { os.Exit(client.Execute()) }
