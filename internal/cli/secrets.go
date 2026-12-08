package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	stdio "io"
	"os"
	"strings"
)

// Stdin is where `secrets set` reads a value from, so a token never has to be
// typed on a command line (shell history, process lists). Tests replace it.
var Stdin stdio.Reader = os.Stdin

func init() {
	Register(Command{Name: "secrets", Summary: "Store or remove a building block's token: secrets set gitea api-token (value read from stdin)", Run: runSecrets})
}

func runSecrets(args []string, io IO) int {
	if len(args) == 0 {
		return fail2(io, "secrets needs a subcommand: set or delete")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "set":
		return secretsSet(rest, io)
	case "delete":
		return secretsDelete(rest, io)
	}
	return fail2(io, fmt.Sprintf("%q is not a secrets subcommand; use set or delete", sub))
}

func secretsSet(args []string, io IO) int {
	fs := newFlagSet("secrets set", io)
	var gf gatewayFlags
	gf.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		return fail2(io, "secrets set needs the building block and the secret name, e.g. secrets set gitea api-token")
	}
	bundle, name := fs.Arg(0), fs.Arg(1)
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stderr, "Paste the value for %s/%s and press Enter (it is not shown): ", bundle, name)
	line, err := bufio.NewReader(Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, stdio.EOF) {
		return fail(io, fmt.Errorf("the value could not be read"))
	}
	value := strings.TrimRight(line, "\r\n")
	if strings.TrimSpace(value) == "" {
		return fail(io, fmt.Errorf("the value was empty; nothing stored"))
	}
	if err := c.PutSecret(context.Background(), bundle, name, []byte(value)); err != nil {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stdout, "The secret %s/%s is stored in the gateway. Its tools can use it now.\n", bundle, name)
	return 0
}

func secretsDelete(args []string, io IO) int {
	fs := newFlagSet("secrets delete", io)
	var gf gatewayFlags
	gf.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		return fail2(io, "secrets delete needs the building block and the secret name")
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	if err := c.DeleteSecret(context.Background(), fs.Arg(0), fs.Arg(1)); err != nil {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stdout, "The secret %s/%s is gone. Tools that needed it will fail until a new one is set.\n", fs.Arg(0), fs.Arg(1))
	return 0
}
