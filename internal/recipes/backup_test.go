package recipes_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

func loadShipped(t *testing.T) map[string]*recipes.Recipe {
	t.Helper()
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestBackupRules(t *testing.T) {
	hook := "backup:\n  hook:\n    command: [sh, -c, 'dump']\n    restore: [sh, -c, 'load']\n    name: demo.dump\ntools: none"
	cases := []struct {
		name, new, contain string
	}{
		{"both", "backup:\n  hook: { command: [a], restore: [b], name: x.dump }\n  files: [/data]\ntools: none", "not both"},
		{"neither", "backup: {}\ntools: none", "needs a hook or files"},
		{"ref in command", strings.Replace(hook, "'dump'", "'dump ${config.greeting}'", 1), "no ${...}"},
		{"bad name", strings.Replace(hook, "demo.dump", "../x", 1), "file name"},
		{"file off volume", "backup:\n  files: [/srv]\ntools: none", "not on any"},
		{"file not clean", "backup:\n  files: [/data/../etc]\ntools: none", "clean"},
		{"duplicate file", "backup:\n  files: [/data/a, /data/a]\ntools: none", "more than once"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, vs := parse(t, strings.Replace(base, "tools: none", c.new, 1))
			for _, v := range vs {
				if (v.Rule == recipes.RuleBackup || v.Rule == recipes.RuleDuplicate) && strings.Contains(v.Msg, c.contain) {
					return
				}
			}
			t.Errorf("want a backup violation containing %q; got:\n%v", c.contain, vs)
		})
	}

	r, vs := parse(t, strings.Replace(base, "tools: none", hook, 1))
	if len(vs) != 0 {
		t.Fatalf("valid hook: %v", vs)
	}
	if r.Backup.Hook.Name != "demo.dump" || r.BackupFiles() != nil {
		t.Errorf("hook recipe: %+v files %v", r.Backup.Hook, r.BackupFiles())
	}

	r, vs = parse(t, strings.Replace(base, "tools: none", "backup:\n  files: [/data/db]\ntools: none", 1))
	if len(vs) != 0 {
		t.Fatalf("valid files: %v", vs)
	}
	if got := r.BackupFiles(); !slices.Equal(got, []string{"/data/db"}) {
		t.Errorf("files %v", got)
	}
	if v, rest, ok := r.VolumeFor("/data/db"); !ok || v.Name != "data" || rest != "db" {
		t.Errorf("VolumeFor: %v %q %v", v, rest, ok)
	}

	// No backup field: every volume.
	r, vs = parse(t, base)
	if len(vs) != 0 {
		t.Fatal(vs)
	}
	if got := r.BackupFiles(); !slices.Equal(got, []string{"/data"}) {
		t.Errorf("default files %v", got)
	}
}

func TestShippedPostgresHasBackupHook(t *testing.T) {
	all := loadShipped(t)
	pg := all["postgres"]
	if pg == nil || pg.Backup == nil || pg.Backup.Hook == nil {
		t.Fatal("the postgres recipe must declare a backup hook")
	}
	if !pg.Upgrade.Backup {
		t.Error("postgres upgrades must require a snapshot first")
	}
	if !strings.Contains(strings.Join(pg.Backup.Hook.Command, " "), "pg_dump") {
		t.Errorf("hook command %v", pg.Backup.Hook.Command)
	}
}
