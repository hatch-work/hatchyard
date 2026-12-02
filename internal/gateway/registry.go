package gateway

import (
	"fmt"
	"strings"
)

// validateBundle checks the spec's rules (section 4). Caller holds mu.
// Task 4 extends this; for now it checks what the keys and store need.
func (g *Gateway) validateBundle(b Bundle) error {
	if !namePattern.MatchString(b.Name) {
		return fmt.Errorf("bundle name %q must be lower-case letters, digits and dashes, starting with a letter", b.Name)
	}
	for _, t := range b.Tools {
		if !strings.HasPrefix(t.Name, b.Name+".") {
			return fmt.Errorf("tool %q must be named %s.<name>", t.Name, b.Name)
		}
		if owner, taken := g.ownerOf(t.Name); taken && owner != b.Name {
			return fmt.Errorf("tool %s is already registered by bundle %s", t.Name, owner)
		}
	}
	return nil
}

// ownerOf returns which bundle registered a tool name. Caller holds mu.
func (g *Gateway) ownerOf(tool string) (string, bool) {
	for name, b := range g.bundles {
		for _, t := range b.Tools {
			if t.Name == tool {
				return name, true
			}
		}
	}
	return "", false
}
