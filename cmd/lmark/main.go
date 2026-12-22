// Command lmark is a compatibility wrapper delegating to the Realism Mark (realism-bench) CLI.
package main

import (
	"os"

	"github.com/automagik-si/realism-bench/v2/internal/cli"
)

// Version is injected at build time via -ldflags "-X main.Version=x.y.z".
var Version = "dev"

func main() {
	cli.Main("lmark", Version, os.Args)
}
