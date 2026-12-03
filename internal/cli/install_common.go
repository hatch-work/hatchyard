package cli

// Helpers shared by the verbs that install and look after the stack: up,
// add, remove, status and upgrade.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
)

const (
	// systemConfigDir is where the other verbs look for the operator key
	// unless told otherwise (see gatewayFlags).
	systemConfigDir = "/etc/hatchyard"
	// operatorKeyFile is the operator key's file name in the config dir.
	operatorKeyFile = "operator.key"
	// policyFile is the policy's file name in the config dir.
	policyFile = "policy.yaml"
	// gatewayNamespace is the namespace the gateway runs in.
	gatewayNamespace = "hatchyard"
)

// gatewayURL is the gateway's public address for a domain.
func gatewayURL(domain string) string { return "https://yard." + domain }

// installContext is cancelled when the person presses Ctrl-C.
func installContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

// stepLogger writes progress lines to w (stderr). It must never be handed a
// secret.
func stepLogger(w io.Writer) func(string) {
	return func(s string) { fmt.Fprintln(w, s) }
}

// prepareConfigDir creates dir (0700) and checks that files can be written
// there, so a permission problem shows up before anything is installed.
func prepareConfigDir(dir string) error {
	help := fmt.Sprintf("Hatchyard cannot save its files in %s. Run it as root (sudo hatchyard …) or choose another folder with --config-dir.", dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New(help)
	}
	f, err := os.CreateTemp(dir, ".hatchyard-check-*")
	if err != nil {
		return errors.New(help)
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return nil
}

// writeSecretFile writes content to a new file readable only by its owner.
// It never replaces an existing file: that returns an error matching
// os.ErrExist. The error never contains content.
func writeSecretFile(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s already exists: %w", path, os.ErrExist)
		}
		return fmt.Errorf("could not create %s: %v", path, err)
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		os.Remove(path)
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	return nil
}

// writeFile0600 replaces path with content, readable only by its owner.
func writeFile0600(path string, content []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hatchyard-*.tmp")
	if err != nil {
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, os.ErrPermission) {
		tmp.Close()
		return fmt.Errorf("could not secure %s: %v", path, err)
	}
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("could not save %s: %v", path, err)
	}
	return nil
}

// fileExists reports whether path exists.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// sentence is err's text ending with a full stop (or ? or !), so more
// sentences can follow it.
func sentence(err error) string {
	s := strings.TrimSpace(err.Error())
	if s == "" || strings.HasSuffix(s, ".") || strings.HasSuffix(s, "?") || strings.HasSuffix(s, "!") {
		return s
	}
	return s + "."
}
