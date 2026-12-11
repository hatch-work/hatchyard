//go:build ignore

// gen_trusted_root fetches Sigstore's public-good trusted root through
// TUF (checked against the root built into sigstore-go) and writes it to
// trusted_root.json, which the release check embeds. Run it with
// go generate ./internal/release before each release; see
// docs/releasing.md.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
)

func main() {
	opts := tuf.DefaultOptions().WithDisableLocalCache()
	c, err := tuf.New(opts)
	if err != nil {
		fail(err)
	}
	b, err := c.GetTarget("trusted_root.json")
	if err != nil {
		fail(err)
	}
	if _, err := root.NewTrustedRootFromJSON(b); err != nil {
		fail(fmt.Errorf("the trusted root does not load: %w", err))
	}
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", "  "); err != nil {
		fail(err)
	}
	out.WriteByte('\n')
	if err := os.WriteFile("trusted_root.json", out.Bytes(), 0o644); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "gen_trusted_root:", err)
	os.Exit(1)
}
