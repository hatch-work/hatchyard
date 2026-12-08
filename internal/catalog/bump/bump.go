// Package bump is the update bot behind hatchyard catalog bump (catalog
// spec section 6.1, docs/catalog-updates.md). For every recipe, template
// and bundle with an update: block it finds the newest upstream release
// that has been out for the cooling-off period (shorter, never zero, when
// the entry's pinned image has known CRITICAL or HIGH findings: the update
// is then a security fix), resolves the new image
// digests from the registry, and writes the new version and digests with
// revision 1. An image whose tag now points at another digest, with no new
// release, is reported as a possible image swap and left alone for a
// person to check.
//
// Every lookup goes through the guarded clients in internal/templates:
// https only, public addresses only, capped sizes and times.
package bump

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upstream"
)

// DefaultCoolingOff is how long a release must have been out before the
// bot proposes it: time for a release whose publishing was hijacked, or
// that is broken, to be noticed and pulled upstream. That usually takes
// hours to days.
const DefaultCoolingOff = 7 * 24 * time.Hour

// DefaultSecurityCoolingOff is the shorter wait for a security fix: the
// entry's pinned image has CRITICAL or HIGH findings in its last scan, the
// test the catalog's security_fix uses (catalog spec 2.4). Staying on a
// known hole has a cost too, but a fix still waits: a hijacked release can
// call itself a security fix.
const DefaultSecurityCoolingOff = 2 * 24 * time.Hour

// maxDateLookups caps how many tags the bot asks a registry the build date
// of, newest first, for one entry.
const maxDateLookups = 10

// Status of one entry after a run.
const (
	StatusUpdated = "updated"  // a newer version was written (or would be, in a dry run)
	StatusCurrent = "current"  // nothing newer that has cooled off
	StatusWaiting = "waiting"  // a newer version exists but is still cooling off
	StatusSwap    = "swap"     // same tag, new digest: a possible image swap
	StatusFailed  = "failed"   // the entry could not be checked
	kindApp       = "app"      // recipe.yaml
	kindTemplate  = "template" // template.yaml
	kindTool      = "tool"     // bundles/<name>/hatchyard.yaml
)

// Options is one run.
type Options struct {
	// Dir holds recipes/, templates/ and bundles/; a missing one is skipped.
	Dir string
	// CoolingOff is how old a release must be; 0 takes the newest.
	CoolingOff time.Duration
	// SecurityCoolingOff is how old a release must be when the update is
	// a security fix (see DefaultSecurityCoolingOff). It is never more than
	// CoolingOff; 0 or less means DefaultSecurityCoolingOff.
	SecurityCoolingOff time.Duration
	// Only, when set, limits the run to entries with these names.
	Only []string
	// DryRun looks everything up but writes nothing.
	DryRun bool
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	Registry templates.Registry
	GitHub   GitHub
	Charts   Charts
}

// ImageChange is one pinned image moved, or checked.
type ImageChange struct {
	File       string `json:"file"`
	Image      string `json:"image"`
	FromTag    string `json:"from_tag"`
	ToTag      string `json:"to_tag"`
	FromDigest string `json:"from_digest"`
	ToDigest   string `json:"to_digest"`
}

// Result is what happened to one entry.
type Result struct {
	Kind         string     `json:"kind"`
	Name         string     `json:"name"`
	Status       string     `json:"status"`
	FromVersion  string     `json:"from_version"`
	ToVersion    string     `json:"to_version,omitempty"`
	FromRevision int        `json:"from_revision"`
	ToRevision   int        `json:"to_revision,omitempty"`
	Released     *time.Time `json:"released,omitempty"`
	// AgeDays is how many whole days the chosen release had been out when
	// the bot looked, from Released.
	AgeDays *int `json:"age_days,omitempty"`
	// SecurityFix says the entry's pinned image has CRITICAL or HIGH
	// findings in its last scan, so the shorter security cooling-off
	// applied.
	SecurityFix bool `json:"security_fix,omitempty"`
	// CoolingOff is the wait that applied to this entry, such as "7 days".
	CoolingOff string        `json:"cooling_off,omitempty"`
	ReleaseURL string        `json:"release_url,omitempty"`
	Images     []ImageChange `json:"images,omitempty"`
	FromChart  string        `json:"from_chart,omitempty"`
	ToChart    string        `json:"to_chart,omitempty"`
	// Files are the changed files, relative to Dir, with / separators.
	Files []string `json:"files,omitempty"`
	// Notes are plain sentences for the person reading the summary.
	Notes []string `json:"notes,omitempty"`
	Error string   `json:"error,omitempty"`
}

// target is one image the entry moves, with its file read.
type target struct {
	upstream.Image
	tag       string // the tag template as written
	digestTag string // the tag template whose digest is pinned
}

// entry is one manifest with an update: block.
type entry struct {
	kind, name string
	dir        string // relative to Dir, with / separators
	manifest   string // file name in dir
	version    string // the upstream version it runs now
	revision   int
	update     *upstream.Update
	targets    []target
	helm       *bundles.HelmSpec
	// scan is the last scan of the pinned image, from the manifest's
	// listing.scan; nil when it has none.
	scan *listing.Scan
}

// candidate is one upstream version.
type candidate struct {
	version string
	parsed  [3]int
	tag     string
	date    time.Time // zero when not known yet
	url     string
}

// Run checks every entry under opts.Dir and returns one result per entry
// with an update: block, sorted by kind and name. The error is for a run
// that could not start at all (an unreadable Dir); a problem with one
// entry is in its Result.
func Run(ctx context.Context, opts Options) ([]Result, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if _, err := os.Stat(opts.Dir); err != nil {
		return nil, fmt.Errorf("cannot read the catalog folder: %w", err)
	}
	entries, results := load(opts)
	if len(opts.Only) > 0 {
		for _, n := range opts.Only {
			found := slices.ContainsFunc(entries, func(e *entry) bool { return e.name == n }) ||
				slices.ContainsFunc(results, func(r Result) bool { return r.Name == n })
			if !found {
				results = append(results, Result{Name: n, Status: StatusFailed, Error: "no recipe, template or building block by this name has an update: block"})
			}
		}
	}
	bundlesChanged := false
	for _, e := range entries {
		r := check(ctx, opts, e)
		if r.Status == StatusUpdated && e.kind == kindTool {
			bundlesChanged = true
		}
		results = append(results, r)
	}
	if bundlesChanged {
		if err := writeBundleIndex(opts, results); err != nil {
			results = append(results, Result{Kind: kindTool, Name: "index", Status: StatusFailed, Error: err.Error()})
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Kind != results[j].Kind {
			return results[i].Kind < results[j].Kind
		}
		return results[i].Name < results[j].Name
	})
	return results, nil
}

// load reads every manifest with an update: block. A manifest that does
// not parse becomes a failed result.
func load(opts Options) ([]*entry, []Result) {
	var entries []*entry
	var failed []Result
	only := func(name string) bool { return len(opts.Only) == 0 || slices.Contains(opts.Only, name) }
	kinds := []struct{ kind, folder, file string }{
		{kindApp, "recipes", recipes.FileName},
		{kindTemplate, "templates", "template.yaml"},
		{kindTool, "bundles", "hatchyard.yaml"},
	}
	for _, k := range kinds {
		dirs, err := os.ReadDir(filepath.Join(opts.Dir, k.folder))
		if err != nil {
			continue
		}
		for _, d := range dirs {
			if !d.IsDir() || !only(d.Name()) {
				continue
			}
			file := path.Join(k.folder, d.Name(), k.file)
			data, err := os.ReadFile(filepath.Join(opts.Dir, filepath.FromSlash(file)))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			e, err := parseEntry(k.kind, file, data)
			if err != nil {
				failed = append(failed, Result{Kind: k.kind, Name: d.Name(), Status: StatusFailed, Error: err.Error()})
				continue
			}
			if e != nil {
				entries = append(entries, e)
			}
		}
	}
	return entries, failed
}

// parseEntry parses one manifest with its own validator. It returns nil
// for a manifest without an update: block.
func parseEntry(kind, file string, data []byte) (*entry, error) {
	rel := strings.SplitN(file, "/", 2)[1] // <name>/<file>, for the name-matches-folder rule
	e := &entry{kind: kind, dir: path.Dir(file), manifest: path.Base(file)}
	switch kind {
	case kindApp:
		r, err := recipes.Parse(rel, data, recipes.BuiltinTypes)
		if err != nil {
			return nil, problems(file, err)
		}
		if r.Update == nil {
			return nil, nil
		}
		e.name, e.version, e.revision, e.update = r.Name, r.Version, r.Revision, r.Update
		if r.Listing != nil {
			e.scan = r.Listing.Scan
		}
		if len(r.Update.Images) == 0 {
			host, repo, _ := templates.SplitImage(r.Source.Image)
			e.update = cloneUpdate(r.Update)
			e.update.Images = []upstream.Image{{File: e.manifest, Image: host + "/" + repo}}
		}
	case kindTemplate:
		t, err := templates.Parse(rel, data, recipes.BuiltinTypes)
		if err != nil {
			return nil, problems(file, err)
		}
		if t.Update == nil {
			return nil, nil
		}
		// The template's own version is not upstream's: the version it
		// runs is read from its first pinned image (see templateVersion).
		e.name, e.revision, e.update = t.Name, t.Revision, t.Update
		if t.Listing != nil {
			e.scan = t.Listing.Scan
		}
	case kindTool:
		m, err := bundles.Parse(rel, data)
		if err != nil {
			return nil, problems(file, err)
		}
		if m.Update == nil {
			return nil, nil
		}
		e.name, e.version, e.revision, e.update, e.helm = m.Name, m.Version, m.Revision, m.Update, m.Install.Helm
	}
	for _, im := range e.update.Images {
		t := target{Image: im, tag: im.Tag}
		if t.tag == "" {
			t.tag = e.update.ImageTag
		}
		if t.tag == "" {
			t.tag = upstream.Placeholder
		}
		t.digestTag = im.DigestTag
		if t.digestTag == "" {
			t.digestTag = t.tag
		}
		e.targets = append(e.targets, t)
	}
	return e, nil
}

func cloneUpdate(u *upstream.Update) *upstream.Update {
	c := *u
	c.Images = slices.Clone(u.Images)
	return &c
}

// problems turns a validator's violations into one plain error.
func problems(file string, err error) error {
	var lines []string
	switch vs := err.(type) {
	case recipes.Violations:
		for _, v := range vs {
			lines = append(lines, v.Error())
		}
	case templates.Violations:
		for _, v := range vs {
			lines = append(lines, v.Error())
		}
	case bundles.Violations:
		for _, v := range vs {
			lines = append(lines, v.Error())
		}
	default:
		return fmt.Errorf("%s: %w", file, err)
	}
	return fmt.Errorf("%s does not pass its checks, so it was not bumped: %s", file, strings.Join(lines, "; "))
}

// check runs the bot for one entry.
func check(ctx context.Context, opts Options, e *entry) Result {
	r := Result{Kind: e.kind, Name: e.name, FromVersion: e.version, FromRevision: e.revision}
	fail := func(err error) Result {
		r.Status, r.Error = StatusFailed, err.Error()
		return r
	}
	files := map[string][]byte{} // relative to Dir
	read := func(rel string) ([]byte, error) {
		if b, ok := files[rel]; ok {
			return b, nil
		}
		b, err := readInside(opts.Dir, rel)
		if err != nil {
			return nil, err
		}
		files[rel] = b
		return b, nil
	}
	if e.kind == kindTemplate {
		v, err := templateVersion(e, read)
		if err != nil {
			return fail(err)
		}
		e.version, r.FromVersion = v, v
	}
	current, ok := recipes.ParseVersion(e.version)
	if !ok {
		return fail(fmt.Errorf("version %q is not dotted numbers, so the bot cannot compare it", e.version))
	}
	re, err := e.update.Pattern()
	if err != nil {
		return fail(err)
	}
	cands, err := candidates(ctx, opts, e, re)
	if err != nil {
		return fail(err)
	}
	now := opts.Now()
	cooling := coolingFor(opts, e)
	r.SecurityFix = cooling.security
	r.CoolingOff = "none"
	if cooling.wait > 0 {
		r.CoolingOff = days(cooling.wait)
	}
	var chosen *candidate
	var waiting *candidate
	lookups := 0
	for i := range cands {
		c := &cands[i]
		if recipes.CompareVersions(c.parsed, current) <= 0 {
			break
		}
		if cooling.wait > 0 && c.date.IsZero() {
			if lookups == maxDateLookups {
				break
			}
			lookups++
			t := e.targets[0]
			created, ok, err := opts.Registry.Created(ctx, t.Image.Image+":"+upstream.TagFor(t.digestTag, c.version))
			if err != nil {
				return fail(err)
			}
			if !ok {
				return fail(fmt.Errorf("the registry gives no build date for %s:%s, so the bot cannot tell whether it has been out for %s; bump it by hand, or run with --cooling-off 0", t.Image.Image, upstream.TagFor(t.digestTag, c.version), days(cooling.wait)))
			}
			c.date = created
		}
		if cooling.wait > 0 && now.Sub(c.date) < cooling.wait {
			if waiting == nil {
				waiting = c
			}
			continue
		}
		chosen = c
		break
	}
	if cooling.security && (chosen != nil || waiting != nil) {
		r.Notes = append(r.Notes, fmt.Sprintf("The pinned image's last scan (%s) has %d critical and %d high findings, so a new release counts as a security fix and waits %s instead of %s.", e.scan.Date, e.scan.Critical, e.scan.High, days(cooling.wait), days(opts.CoolingOff)))
	}
	if waiting != nil {
		r.Notes = append(r.Notes, fmt.Sprintf("%s came out on %s; it waits until %s, %s after its release.", waiting.version, day(waiting.date), day(waiting.date.Add(cooling.wait)), days(cooling.wait)))
	}
	if chosen == nil {
		return checkSwap(ctx, opts, e, r, read, waiting != nil)
	}

	// A newer version that has cooled off: move every image, the chart,
	// then the version and revision.
	r.ToVersion = chosen.version
	r.ReleaseURL = chosen.url
	if !chosen.date.IsZero() {
		d := chosen.date.UTC()
		r.Released = &d
		age := max(int(now.Sub(chosen.date)/(24*time.Hour)), 0)
		r.AgeDays = &age
	}
	for _, t := range e.targets {
		rel := path.Join(e.dir, t.File)
		data, err := read(rel)
		if err != nil {
			return fail(err)
		}
		oldTag := upstream.TagFor(t.tag, e.version)
		p, err := locate(data, rel, t.Image.Image, oldTag)
		if err != nil {
			return fail(err)
		}
		newTag := upstream.TagFor(t.tag, chosen.version)
		digest, err := resolveDigest(ctx, opts, t.Image.Image, upstream.TagFor(t.digestTag, chosen.version))
		if err != nil {
			return fail(err)
		}
		files[rel] = repin(data, p, newTag, digest)
		r.Images = append(r.Images, ImageChange{File: rel, Image: t.Image.Image, FromTag: p.tag, ToTag: newTag, FromDigest: p.digest, ToDigest: digest})
	}
	manifest := path.Join(e.dir, e.manifest)
	data, err := read(manifest)
	if err != nil {
		return fail(err)
	}
	if e.update.Chart != nil {
		chart, wait, err := pickChart(ctx, opts, e, chosen.version, cooling.wait)
		if err != nil {
			return fail(err)
		}
		if wait != "" {
			r.Status, r.ToVersion, r.ReleaseURL, r.Released, r.AgeDays, r.Images = StatusWaiting, "", "", nil, nil, nil
			r.Notes = append(r.Notes, wait)
			return r
		}
		if data, err = setScalar(data, chart, false, "install", "helm", "version"); err != nil {
			return fail(fmt.Errorf("%s: %w", manifest, err))
		}
		r.FromChart, r.ToChart = e.helm.Version, chart
	}
	if e.kind == kindTemplate {
		// The template keeps its own version; a new revision tells new
		// installs they get the new base image.
		r.ToVersion = chosen.version
		r.ToRevision = e.revision + 1
	} else {
		if data, err = setScalar(data, chosen.version, false, "version"); err != nil {
			return fail(fmt.Errorf("%s: %w", manifest, err))
		}
		r.ToRevision = 1
	}
	if data, err = setScalar(data, strconv.Itoa(r.ToRevision), true, "revision"); err != nil {
		return fail(fmt.Errorf("%s: %w", manifest, err))
	}
	if e.scan != nil {
		// The scan is of the old image; the manifest's checks refuse a
		// scan of another digest. CI scans the new one on the pull request.
		var dropped bool
		if data, dropped, err = dropKey(data, "listing", "scan"); err != nil {
			return fail(fmt.Errorf("%s: %w", manifest, err))
		}
		if dropped {
			r.Notes = append(r.Notes, "The last scan was of the old image, so it was taken out of listing.scan; CI scans the new image on the pull request.")
		}
	}
	files[manifest] = data
	if _, err := parseEntry(e.kind, manifest, data); err != nil {
		return fail(fmt.Errorf("the bumped manifest does not pass its checks, so nothing was written: %w", err))
	}

	// Write only what changed, and only when every lookup worked.
	var changed []string
	for rel, b := range files {
		old, err := readInside(opts.Dir, rel)
		if err != nil {
			return fail(err)
		}
		if string(old) != string(b) {
			changed = append(changed, rel)
		}
	}
	sort.Strings(changed)
	for _, rel := range changed {
		if lines := mentions(files[rel], e.version); len(lines) > 0 {
			r.Notes = append(r.Notes, fmt.Sprintf("%s still names %s on line %s; check whether it should say %s.", rel, e.version, joinInts(lines), chosen.version))
		}
		if !opts.DryRun {
			if err := writeInside(opts.Dir, rel, files[rel]); err != nil {
				return fail(err)
			}
		}
	}
	r.Files = changed
	r.Status = StatusUpdated
	return r
}

// cooling is the wait that applies to one entry.
type coolOff struct {
	wait     time.Duration
	security bool // the shorter wait for a security fix applies
}

// coolingFor is the cooling-off for e: opts.CoolingOff, or the shorter
// security wait when e's pinned image has CRITICAL or HIGH findings in its
// last scan. That is the catalog's own test for security_fix (spec 2.4):
// moving off an image with such findings fixes them, once the new image's
// scan, which CI runs on the pull request, shows them gone. The security
// wait is never zero; only --cooling-off 0, a maintainer bumping by hand,
// takes the newest at once.
func coolingFor(opts Options, e *entry) coolOff {
	c := coolOff{wait: opts.CoolingOff}
	if c.wait <= 0 {
		return coolOff{}
	}
	if e.scan == nil || e.scan.Critical+e.scan.High == 0 {
		return c
	}
	sec := opts.SecurityCoolingOff
	if sec <= 0 {
		sec = DefaultSecurityCoolingOff
	}
	if sec < c.wait {
		c.wait, c.security = sec, true
	}
	return c
}

// checkSwap compares, with no newer version to move to, each pinned digest
// with what its tag points at now. A difference is a possible image swap:
// upstream rebuilt the image, or someone replaced it. It changes nothing.
func checkSwap(ctx context.Context, opts Options, e *entry, r Result, read func(string) ([]byte, error), waiting bool) Result {
	r.Status = StatusCurrent
	if waiting {
		r.Status = StatusWaiting
	}
	for _, t := range e.targets {
		rel := path.Join(e.dir, t.File)
		data, err := read(rel)
		if err != nil {
			r.Status, r.Error = StatusFailed, err.Error()
			return r
		}
		p, err := locate(data, rel, t.Image.Image, upstream.TagFor(t.tag, e.version))
		if err != nil {
			r.Status, r.Error = StatusFailed, err.Error()
			return r
		}
		pulled := upstream.TagFor(t.digestTag, e.version)
		digest, err := resolveDigest(ctx, opts, t.Image.Image, pulled)
		if err != nil {
			r.Status, r.Error = StatusFailed, err.Error()
			return r
		}
		if digest != p.digest {
			r.Status = StatusSwap
			r.Images = append(r.Images, ImageChange{File: rel, Image: t.Image.Image, FromTag: p.tag, ToTag: p.tag, FromDigest: p.digest, ToDigest: digest})
			r.Notes = append(r.Notes, fmt.Sprintf("%s:%s now points at %s, but %s pins %s. Upstream may have rebuilt the image, or someone may have replaced it. Nothing was changed: a person must check where the new image came from before pinning it.", t.Image.Image, pulled, digest, rel, p.digest))
		}
	}
	return r
}

// candidates lists the upstream versions that match the tag pattern,
// newest first, pre-releases left out.
func candidates(ctx context.Context, opts Options, e *entry, re *regexp.Regexp) ([]candidate, error) {
	var out []candidate
	add := func(tag string, date time.Time, url string) {
		m := re.FindStringSubmatch(tag)
		if len(m) < 2 || m[1] == "" {
			return
		}
		v, ok := recipes.ParseVersion(m[1])
		if !ok || strings.ContainsAny(strings.TrimPrefix(m[1], "v"), "-+") {
			return
		}
		out = append(out, candidate{version: m[1], parsed: v, tag: tag, date: date, url: url})
	}
	switch e.update.Watch {
	case upstream.WatchGitHub:
		rels, err := opts.GitHub.Releases(ctx, e.update.Repo)
		if err != nil {
			return nil, err
		}
		for _, rel := range rels {
			if !rel.Prerelease {
				add(rel.Tag, rel.Published, rel.URL)
			}
		}
	case upstream.WatchRegistry:
		if len(e.targets) == 0 {
			return nil, fmt.Errorf("watch: registry-tags needs an image to read the tags of")
		}
		tags, err := opts.Registry.Tags(ctx, e.targets[0].Image.Image)
		if err != nil {
			return nil, err
		}
		for _, t := range tags {
			add(t, time.Time{}, "")
		}
	default:
		return nil, fmt.Errorf("watch %q is not known", e.update.Watch)
	}
	sort.SliceStable(out, func(i, j int) bool { return recipes.CompareVersions(out[i].parsed, out[j].parsed) > 0 })
	// One candidate per version: the earliest release of it.
	var uniq []candidate
	for _, c := range out {
		if n := len(uniq); n > 0 && recipes.CompareVersions(uniq[n-1].parsed, c.parsed) == 0 {
			if !c.date.IsZero() && c.date.Before(uniq[n-1].date) {
				uniq[n-1] = c
			}
			continue
		}
		uniq = append(uniq, c)
	}
	return uniq, nil
}

// pickChart is the newest chart that ships version, out for the
// cooling-off period. wait is set, and chart empty, when there is none
// yet.
func pickChart(ctx context.Context, opts Options, e *entry, version string, cooling time.Duration) (chart, wait string, err error) {
	if e.helm == nil {
		return "", "", fmt.Errorf("update.chart is set but the building block has no install.helm")
	}
	app := upstream.TagFor(e.update.Chart.AppVersion, version)
	list, err := opts.Charts.Versions(ctx, e.helm.Repo, e.helm.Chart)
	if err != nil {
		return "", "", err
	}
	var best *ChartVersion
	var bestV [3]int
	young := false
	for i := range list {
		c := &list[i]
		v, ok := recipes.ParseVersion(c.Version)
		if c.AppVersion != app || !ok || strings.ContainsAny(c.Version, "-+") {
			continue
		}
		if cooling > 0 && opts.Now().Sub(c.Created) < cooling {
			young = true
			continue
		}
		if best == nil || recipes.CompareVersions(v, bestV) > 0 {
			best, bestV = c, v
		}
	}
	switch {
	case best != nil:
		return best.Version, "", nil
	case young:
		return "", fmt.Sprintf("%s is out, but the %s chart that ships it is less than %s old; it waits.", version, e.helm.Chart, days(cooling)), nil
	default:
		return "", fmt.Sprintf("%s is out, but no %s chart in %s ships app version %s yet; it waits for one.", version, e.helm.Chart, e.helm.Repo, app), nil
	}
}

// resolveDigest is the digest image:tag points at now.
func resolveDigest(ctx context.Context, opts Options, image, tag string) (string, error) {
	ref, err := opts.Registry.Resolve(ctx, image+":"+tag)
	if err != nil {
		return "", err
	}
	_, d, ok := strings.Cut(ref, "@")
	if !ok {
		return "", fmt.Errorf("the registry gave no digest for %s:%s", image, tag)
	}
	return d, nil
}

// templateVersion reads the upstream version a template runs from its
// first image's pinned tag, using the tag template in reverse.
func templateVersion(e *entry, read func(string) ([]byte, error)) (string, error) {
	t := e.targets[0]
	rel := path.Join(e.dir, t.File)
	data, err := read(rel)
	if err != nil {
		return "", err
	}
	for _, m := range fullRef.FindAllSubmatch(data, -1) {
		name, tag := string(m[1]), string(m[2])
		if !sameRepo(name+":"+tag, t.Image.Image) {
			continue
		}
		before, after, _ := strings.Cut(t.tag, upstream.Placeholder)
		if strings.HasPrefix(tag, before) && strings.HasSuffix(tag, after) && len(tag) > len(before)+len(after) {
			return tag[len(before) : len(tag)-len(after)], nil
		}
		return "", fmt.Errorf("%s pins %s at tag %s, which does not fit the tag template %s", rel, t.Image.Image, tag, t.tag)
	}
	return "", fmt.Errorf("%s does not pin %s as name:tag@sha256:digest", rel, t.Image.Image)
}

// writeBundleIndex rewrites bundles/index.yaml, when the folder has one,
// from the bundles as they now are, so it lists the new versions.
func writeBundleIndex(opts Options, results []Result) error {
	rel := "bundles/index.yaml"
	if _, err := os.Stat(filepath.Join(opts.Dir, "bundles", "index.yaml")); err != nil {
		return nil
	}
	if opts.DryRun {
		for i := range results {
			if results[i].Kind == kindTool && results[i].Status == StatusUpdated {
				results[i].Files = append(results[i].Files, rel)
			}
		}
		return nil
	}
	c, err := bundles.NewCatalog(os.DirFS(filepath.Join(opts.Dir, "bundles")))
	if err != nil {
		return fmt.Errorf("could not rebuild %s: %w", rel, err)
	}
	old, err := os.ReadFile(filepath.Join(opts.Dir, "bundles", "index.yaml"))
	if err != nil {
		return err
	}
	if string(old) == string(c.Index()) {
		return nil
	}
	for i := range results {
		if results[i].Kind == kindTool && results[i].Status == StatusUpdated {
			results[i].Files = append(results[i].Files, rel)
		}
	}
	return writeInside(opts.Dir, rel, c.Index())
}

// readInside reads rel under dir, refusing a path that leaves it, also
// through a symbolic link.
func readInside(dir, rel string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	b, err := root.ReadFile(filepath.FromSlash(rel))
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", rel, err)
	}
	return b, nil
}

// writeInside replaces rel under dir, keeping its mode.
func writeInside(dir, rel string, data []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	mode := fs.FileMode(0o644)
	if st, err := root.Stat(filepath.FromSlash(rel)); err == nil {
		mode = st.Mode().Perm()
	}
	if err := root.WriteFile(filepath.FromSlash(rel), data, mode); err != nil {
		return fmt.Errorf("cannot write %s: %w", rel, err)
	}
	return nil
}

func day(t time.Time) string { return t.UTC().Format("2006-01-02") }

func days(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		n := int(d / (24 * time.Hour))
		if n == 1 {
			return "1 day"
		}
		return strconv.Itoa(n) + " days"
	}
	return d.String()
}

func joinInts(xs []int) string {
	s := make([]string, len(xs))
	for i, x := range xs {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, ", ")
}
