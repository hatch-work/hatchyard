package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/deploy/docker"
)

const (
	testImage = "registry.example.com/hatchyard-docker@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testCaddy = "docker.io/library/caddy@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func TestPinCompose(t *testing.T) {
	out, err := pinCompose(docker.Compose, testImage, testCaddy)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Contains(s, unpinned) || !strings.Contains(s, "&hatchyard-image "+testImage) || !strings.Contains(s, "image: "+testCaddy) {
		t.Errorf("not pinned:\n%s", s)
	}
	// A development build's zeros are refused rather than pulled.
	if _, err := pinCompose(docker.Compose, "", ""); err == nil || !strings.Contains(err.Error(), "development build") {
		t.Errorf("zeros: %v", err)
	}
	for _, bad := range []string{"hatchyard:latest", testImage + " ; rm", "ghcr.io/x@sha256:abc"} {
		if _, err := pinCompose(docker.Compose, bad, testCaddy); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

func TestUpDocker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hy")
	var ran []string
	old := upDockerRun
	upDockerRun = func(d string, args ...string) ([]byte, error) {
		ran = append(ran, d+": docker "+strings.Join(args, " "))
		return nil, nil
	}
	t.Cleanup(func() { upDockerRun = old })
	var out, errb bytes.Buffer
	io := IO{Stdout: &out, Stderr: &errb}
	if code := runUp([]string{"--docker", "--dir", dir, "--domain", "example.com", "--image", testImage, "--caddy-image", testCaddy}, io); code != 0 {
		t.Fatalf("%d %s", code, errb.String())
	}
	env, _ := os.ReadFile(filepath.Join(dir, ".env"))
	for _, want := range []string{"HATCHYARD_DOMAIN=example.com", "HATCHYARD_YARD_ADDRESS=yard.example.com", "HATCHYARD_HTTP_PORT=80", "HATCHYARD_PUBLISH_HTTPS=443:443"} {
		if !strings.Contains(string(env), want) {
			t.Errorf(".env lacks %s", want)
		}
	}
	if len(ran) != 1 || ran[0] != dir+": docker compose -p hatchyard up -d --wait" {
		t.Errorf("ran %v", ran)
	}
	// Local mode: no .env, so compose's defaults (127.0.0.1:8080) hold.
	if code := runUp([]string{"--docker", "--dir", dir, "--image", testImage, "--caddy-image", testCaddy}, io); code != 0 {
		t.Fatalf("%d %s", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, ".env")); !os.IsNotExist(err) {
		t.Error("local mode kept the domain's .env")
	}
	if !strings.Contains(out.String(), "yard.localhost:8080") {
		t.Errorf("output %s", out.String())
	}
	for _, bad := range [][]string{{"--domain", "localhost"}, {"--dir", "relative"}, {"--domain", "Example.com"}} {
		args := append([]string{"--docker", "--image", testImage, "--caddy-image", testCaddy, "--dir", dir}, bad...)
		if code := runUp(args, io); code == 0 {
			t.Errorf("%v was taken", bad)
		}
	}
}
