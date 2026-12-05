// Command lmark is a compatibility wrapper delegating to the Realism Mark (realism-bench) CLI.
package main

import (
	"os"

	"automagik.si/lmark/internal/cli"
)

// Version is injected at build time via -ldflags "-X main.Version=x.y.z".
var Version = "dev"

func main() {
	cli.Main("lmark", Version, os.Args)
}
