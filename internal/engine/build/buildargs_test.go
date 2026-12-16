package build

import (
	"slices"
	"strings"
	"testing"
)

func TestDeclaredArgs(t *testing.T) {
	for _, c := range []struct {
		name, df string
		want     []string
	}{
		{"none", "FROM alpine\nRUN echo hi\n", nil},
		{"plain", "FROM alpine\nARG API_URL\n", []string{"API_URL"}},
		{"default", "ARG VERSION=1.2\nFROM alpine:${VERSION}\n", []string{"VERSION"}},
		{"several on a line", "FROM alpine\nARG A B=2 C=\"x y\"\n", []string{"A", "B", "C"}},
		{"quoted default with blanks", "FROM alpine\nARG GREETING='hello there' NEXT\n", []string{"GREETING", "NEXT"}},
		{"lower-case instruction", "FROM alpine\narg Mixed_Case\n", []string{"Mixed_Case"}},
		{"case-sensitive names", "FROM alpine\nARG api_url\nARG API_URL\n", []string{"api_url", "API_URL"}},
		{"every stage, each once", "FROM node AS b\nARG API_URL\nRUN build\nFROM nginx\nARG API_URL\nARG PORT=80\n", []string{"API_URL", "PORT"}},
		{"continuation", "FROM alpine\nARG A \\\n    B=1 \\\n    C\n", []string{"A", "B", "C"}},
		{"comment inside continuation", "FROM alpine\nARG A \\\n# a comment\n  B\n", []string{"A", "B"}},
		{"blank line inside continuation", "FROM alpine\nARG A \\\n\n  B\n", []string{"A", "B"}},
		{"comments", "# ARG NOT_ME\nFROM alpine\n  # ARG NOR_ME\nARG YES\n", []string{"YES"}},
		{"not an ARG", "FROM alpine\nENV ARG=1\nRUN echo ARG X\nLABEL a=ARG\n", nil},
		{"indented and tabs", "FROM alpine\n\tARG\tTABBED=1\n   ARG SPACED\n", []string{"TABBED", "SPACED"}},
		{"crlf", "FROM alpine\r\nARG A\r\nARG B=1 \\\r\n C\r\n", []string{"A", "B", "C"}},
		{"escape directive", "# escape=`\nFROM windows\nARG A `\n  B\nARG P=C:\\\nARG Q\n", []string{"A", "B", "P", "Q"}},
		{"invalid names skipped", "FROM alpine\nARG 1BAD GOOD -x=1\n", []string{"GOOD"}},
		{"last line unfinished", "FROM alpine\nARG A \\", []string{"A"}},
		{"escaped blank in default", "FROM alpine\nARG A=x\\ y B\n", []string{"A", "B"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := DeclaredArgs([]byte(c.df)); !slices.Equal(got, c.want) {
				t.Errorf("DeclaredArgs(%q) = %q, want %q", c.df, got, c.want)
			}
		})
	}
}

func TestCheckBuildArgs(t *testing.T) {
	for _, ok := range [][]string{nil, {"A=1"}, {"API_URL=https://example.com/x?y=1", "EMPTY="}} {
		if err := checkBuildArgs(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range [][]string{{"NOVALUE"}, {"1A=x"}, {"A=1", "A=2"}, {"A=a\x00b"}, {"=x"}, {strings.Repeat("A", 10) + "=" + strings.Repeat("x", MaxBuildArgBytes)}} {
		if err := checkBuildArgs(bad); err == nil {
			t.Errorf("%.40q was taken", bad)
		}
	}
	many := make([]string, MaxBuildArgs+1)
	for i := range many {
		many[i] = "A" + strings.Repeat("B", i) + "=1"
	}
	if checkBuildArgs(many) == nil {
		t.Error("too many build args were taken")
	}
}

// Build args reach kaniko as separate arguments, after its own flags, and
// never through a shell.
func TestJobBuildArgs(t *testing.T) {
	r, err := Validate(Request{Repo: GiteaCloneBase + "/yard/site.git", Ref: strings.Repeat("a", 40), Image: "registry.registry.svc.cluster.local:5000/yard/site:v1",
		Internal: true, BuildArgs: []string{"API_URL=https://example.com/api; rm -rf /", "MODE=prod"}})
	if err != nil {
		t.Fatal(err)
	}
	k := Job(r, "build-x", false).Spec.Template.Spec.Containers[0]
	if len(k.Command) != 0 {
		t.Fatal("kaniko must run its own entrypoint, not a shell")
	}
	n := len(k.Args)
	if n < 2 || k.Args[n-2] != "--build-arg=API_URL=https://example.com/api; rm -rf /" || k.Args[n-1] != "--build-arg=MODE=prod" {
		t.Fatalf("args %q", k.Args)
	}
	if _, err := Validate(Request{Repo: GiteaCloneBase + "/yard/site.git", Ref: strings.Repeat("a", 40), Image: "registry.registry.svc.cluster.local:5000/yard/site:v1",
		Internal: true, BuildArgs: []string{"bad name=1"}}); err == nil {
		t.Fatal("a bad build arg name was taken")
	}
}
