package cli

import (
	"reflect"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

func TestUpGivesTraefikTheCookieGuard(t *testing.T) {
	f := installFakeUp(t)
	code, _, errOut := run(t, "up", "--domain", "acme.example.com", "--email", "me@example.com",
		"--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", t.TempDir())
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	want := &cluster.CookieGuard{Zone: "example.com", Domains: []string{"acme.example.com"}}
	if !reflect.DeepEqual(f.guard, want) {
		t.Fatalf("guard = %+v, want %+v", f.guard, want)
	}
}

func TestUpWithoutAZoneHasNoCookieGuard(t *testing.T) {
	f := installFakeUp(t)
	code, _, errOut := run(t, upArgs(t.TempDir())...)
	if code != 0 || !f.called("applyTraefikACME") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if f.guard != nil {
		t.Fatalf("guard = %+v for example.com, whose parent is a top-level domain", f.guard)
	}
}

func TestUpgradeAddsTheCookieGuard(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	in.Domain, in.MovingFrom = "new.example.com", "old.example.com"
	if err := config.SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	want := &cluster.CookieGuard{Zone: "example.com", Domains: []string{"new.example.com", "old.example.com"}}
	if len(f.traefikGuard) != 1 || !reflect.DeepEqual(f.traefikGuard[0], want) {
		t.Fatalf("guards = %+v, want one %+v", f.traefikGuard, want)
	}
}
