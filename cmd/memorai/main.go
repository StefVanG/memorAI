// Command memorai is the memorAI command-line interface.
package main

import (
	"os"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/mcpserver"
)

func main() {
	// The CLI's mcp command reaches the server through this hook:
	// cli cannot import mcpserver directly (the import would cycle).
	cli.RunMCP = mcpserver.Serve
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr, time.Now()))
}
