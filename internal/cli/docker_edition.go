package cli

// Commands of the Docker edition's own one-shot containers
// (docs/specs/2026-12-12-docker-edition.md): volume-prepare (section 3.7)
// and netguard (section 4.5). Neither is run by hand on a normal box; the
// runner starts each in a container of Hatchyard's own image.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/dockerrender"
	"github.com/hatch-work/hatchyard/internal/netguard"
	"github.com/hatch-work/hatchyard/internal/subnets"
)

func init() {
	Register(Command{Name: "volume-prepare", Summary: "Docker edition: give app volumes to the app's user (run by the runner in a one-shot container)", Run: runVolumePrepare})
	Register(Command{Name: "netguard", Summary: "Docker edition: keep the egress rules of app networks (netguard apply|check|remove|routes)", Run: runNetguard})
}

// runVolumePrepare gives each volume folder to uid:gid when the folder's
// own owner differs, everything in it too, as Kubernetes' fsGroup does
// with FSGroupChangeOnRootMismatch. A folder that is right already is not
// walked. Symbolic links are changed, never followed.
func runVolumePrepare(args []string, io IO) int {
	fs := newFlagSet("volume-prepare", io)
	uid := fs.Int("uid", -1, "the app's user id")
	gid := fs.Int("gid", -1, "the app's group id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *uid <= 0 || *gid <= 0 || fs.NArg() == 0 {
		return fail(io, errors.New("volume-prepare needs --uid and --gid above 0 and at least one volume folder"))
	}
	for _, dir := range fs.Args() {
		if err := prepareVolume(dir, *uid, *gid); err != nil {
			return fail(io, err)
		}
		fmt.Fprintf(io.Stdout, "%s: ready for %d:%d\n", dir, *uid, *gid)
	}
	return 0
}

func prepareVolume(dir string, uid, gid int) error {
	clean := filepath.Clean(dir)
	if clean != dir || !strings.HasPrefix(filepath.ToSlash(clean), dockerrender.PrepareMount+"/") || strings.Count(filepath.ToSlash(clean), "/") != 2 {
		return fmt.Errorf("%q is not a volume folder under %s", dir, dockerrender.PrepareMount)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	if u, g, ok := ownerOf(fi); ok && u == uid && g == gid {
		return nil
	}
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := os.Lchown(p, uid, gid); err != nil {
			return fmt.Errorf("could not give %s to %d:%d: %w", p, uid, gid, err)
		}
		return nil
	})
}

func runNetguard(args []string, io IO) int {
	if len(args) == 0 {
		fmt.Fprintln(io.Stderr, "usage: hatchyard netguard apply|check|remove --range <app range> [--subnet <app network>]... | netguard routes")
		return 2
	}
	sub, rest := args[0], args[1:]
	if sub == "routes" {
		// The host's routes, one per line, for the runner's choice of the
		// app range: it has no network of its own to read them from.
		b, err := os.ReadFile("/proc/net/route")
		if err != nil {
			return fail(io, fmt.Errorf("could not read the host's routes: %w", err))
		}
		ps, err := subnets.ParseProcRoute(bytes.NewReader(b))
		if err != nil {
			return fail(io, err)
		}
		for _, p := range ps {
			fmt.Fprintln(io.Stdout, p)
		}
		return 0
	}
	fs := newFlagSet("netguard "+sub, io)
	rng := fs.String("range", "", "Hatchyard's app range, such as 10.200.0.0/16")
	var subs stringList
	fs.Var(&subs, "subnet", "an app network inside the range (repeat)")
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	r, err := netip.ParsePrefix(*rng)
	if err != nil {
		return fail(io, fmt.Errorf("--range %q is not a range such as 10.200.0.0/16", *rng))
	}
	cfg := netguard.Config{Range: r}
	for _, s := range subs {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return fail(io, fmt.Errorf("--subnet %q is not a range", s))
		}
		cfg.Subnets = append(cfg.Subnets, p)
	}
	g := netguard.Guard{Run: runProgram}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	switch sub {
	case "apply":
		if err := g.Apply(ctx, cfg); err != nil {
			return fail(io, err)
		}
		fmt.Fprintf(io.Stdout, "Egress rules for %s are in place (%d app networks).\n", r, len(cfg.Subnets))
	case "check":
		problems, err := g.Check(ctx, cfg)
		if err != nil {
			return fail(io, err)
		}
		if len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintln(io.Stdout, p)
			}
			return 1
		}
		fmt.Fprintln(io.Stdout, "The egress rules are in place.")
	case "remove":
		if err := g.Remove(ctx, r); err != nil {
			return fail(io, err)
		}
		fmt.Fprintf(io.Stdout, "Egress rules for %s are removed.\n", r)
	default:
		fmt.Fprintf(io.Stderr, "hatchyard: %q is not apply, check, remove or routes\n", sub)
		return 2
	}
	return 0
}

// runProgram runs name (iptables or iptables-restore, never a shell) with
// args and stdin.
func runProgram(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if name != "iptables" && name != "iptables-restore" {
		return nil, fmt.Errorf("netguard runs only iptables, not %s", name)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out, fmt.Errorf("%s exited with %s", name, strconv.Itoa(ee.ExitCode()))
		}
	}
	return out, err
}
