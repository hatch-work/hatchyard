package doorstrip

// This file is for Hatchyard, not for Traefik: it is not among the files
// Traefik gets (Files), so Yaegi never reads the embed below.

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"sort"
)

// ModuleName is the plugin's module name in Traefik's static settings. The
// files go to /plugins-local/src/<ModuleName>/ in the Traefik pod.
const ModuleName = "github.com/hatch-work/doorstrip"

// OnLine is the part after the middleware's name of the line the plugin
// writes to Traefik's log once Traefik has built it.
const OnLine = ": on, headers "

//go:embed doorstrip.go .traefik.yml
var source embed.FS

// sourceFiles are the files Traefik needs: the code and its manifest.
var sourceFiles = []string{"doorstrip.go", ".traefik.yml"}

// Files returns the plugin's files by name, as Traefik reads them.
func Files() map[string]string {
	out := make(map[string]string, len(sourceFiles))
	for _, name := range sourceFiles {
		b, err := source.ReadFile(name)
		if err != nil {
			panic("doorstrip: embedded file missing: " + name)
		}
		out[name] = string(b)
	}
	return out
}

// Hash is a short SHA-256 of Files, which changes whenever the plugin does,
// so Traefik restarts to load the new code.
func Hash() string {
	files := Files()
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		h.Write([]byte(n))
		h.Write([]byte{0})
		h.Write([]byte(files[n]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}
