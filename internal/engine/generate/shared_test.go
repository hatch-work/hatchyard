package generate_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

const sharedAppID = "0123456789abcdef0123456789abcdef"

var sharedAdmin = shareddb.Admin{Password: "SharedAdminPassword0123456789abc", Key: "shared-key"}

func sharedExports(t *testing.T, s map[string]*recipes.Recipe) map[string]recipes.Export {
	t.Helper()
	name, err := shareddb.DatabaseName(sharedAppID, "db")
	if err != nil {
		t.Fatal(err)
	}
	x, err := shareddb.Postgres.Exports(s["postgres"], shareddb.Database{Name: name, Password: "AppDatabasePassword0123456789abc"}, "yard.example.com")
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func sharedInstance(t *testing.T, in shareddb.Instance, s map[string]*recipes.Recipe) *recipes.Resolved {
	t.Helper()
	res, err := in.Resolve(s[in.Recipe], sharedAdmin, "yard.example.com")
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// The instance's side: only the app's own pods, from its namespace, on
// the instance's one port.
func TestSharedAccessGolden(t *testing.T) {
	o, err := generate.SharedAccess("postgres", sharedAppID, "chat")
	if err != nil {
		t.Fatal(err)
	}
	got, err := generate.YAML([]generate.Object{o})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join("testdata", "shared-access.golden.yaml")
	if *update {
		if err := os.WriteFile(file, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if !bytes.Equal(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), got) {
		t.Errorf("output differs from %s; run go test ./internal/engine/generate -update and review the diff", file)
	}
	for _, bad := range []struct{ inst, id, app string }{
		{"oracle", sharedAppID, "chat"}, {"postgres", "not-an-id", "chat"}, {"postgres", sharedAppID, "Chat; x"}, {"postgres", sharedAppID, ""},
	} {
		if _, err := generate.SharedAccess(bad.inst, bad.id, bad.app); err == nil {
			t.Errorf("SharedAccess(%q, %q, %q) accepted", bad.inst, bad.id, bad.app)
		}
	}
	// An unknown shared instance is refused in the app's policy too.
	pg := sharedInstance(t, shareddb.Postgres, shipped(t))
	if _, err := generate.Generate(pg, generate.App{Shared: []string{"oracle"}}); err == nil || !strings.Contains(err.Error(), "oracle") {
		t.Errorf("unknown instance: %v", err)
	}
}
