package cli

// hatchyard up --docker: the Docker edition on this machine. It writes
// compose.yaml (the one built into this hatchyard) and, for a domain, a
// .env into one folder, then runs docker compose up there. The Docker
// edition needs nothing else: no k3s, no service of its own on the host.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/hatch-work/hatchyard/deploy/docker"
	"github.com/hatch-work/hatchyard/internal/config"
)

var (
	// pinnedRe is an image pinned by digest.
	pinnedRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,200}@sha256:[0-9a-f]{64}$`)
	// The two images compose.yaml names, as the release pins them.
	hatchyardImageRe = regexp.MustCompile(`(?m)^(x-hatchyard-image: &hatchyard-image )(\S+)$`)
	caddyImageRe     = regexp.MustCompile(`(?m)^(    image: )(docker\.io/library/caddy:\S+)$`)
	unpinned         = "@sha256:" + strings.Repeat("0", 64)
)

// upDockerRun runs docker; tests replace it.
var upDockerRun = func(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("docker", args...)
	cmd.Dir = dir
	return cmd.CombinedOutput()
}

func runUpDocker(args []string, io IO) int {
	fs := newFlagSet("up --docker", io)
	domain := fs.String("domain", "", "your domain: the console at console.<domain>, apps at <name>.<domain>, with certificates; none runs local mode (127.0.0.1:8080, apps at <name>.localhost)")
	dir := fs.String("dir", "/opt/hatchyard", "the folder compose.yaml and .env are written to")
	image := fs.String("image", "", "Hatchyard's Docker edition image, pinned by digest (default: the one this release pins)")
	caddyImage := fs.String("caddy-image", "", "Caddy's image, pinned by digest (default: the one this release pins)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *domain != "" {
		if err := config.ValidateDomain(*domain); err != nil {
			return fail(io, fmt.Errorf("--domain: %v", err))
		}
	}
	if !filepath.IsAbs(*dir) || filepath.Clean(*dir) != *dir {
		return fail(io, errors.New("--dir must be an absolute path, such as /opt/hatchyard"))
	}
	compose, err := pinCompose(docker.Compose, *image, *caddyImage)
	if err != nil {
		return fail(io, err)
	}
	if err := os.MkdirAll(*dir, 0o750); err != nil {
		return fail(io, err)
	}
	if err := os.WriteFile(filepath.Join(*dir, "compose.yaml"), compose, 0o640); err != nil {
		return fail(io, err)
	}
	env := filepath.Join(*dir, ".env")
	if *domain != "" {
		if err := os.WriteFile(env, []byte(dockerEnv(*domain)), 0o640); err != nil {
			return fail(io, err)
		}
	} else if err := os.Remove(env); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stdout, "Wrote %s. Starting Hatchyard with docker compose…\n", filepath.Join(*dir, "compose.yaml"))
	if out, err := upDockerRun(*dir, "compose", "-p", "hatchyard", "up", "-d", "--wait"); err != nil {
		return fail(io, fmt.Errorf("docker compose up failed: %v\n%s", err, bytes.TrimSpace(out)))
	}
	where := "http://yard.localhost:8080 (on this computer only)"
	if *domain != "" {
		where = "https://yard." + *domain
	}
	fmt.Fprintf(io.Stdout, "Hatchyard runs. The gateway answers at %s.\nYour operator key: docker compose -p hatchyard exec -u 10001 hatchyard cat /data/operator.key (run it in %s)\n", where, *dir)
	return 0
}

// pinCompose is compose with its two images replaced by image and
// caddyImage when given. Every image must end up pinned by a real digest.
func pinCompose(compose []byte, image, caddyImage string) ([]byte, error) {
	out := compose
	for _, x := range []struct {
		re   *regexp.Regexp
		ref  string
		what string
	}{{hatchyardImageRe, image, "--image"}, {caddyImageRe, caddyImage, "--caddy-image"}} {
		m := x.re.FindSubmatch(out)
		if m == nil {
			return nil, fmt.Errorf("compose.yaml in this hatchyard has no %s line; this is a bug", x.what)
		}
		ref := string(m[2])
		if x.ref != "" {
			if !pinnedRe.MatchString(x.ref) {
				return nil, fmt.Errorf("%s must be an image pinned by digest, such as registry.example.com/name@sha256:<64 hex digits>", x.what)
			}
			ref = x.ref
		}
		if strings.HasSuffix(ref, unpinned) {
			return nil, fmt.Errorf("this hatchyard build has no pinned image for %s (a development build); use a release, or pass %s", x.what, x.what)
		}
		out = x.re.ReplaceAll(out, []byte("${1}"+ref))
	}
	return out, nil
}

// dockerEnv is the .env of domain mode.
func dockerEnv(domain string) string {
	return "HATCHYARD_DOMAIN=" + domain + "\n" +
		"HATCHYARD_CONSOLE_ADDRESS=console." + domain + "\n" +
		"HATCHYARD_YARD_ADDRESS=yard." + domain + "\n" +
		"HATCHYARD_PUBLISH_HTTP=80:80\n" +
		"HATCHYARD_PUBLISH_HTTPS=443:443\n" +
		"HATCHYARD_HTTP_PORT=80\n"
}
