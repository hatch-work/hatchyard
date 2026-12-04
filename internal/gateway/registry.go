package gateway

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// toolSuffixPattern is the part after "<bundle>.": snake_case.
var toolSuffixPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// validateBundle checks the spec's rules (section 4) and reports the first
// violation in one plain sentence. Caller holds mu.
func (g *Gateway) validateBundle(b Bundle) error {
	if !namePattern.MatchString(b.Name) {
		return fmt.Errorf("bundle name %q must be lower-case letters, digits and dashes, starting with a letter", b.Name)
	}
	if strings.HasPrefix(b.Name, AppToolBundlePrefix) {
		// An app's tool bundle holds the token its bootstrap made; nobody
		// may register one with an upstream of their choosing.
		return fmt.Errorf("bundle names starting with %s are kept for apps' own tools", AppToolBundlePrefix)
	}
	// A catalog bundle whose manifest has no tools (a controller such as
	// rollouts) is registered empty, so it is listed as installed.
	if len(b.Tools) == 0 && len(b.GrantOnly) == 0 && !(g.catalog[b.Name] && catalogToolless(b.Name)) {
		return fmt.Errorf("bundle %s has no tools; a bundle needs at least one tool or a grant-only scope", b.Name)
	}
	tools := map[string]bool{}
	for _, t := range b.Tools {
		suffix, ok := strings.CutPrefix(t.Name, b.Name+".")
		if !ok {
			return fmt.Errorf("tool %q must be named %s.<name>", t.Name, b.Name)
		}
		if !toolSuffixPattern.MatchString(suffix) {
			return fmt.Errorf("tool %q: the part after %s. must be snake_case (lower-case letters, digits and underscores)", t.Name, b.Name)
		}
		if tools[t.Name] {
			return fmt.Errorf("tool %s is listed twice", t.Name)
		}
		tools[t.Name] = true
		if strings.TrimSpace(t.Description) == "" {
			return fmt.Errorf("tool %s has no description", t.Name)
		}
		if t.Handler == nil && len(t.Upstream) == 0 {
			return fmt.Errorf("tool %s has neither a handler nor an upstream", t.Name)
		}
		if len(t.InputSchema) > 0 {
			if err := validateInputSchema(t.InputSchema); err != nil {
				return fmt.Errorf("tool %s: input_schema %s", t.Name, err)
			}
		}
		if len(t.Upstream) > 0 {
			var head struct {
				Kind string `json:"kind"`
			}
			if err := json.Unmarshal(t.Upstream, &head); err != nil {
				return fmt.Errorf("tool %s: upstream is not valid JSON: %v", t.Name, err)
			}
			if head.Kind == "" {
				return fmt.Errorf("tool %s: upstream has no \"kind\"", t.Name)
			}
			if head.Kind == "http" {
				if err := validateHTTPUpstream(t.Name, t.Upstream); err != nil {
					return err
				}
			}
		}
	}
	scopes := make([]string, 0, len(b.Scopes))
	for s := range b.Scopes {
		scopes = append(scopes, s)
	}
	sort.Strings(scopes)
	grantOnly := map[string]bool{}
	for _, s := range b.GrantOnly {
		grantOnly[s] = true
	}
	covered := map[string]bool{}
	for _, scope := range scopes {
		if len(b.Scopes[scope]) == 0 && !grantOnly[scope] {
			return fmt.Errorf("bundle %s: scope %s lists no tools; a scope needs tools unless it is named in grant_only", b.Name, scope)
		}
		if scope == OperatorGrant || scope == ObserverGrant {
			return fmt.Errorf("bundle %s: the scope name %q is reserved", b.Name, scope)
		}
		if !namePattern.MatchString(scope) {
			return fmt.Errorf("bundle %s: scope name %q must be lower-case letters, digits and dashes, starting with a letter", b.Name, scope)
		}
		for _, tool := range b.Scopes[scope] {
			if !tools[tool] {
				return fmt.Errorf("bundle %s: scope %s names %s, which is not a tool of this bundle", b.Name, scope, tool)
			}
			covered[tool] = true
		}
	}
	for _, t := range b.Tools {
		if !covered[t.Name] {
			return fmt.Errorf("bundle %s: tool %s is in no scope, so no key could ever call it", b.Name, t.Name)
		}
	}
	return nil
}

// validateInputSchema requires a JSON object schema of type object, which is
// what the MCP SDK accepts; anything else would make every /mcp request fail.
func validateInputSchema(raw json.RawMessage) error {
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return fmt.Errorf("must be a JSON object describing the arguments")
	}
	if t, _ := schema["type"].(string); t != "object" {
		return fmt.Errorf("must have \"type\": \"object\"")
	}
	return nil
}
