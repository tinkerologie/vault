package main

import (
	"os"

	"github.com/tinkerologie/vault/internal/cli"
)

// Set at build time via -ldflags "-X main.<name>=<value>". The linker ignores
// a name that is not declared here (#985).
var (
	version   = "dev"
	commit    = "dev"
	buildDate = "dev"
)

func main() {
	cli.SetBuildInfo(version, commit, buildDate)
	if err := cli.Execute(); err != nil {
		os.Exit(1)
	}
}
