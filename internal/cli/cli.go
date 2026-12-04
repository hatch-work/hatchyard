// Package cli is the dispatch table behind the hatchyard binary. Each verb
// lives in its own file in this package and registers itself in init(), so two
// people can add verbs without editing the same file. main.go only calls Run.
package cli

import (
	"fmt"
	"io"
	"text/tabwriter"
)

// Version is the build version, set by the release pipeline with -ldflags.
var Version = "dev"

// GatewayImage is the gateway image this binary installs, pinned by digest.
// The release pipeline sets it with -ldflags to
// ghcr.io/hatch-work/hatchyard@sha256:<digest>. Empty in other builds.
var GatewayImage = ""

// IO is what a command writes to. Commands never touch os.Stdout directly, so
// tests can capture their output.
type IO struct {
	Stdout io.Writer
	Stderr io.Writer
}

// Command is one verb of the binary.
type Command struct {
	Name    string
	Summary string // one line, plain words, shown in the usage
	Run     func(args []string, io IO) int
}

var commands []Command

// Register adds a verb. A second registration of the same name replaces the
// first, so a test can override a verb.
func Register(c Command) {
	for i := range commands {
		if commands[i].Name == c.Name {
			commands[i] = c
			return
		}
	}
	commands = append(commands, c)
}

func unregister(name string) {
	for i := range commands {
		if commands[i].Name == name {
			commands = append(commands[:i], commands[i+1:]...)
			return
		}
	}
}

// Run dispatches args (without the program name) and returns the exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	io := IO{Stdout: stdout, Stderr: stderr}
	if len(args) == 0 {
		writeUsage(stderr)
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		writeUsage(stdout)
		return 0
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "hatchyard "+Version)
		if GatewayImage != "" {
			fmt.Fprintln(stdout, "Gateway image: "+GatewayImage)
		}
		return 0
	}
	for _, c := range commands {
		if c.Name == args[0] {
			return c.Run(args[1:], io)
		}
	}
	fmt.Fprintf(stderr, "hatchyard: %q is not a hatchyard command\n\n", args[0])
	writeUsage(stderr)
	return 2
}

func writeUsage(w io.Writer) {
	fmt.Fprint(w, "hatchyard: install a development stack and put one AI gateway in front of it\n\nUsage:\n  hatchyard <command> [flags]\n\nCommands:\n")
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	for _, c := range commands {
		fmt.Fprintf(tw, "  %s\t%s\n", c.Name, c.Summary)
	}
	fmt.Fprintf(tw, "  %s\t%s\n", "version", "Print the version")
	tw.Flush()
	fmt.Fprint(w, "\nSee docs/specs for the design.\n")
}
