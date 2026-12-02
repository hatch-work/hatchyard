// Command genindex writes bundles/index.yaml from the embedded bundles.
// Run it from anywhere in the repository: go run ./internal/bundles/genindex
package main

import (
	"fmt"
	"os"
	"path/filepath"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "genindex:", err)
		os.Exit(1)
	}
}

func run() error {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		return err
	}
	root, err := repoRoot()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "bundles", "index.yaml"), c.Index(), 0o644)
}

func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod found above the current folder")
		}
		dir = parent
	}
}
