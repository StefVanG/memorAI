// Command memorai is the memorAI command-line interface.
package main

import (
	"os"
	"runtime/debug"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/mcpserver"
)

func main() {
	// One version for the whole binary: it reaches both the MCP
	// server's report and the version command.
	info, ok := debug.ReadBuildInfo()
	v := resolveVersion(mcpserver.Version, info, ok)
	mcpserver.Version = v
	cli.Version = v
	// The CLI's mcp command reaches the server through this hook:
	// cli cannot import mcpserver directly (the import would cycle).
	cli.RunMCP = mcpserver.Serve
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr, time.Now()))
}

// resolveVersion is the single version the binary reports. The
// ldflags value — mcpserver.Version, which the release build sets
// with -ldflags "-X …/internal/mcpserver.Version=<v>" — wins
// whenever it is not the "dev" placeholder; otherwise a
// go install …@vX.Y.Z build carries its version in the build info
// (Main.Version), while a plain go build reports "(devel)" and no
// build info at all keeps "dev".
func resolveVersion(ldflag string, info *debug.BuildInfo, ok bool) string {
	if ldflag != "dev" {
		return ldflag
	}
	if ok && info != nil && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}
