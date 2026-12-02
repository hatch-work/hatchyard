// Command hatchyard is the single binary behind Hatchyard: it installs the
// stack on a Linux box (k3s, or an existing cluster given a kubeconfig),
// manages bundles from the marketplace, and runs the gateway that exposes the
// installed tools to AI clients over MCP.
//
// Each verb registers itself in internal/cli; this file only dispatches.
package main

import (
	"os"

	"github.com/hatch-work/hatchyard/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
