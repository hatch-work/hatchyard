package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/catalog/bump"
)

func init() {
	Register(Command{Name: "catalog", Summary: "Look after the catalog: catalog bump moves recipes and building blocks to new upstream releases", Run: runCatalog})
}

// catalogBumpOptions lets tests point the bot at fake servers.
var catalogBumpOptions = func(o bump.Options) bump.Options { return o }

func runCatalog(args []string, io IO) int {
	if len(args) == 0 {
		return fail2(io, "catalog needs a verb: bump")
	}
	switch args[0] {
	case "bump":
		return catalogBump(args[1:], io)
	}
	return fail2(io, fmt.Sprintf("%q is not a catalog verb; use bump", args[0]))
}

func catalogBump(args []string, io IO) int {
	fs := newFlagSet("catalog bump", io)
	dir := fs.String("dir", ".", "the folder that holds recipes/, templates/ and bundles/")
	cooling := fs.Duration("cooling-off", bump.DefaultCoolingOff, "how long a release must have been out before it is proposed; 0 takes the newest")
	security := fs.Duration("security-cooling-off", bump.DefaultSecurityCoolingOff, "the shorter wait when the pinned image's last scan has critical or high findings; never 0")
	dry := fs.Bool("dry-run", false, "look everything up and print what would change, but write nothing")
	asJSON := fs.Bool("json", false, "print the results as JSON, for scripts such as the catalog-bump workflow")
	var only stringList
	fs.Var(&only, "only", "check only the entry with this name; repeat for more")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 0 {
		return fail2(io, "catalog bump takes no folder argument; use --dir: hatchyard catalog bump --dir . --dry-run")
	}
	if *cooling < 0 {
		return fail2(io, "--cooling-off cannot be negative")
	}
	if *security <= 0 {
		return fail2(io, "--security-cooling-off must be more than 0: a release that says it fixes a hole still waits, since a hijacked release can say that too. To bump by hand at once, use --cooling-off 0")
	}
	opts := catalogBumpOptions(bump.Options{
		Dir:                *dir,
		CoolingOff:         *cooling,
		SecurityCoolingOff: *security,
		Only:               only,
		DryRun:             *dry,
		// GITHUB_TOKEN only raises GitHub's rate limit; the lookups need
		// no rights. It is sent to api.github.com and nowhere else.
		GitHub: bump.GitHub{Token: os.Getenv("GITHUB_TOKEN")},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	results, err := bump.Run(ctx, opts)
	if err != nil {
		return fail(io, err)
	}
	if *asJSON {
		if results == nil {
			results = []bump.Result{}
		}
		enc := json.NewEncoder(io.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(results); err != nil {
			return fail(io, err)
		}
	} else {
		printBump(io, results, *dry, *cooling, *security)
	}
	for _, r := range results {
		if r.Status == bump.StatusFailed || r.Status == bump.StatusSwap {
			return 1
		}
	}
	return 0
}

// printBump writes the plain summary: one paragraph per entry, then the
// counts.
func printBump(io IO, results []bump.Result, dry bool, cooling, security time.Duration) {
	w := io.Stdout
	if len(results) == 0 {
		fmt.Fprintln(w, "No recipe, template or building block here has an update: block, so there is nothing to check.")
		return
	}
	counts := map[string]int{}
	for _, r := range results {
		counts[r.Status]++
		label := r.Name
		if r.Kind != "" {
			label = fmt.Sprintf("%s (%s)", r.Name, r.Kind)
		}
		switch r.Status {
		case bump.StatusUpdated:
			verb := "updated"
			if dry {
				verb = "would update"
			}
			if r.Kind == "template" {
				fmt.Fprintf(w, "%s: %s its base image from %s to %s, revision %d.\n", label, verb, r.FromVersion, r.ToVersion, r.ToRevision)
			} else {
				fmt.Fprintf(w, "%s: %s from %s to %s, revision %d.\n", label, verb, r.FromVersion, r.ToVersion, r.ToRevision)
			}
			if r.Released != nil {
				// registry-tags has no release page; its date is the
				// image's build date.
				line := "  Image built " + r.Released.Format("2006-01-02") + age(r.AgeDays)
				if r.ReleaseURL != "" {
					line = "  Released " + r.Released.Format("2006-01-02") + age(r.AgeDays) + ": " + r.ReleaseURL
				}
				fmt.Fprintln(w, line+".")
			}
			if r.CoolingOff != "" {
				why := ""
				if r.SecurityFix {
					why = ", the shorter wait for a security fix"
				}
				fmt.Fprintf(w, "  Cooling-off for this entry: %s%s.\n", r.CoolingOff, why)
			}
			for _, im := range r.Images {
				fmt.Fprintf(w, "  %s: %s %s@%s -> %s@%s\n", im.File, im.Image, im.FromTag, short(im.FromDigest), im.ToTag, short(im.ToDigest))
			}
			if r.ToChart != "" {
				fmt.Fprintf(w, "  Chart %s -> %s.\n", r.FromChart, r.ToChart)
			}
			if len(r.Files) > 0 {
				fmt.Fprintf(w, "  Files: %s.\n", strings.Join(r.Files, ", "))
			}
		case bump.StatusCurrent:
			fmt.Fprintf(w, "%s: up to date at %s.\n", label, r.FromVersion)
		case bump.StatusWaiting:
			fmt.Fprintf(w, "%s: stays at %s for now.\n", label, r.FromVersion)
		case bump.StatusSwap:
			fmt.Fprintf(w, "%s: POSSIBLE IMAGE SWAP at %s. Nothing was changed.\n", label, r.FromVersion)
		case bump.StatusFailed:
			fmt.Fprintf(w, "%s: could not be checked: %s\n", label, r.Error)
		}
		for _, n := range r.Notes {
			fmt.Fprintf(w, "  %s\n", n)
		}
	}
	var parts []string
	for _, s := range []struct{ status, words string }{
		{bump.StatusUpdated, "updated"},
		{bump.StatusCurrent, "up to date"},
		{bump.StatusWaiting, "waiting for the cooling-off"},
		{bump.StatusSwap, "possible image swap"},
		{bump.StatusFailed, "could not be checked"},
	} {
		if n := counts[s.status]; n > 0 {
			words := s.words
			if s.status == bump.StatusUpdated && dry {
				words = "would be updated"
			}
			parts = append(parts, fmt.Sprintf("%d %s", n, words))
		}
	}
	words := coolingWords(cooling)
	if cooling > security {
		words += fmt.Sprintf(" (%s for a security fix)", coolingWords(security))
	}
	fmt.Fprintf(w, "\n%s. Cooling-off: %s.\n", strings.Join(parts, ", "), words)
	if dry && counts[bump.StatusUpdated] > 0 {
		fmt.Fprintln(w, "Nothing was written (--dry-run).")
	}
	if counts[bump.StatusSwap] > 0 {
		fmt.Fprintln(w, "A possible image swap needs a person: check where the new image came from before pinning it (docs/catalog-updates.md).")
	}
}

func coolingWords(d time.Duration) string {
	if d == 0 {
		return "none"
	}
	if d%(24*time.Hour) == 0 {
		n := int(d / (24 * time.Hour))
		if n == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", n)
	}
	return d.String()
}

// age is " (N days old)" for a release, or "" when its date is not known.
func age(days *int) string {
	switch {
	case days == nil:
		return ""
	case *days == 0:
		return " (less than a day old)"
	case *days == 1:
		return " (1 day old)"
	}
	return fmt.Sprintf(" (%d days old)", *days)
}

// short is a digest cut to sha256: and 12 hex characters, for the summary.
func short(d string) string {
	if len(d) > len("sha256:")+12 {
		return d[:len("sha256:")+12]
	}
	return d
}
