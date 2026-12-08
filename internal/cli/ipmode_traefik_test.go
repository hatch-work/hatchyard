package cli

import (
	"errors"
	"strings"
	"testing"
)

// In IP mode on k3s, Traefik is moved off 80 and 443 before the gateway
// goes on; when that fails, nothing more is installed.
func TestUpIPModeKeepsTraefikOffTheWebPorts(t *testing.T) {
	f := installFakeUp(t)
	code, _, errOut := run(t, ipUpArgs(t.TempDir(), "--ip", "203.0.113.10")...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	order := strings.Join(f.calls, ",")
	if !strings.Contains(order, "checkLoopback,applyTraefikIPMode") || strings.Index(order, "applyTraefikIPMode") > strings.Index(order, "ensureGateway") {
		t.Fatalf("calls %s", order)
	}
	if !strings.Contains(errOut, "Keeping k3s's Traefik off ports 80 and 443") {
		t.Fatalf("stderr %q", errOut)
	}

	f = installFakeUp(t)
	f.traefikErr = errors.New("Traefik still holds ports 80 and 443 after 5m0s")
	code, _, errOut = run(t, ipUpArgs(t.TempDir(), "--ip", "203.0.113.10")...)
	if code == 0 || f.called("ensureGateway") || !strings.Contains(errOut, "still holds ports 80 and 443") || !strings.Contains(errOut, "not installed yet") {
		t.Fatalf("exit %d, calls %v, stderr %q", code, f.calls, errOut)
	}
}

// up in IP mode goes on with a web server already on 80 and 443.
func TestUpIPModeWithAWebServerOnTheWebPorts(t *testing.T) {
	f := installFakeUp(t)
	h := goodHost()
	h.files["/proc/net/tcp"] += tcpListen("0050") + tcpListen("01BB")
	upDeps.host = h.info()
	code, _, errOut := run(t, ipUpArgs(t.TempDir(), "--ip", "203.0.113.10")...)
	if code != 0 || !f.called("ensureGateway") {
		t.Fatalf("exit %d, calls %v, stderr %q", code, f.calls, errOut)
	}
	// Domain mode still needs them.
	f = installFakeUp(t)
	upDeps.host = h.info()
	code, _, errOut = run(t, upArgs(t.TempDir())...)
	if code == 0 || f.called("ensureK3s") || !strings.Contains(errOut, "Port 80 is already in use") {
		t.Fatalf("exit %d, calls %v, stderr %q", code, f.calls, errOut)
	}
}

func TestUpgradeIPModeKeepsTraefikOffTheWebPorts(t *testing.T) {
	f := installFakes(t)
	dir := t.TempDir()
	writeIPInstall(t, dir, "public")
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if strings.Join(f.order, ",") != "traefikIP,ensureGateway" || len(f.traefikMail) != 0 {
		t.Fatalf("order %v", f.order)
	}
	f.traefikErr = errors.New("Traefik still holds ports 80 and 443")
	f.order = nil
	code, _, errOut = run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code == 0 || strings.Contains(strings.Join(f.order, ","), "ensureGateway") || !strings.Contains(errOut, "The gateway was not changed") {
		t.Fatalf("exit %d order %v stderr %q", code, f.order, errOut)
	}
}
