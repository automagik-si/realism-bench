// Command realism-bench is the Realism Mark (Zero-Asset Procedural 3D Video Benchmark) CLI.
package main

import (
	"os"

	"automagik.si/lmark/internal/cli"
)

// Version is injected at build time via -ldflags "-X main.Version=x.y.z".
var Version = "dev"

func main() {
	cli.Main("realism-bench", Version, os.Args)
}
