package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/config"
)

func TestAddRecordsRevision(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 1}})
	code, out, errOut := run(t, "add", "argocd", "--config-dir", dir, "--set", "admin.name=ops", "--set", "x=a=b")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if strings.Join(f.ops.calls, ",") != "add argocd" {
		t.Fatalf("installer calls %v", f.ops.calls)
	}
	if strings.Join(f.ops.installed, ",") != "gitea" {
		t.Fatalf("installed passed %v", f.ops.installed)
	}
	tg := f.ops.target
	if tg.Domain != "example.com" || tg.Email != "me@example.com" || tg.IngressClass != "traefik" ||
		tg.Set["admin.name"] != "ops" || tg.Set["x"] != "a=b" {
		t.Fatalf("target %+v", tg)
	}
	in := f.ops.in
	if in.Lock == nil || in.Log == nil || in.HTTP == nil || in.HTTP.Timeout == 0 || in.Catalog == nil || in.Policy == nil || in.GW == nil {
		t.Fatalf("installer not fully wired: %+v", in)
	}
	got := loadBundles(t, dir)["argocd"]
	if got.Version != "3.1.0" || got.Revision != 4 {
		t.Fatalf("recorded %+v", got)
	}
	for _, want := range []string{
		"[1/7] create the namespace argocd",
		"argocd is ready at https://argocd.example.com",
		"Give an AI access with: hatchyard keys create --name claude --grant argocd:deploy,read",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout %q lacks %q", out, want)
		}
	}
	if !f.connected {
		t.Fatal("add did not connect to the cluster")
	}
	assertNoKey(t, out, errOut)
}

func TestAddFailureRecordsNothing(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f.ops.addErr = errors.New("step 3 (install gitea with Helm) failed: boom. It is safe to run hatchyard add gitea again.")
	code, _, errOut := run(t, "add", "gitea", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "It is safe to run hatchyard add gitea again.") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if _, ok := loadBundles(t, dir)["gitea"]; ok {
		t.Fatal("a failed add was recorded")
	}
}

func TestAddNotAnsweringIsRecorded(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f.ops.addErr = &bundles.NotAnsweringError{Bundle: "gitea", Host: "gitea.example.com"}
	code, _, errOut := run(t, "add", "gitea", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "Point gitea.example.com at this machine") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if got := loadBundles(t, dir)["gitea"]; got.Revision != 3 {
		t.Fatalf("an installed but not yet answering bundle was not recorded: %+v", got)
	}
}

func TestAddBadSet(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "add", "gitea", "--set", "novalue", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "--set needs key=value") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if len(f.ops.calls) != 0 {
		t.Fatalf("installer ran: %v", f.ops.calls)
	}
}

func TestAddNeedsName(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "add", "--config-dir", dir)
	if code != 2 || !strings.Contains(errOut, "hatchyard add gitea") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestAddUnknownBundle(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	code, _, errOut := run(t, "add", "nope", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, `There is no bundle called "nope"`) {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if len(f.ops.calls) != 0 {
		t.Fatalf("installer ran: %v", f.ops.calls)
	}
}

func TestAddUsesSavedIngressClass(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeInstallClass(t, dir, "nginx", nil)
	code, _, errOut := run(t, "add", "gitea", "--config-dir", dir)
	if code != 0 || f.ops.target.IngressClass != "nginx" {
		t.Fatalf("exit %d class %q stderr %q", code, f.ops.target.IngressClass, errOut)
	}
}
