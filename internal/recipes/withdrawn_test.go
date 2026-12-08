package recipes

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	shipped "github.com/hatch-work/hatchyard/recipes"
)

const goodWithdrawn = `withdrawn:
  - version: 2.5.12
    revision: 1
    date: 2026-12-08
    reason: The upstream release was compromised.
    action: Rotate the keys this app could read
  - version: "2.5"
    revision: 3
    date: 2026-12-01
    reason: The image could be made to run any command.
    action: Upgrade now.
`

func TestParseWithdrawn(t *testing.T) {
	ws, vs := ParseWithdrawn("x/withdrawn.yaml", []byte(goodWithdrawn), "2.5.13", 1)
	if len(vs) > 0 || len(ws) != 2 || ws[0].Version != "2.5.12" || ws[0].Revision != 1 || ws[0].Date != "2026-12-08" || ws[1].Action != "Upgrade now." {
		t.Fatalf("got %+v %v", ws, vs)
	}
	// Versions compare as the catalog orders them: 2.5 is 2.5.0.
	if w := FindWithdrawal(ws, "2.5.0", 3); w == nil || w.Reason != "The image could be made to run any command." {
		t.Errorf("2.5.0 r3: %+v", w)
	}
	if w := FindWithdrawal(ws, "2.5.12", 2); w != nil {
		t.Errorf("2.5.12 r2 is not withdrawn: %+v", w)
	}
	// An empty file is no marks.
	if ws, vs := ParseWithdrawn("x/withdrawn.yaml", nil, "1.0.0", 1); len(ws) != 0 || len(vs) != 0 {
		t.Errorf("empty: %+v %v", ws, vs)
	}

	for _, c := range []struct{ name, file, want string }{
		{"the current revision", "withdrawn:\n  - {version: 2.5.13, revision: 1, date: 2026-12-08, reason: r, action: a}\n", "is not older than the version 2.5.13 revision 1"},
		{"a newer revision", "withdrawn:\n  - {version: 2.6.0, revision: 1, date: 2026-12-08, reason: r, action: a}\n", "ship a new revision that fixes it first"},
		{"twice", "withdrawn:\n  - {version: 2.5.12, revision: 1, date: 2026-12-08, reason: r, action: a}\n  - {version: v2.5.12, revision: 1, date: 2026-12-08, reason: r, action: a}\n", "listed twice"},
		{"no reason", "withdrawn:\n  - {version: 2.5.12, revision: 1, date: 2026-12-08, action: a}\n", "reason is required"},
		{"no action", "withdrawn:\n  - {version: 2.5.12, revision: 1, date: 2026-12-08, reason: r}\n", "action is required"},
		{"no revision", "withdrawn:\n  - {version: 2.5.12, date: 2026-12-08, reason: r, action: a}\n", "revision is required"},
		{"a bad date", "withdrawn:\n  - {version: 2.5.12, revision: 1, date: last week, reason: r, action: a}\n", "must be YYYY-MM-DD"},
		{"markup", "withdrawn:\n  - {version: 2.5.12, revision: 1, date: 2026-12-08, reason: <b>r</b>, action: a}\n", "without < or >"},
		{"too long", "withdrawn:\n  - {version: 2.5.12, revision: 1, date: 2026-12-08, reason: r, action: " + strings.Repeat("a", 301) + "}\n", "at most 300"},
		{"an unknown field", "withdrawn:\n  - {version: 2.5.12, revision: 1, date: 2026-12-08, reason: r, action: a, sha256: x}\n", "sha256"},
		{"something else", "revoked: []\n", "revoked"},
	} {
		_, vs := ParseWithdrawn("x/withdrawn.yaml", []byte(c.file), "2.5.13", 1)
		if len(vs) == 0 || !strings.Contains(vs.Error(), c.want) || vs[0].Rule != RuleWithdrawn {
			t.Errorf("%s: got %v, want %q", c.name, vs, c.want)
		}
	}
}

// withMarks is the shipped recipes with a withdrawn.yaml for name.
func withMarks(t *testing.T, name, file string) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	err := fs.WalkDir(shipped.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(shipped.FS, p)
		m[p] = &fstest.MapFile{Data: b}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	m[name+"/"+WithdrawnFile] = &fstest.MapFile{Data: []byte(file)}
	return m
}

func TestLoadReadsWithdrawnWithoutChangingAnyDigest(t *testing.T) {
	// postgres is required by other recipes: a mark on it must change
	// neither its digest nor theirs, or installs would look tampered with.
	plain, err := LoadAll(shipped.FS, BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	pg := plain["postgres"]
	if len(pg.Withdrawn) != 0 {
		t.Fatalf("a shipped recipe has marks: %+v", pg.Withdrawn)
	}
	marked := withMarks(t, "postgres", "withdrawn:\n  - {version: \"0.1\", revision: 1, date: 2026-12-08, reason: r, action: a}\n")
	all, err := LoadAll(marked, BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	if len(all["postgres"].Withdrawn) != 1 {
		t.Fatalf("marks not read: %+v", all["postgres"].Withdrawn)
	}
	for n := range plain {
		before, err := Digest(shipped.FS, n)
		if err != nil {
			t.Fatal(err)
		}
		after, err := Digest(marked, n)
		if err != nil {
			t.Fatal(err)
		}
		if before != after {
			t.Errorf("%s: the digest changed when postgres got a withdrawn mark", n)
		}
	}

	// A broken file stops the load, like a broken recipe.
	bad := withMarks(t, "postgres", "withdrawn:\n  - {version: \"99.0\", revision: 1, date: 2026-12-08, reason: r, action: a}\n")
	var vs Violations
	if _, err := LoadAll(bad, BuiltinTypes); !errors.As(err, &vs) || !strings.Contains(err.Error(), "postgres/withdrawn.yaml") {
		t.Fatalf("a mark on a newer revision loaded: %v", err)
	}
}
