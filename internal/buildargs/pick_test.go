package buildargs

import (
	"slices"
	"strings"
	"testing"
)

// Plain and declared: given. Secret and declared: named only. Not
// declared: neither given nor said. No value is ever in the lines.
func TestPick(t *testing.T) {
	settings := []Setting{
		{Name: "A", Value: "https://api.example.com/v1", HasValue: true},
		{Name: "B", Secret: true, Value: "b-secret-value", HasValue: true},
		{Name: "C", Value: "c-plain-value", HasValue: true},
		{Name: "D", Value: "has \"quotes\" $HOME `x`\nand a newline", HasValue: true},
		{Name: "E"},
	}
	df := []byte("FROM node AS b\nARG D A\nARG E\nFROM nginx\n# ARG C\nARG B=fallback \\\n  UNSET=1\n")
	args, lines := Pick(df, settings)
	if want := []string{"D=has \"quotes\" $HOME `x`\nand a newline", "A=https://api.example.com/v1"}; !slices.Equal(args, want) {
		t.Fatalf("args %q", args)
	}
	if want := []string{"The build gets these settings as build args: D, A.", SecretWords("B")}; !slices.Equal(lines, want) {
		t.Fatalf("lines %q", lines)
	}
	part := LogPart(lines)
	if !strings.HasPrefix(part, "== settings ==\n") || !strings.Contains(part, "B is a secret, so the build doesn't get it; your app reads it when it runs.") {
		t.Fatalf("log part %q", part)
	}
	for _, s := range []string{"b-secret-value", "c-plain-value", "example.com", "quotes", "C ", "UNSET"} {
		if strings.Contains(part, s) {
			t.Fatalf("log part has %q: %q", s, part)
		}
	}
	if a, l := Pick(df, nil); a != nil || l != nil || LogPart(l) != "" {
		t.Fatalf("no settings: %q %q", a, l)
	}
}
