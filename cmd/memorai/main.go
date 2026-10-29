// Command memorai is the memorAI command-line interface.
package main

import (
	"os"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr, time.Now()))
}
