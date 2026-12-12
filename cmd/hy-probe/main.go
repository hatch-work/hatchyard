// Command hy-probe is the health check and bootstrap request program of
// the Docker edition's app containers (internal/hyprobe). Build it static:
//
//	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o hy-probe ./cmd/hy-probe
package main

import (
	"os"

	"github.com/hatch-work/hatchyard/internal/hyprobe"
)

func main() {
	env := hyprobe.DefaultEnv()
	env.Stdin = os.Stdin
	os.Exit(hyprobe.Main(os.Args[1:], env, os.Stdout, os.Stderr))
}
