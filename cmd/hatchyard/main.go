// Command hatchyard is the single binary behind Hatchyard: it installs the
// stack on a Linux box (k3s, or an existing cluster given a kubeconfig),
// manages bundles from the marketplace, and runs the gateway that exposes the
// installed tools to AI clients over MCP.
//
// Nothing is implemented yet. The command prints the planned subcommands.
package main

import (
	"fmt"
	"os"
)

const version = "dev"

const usage = `hatchyard: install a development stack and put one AI gateway in front of it

Usage:
  hatchyard <command> [flags]

Commands (planned):
  up         Install the stack on this machine (k3s, or --kubeconfig for an existing cluster)
  add        Install a bundle from the marketplace, e.g. hatchyard add gitea
  remove     Remove a bundle
  keys       Manage client keys: hatchyard keys create --name claude --grant gitea:read,write
  status     Show what is installed and whether it is healthy
  serve      Run the gateway
  version    Print the version

Nothing runs yet: this is the design stage. See docs/specs for the design.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version", "--version", "-v":
		fmt.Println("hatchyard " + version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "hatchyard: %q is not implemented yet\n\n", os.Args[1])
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}
