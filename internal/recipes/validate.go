package recipes

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/upstream"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Rule ids. They are stable: tests and callers match on them.
const (
	RuleYAML              = "yaml"
	RuleSchema            = "schema"
	RuleForbidden         = "forbidden"
	RuleFormat            = "format-version"
	RuleNameFormat        = "name-format"
	RuleNameMatchesFolder = "name-matches-folder"
	RuleNameReserved      = "name-reserved"
	RuleSource            = "source"
	RuleImageDigest       = "image-digest"
	RuleBuildRef          = "build-ref"
	RuleBuildPath         = "build-path"
	RuleIdent             = "ident"
	RuleDuplicate         = "duplicate"
	RulePortRange         = "port-range"
	RulePortRef           = "port-ref"
	RulePath              = "path"
	RuleQuantity          = "quantity"
	RuleBound             = "bound"
	RuleReplicas          = "replicas"
	RuleConfig            = "config"
	RuleRef               = "ref"
	RuleRefUndeclared     = "ref-undeclared"
	RuleRefPlace          = "ref-place"
	RuleSecretLiteral     = "secret-literal"
	RuleCredentialType    = "credential-type"
	RuleCredentialField   = "credential-field"
	RuleEnvName           = "env-name"
	RuleStrategy          = "strategy"
	RuleHealth            = "health"
	RuleDuration          = "duration"
	RuleTools             = "tools"
	RuleVersionRange      = "version-range"
	RuleHostReserved      = "host-reserved"
	RuleAliasReserved     = "alias-reserved"
	RuleListing           = "listing"
	RuleListingFile       = "listing-file"
	RuleListingVerified   = "listing-verified"
	RuleBootstrap         = "bootstrap"
	RuleBackup            = "backup"
	RuleWords             = "words"
	RuleAccess            = "access"
	RuleCategory          = "category"
	RuleUpdate            = "update"
	RuleLogin             = "login"
	// CheckCatalog checks these, because they need other recipes.
	RuleRequiresUnknown = "requires-unknown"
	RuleRequiresCycle   = "requires-cycle"
	RuleRequiresVersion = "requires-version"
	RuleDepExport       = "dep-export"
)

// Bounds of v1. A recipe that needs more is a platform bundle.
var (
	MaxCPU       = resource.MustParse("4")
	MinCPU       = resource.MustParse("10m")
	MaxMemory    = resource.MustParse("16Gi")
	MinMemory    = resource.MustParse("16Mi")
	MaxStorage   = resource.MustParse("100Gi")
	MinStorage   = resource.MustParse("1Mi")
	MaxEphemeral = resource.MustParse("8Gi")
	MinEphemeral = resource.MustParse("64Mi")
	MaxReplicas  = 10
	MaxStart     = 30 * time.Minute
)

var (
	nameRe       = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)
	portNameRe   = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,13}[a-z0-9])?$`)
	labelRe      = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`)
	volumeRe     = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`)
	identRe      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	commitRe     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	imageRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(:[0-9]+)?(/[a-z0-9][a-z0-9._-]*)+(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?@sha256:[a-f0-9]{64}$`)
	versionPart  = `\s*(>=|<=|>|<|=)?\s*v?\d+(\.\d+){0,2}`
	versionRe    = regexp.MustCompile(`^(` + versionPart + `)+\s*$`)
	secretNameRe = regexp.MustCompile(`(?i)(PASSWORD|PASSWD|SECRET|TOKEN|API_?KEY|PRIVATE_?KEY)$`)
	// secretConfigRe is a setting name or variable that says it holds a
	// secret; such a setting must be marked secret: true.
	secretConfigRe = regexp.MustCompile(`(?i)(PASSWORD|PASSWD|_PASS|^PASS|SECRET|TOKEN|API_?KEY|PRIVATE_?KEY|LICEN[CS]E_?KEY|DSN|CONNECTION_?STRING)$`)
	// secretShapes are values that look like real credentials.
	secretShapes = []*regexp.Regexp{
		regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`),
		regexp.MustCompile(`sk_live_[A-Za-z0-9]{10,}`),
		regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{30,}`),
		regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
		regexp.MustCompile(`glpat-[A-Za-z0-9_-]{20,}`),
		regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
		regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`),
		regexp.MustCompile(`xox[abprs]-[A-Za-z0-9-]{10,}`),
		regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	}
	// noMount are paths a volume, tmp dir or file may not cover.
	noMount = []string{"/proc", "/sys", "/dev", "/run/secrets/kubernetes.io"}
	// systemDirs may not be mounted over as a whole: a volume there hides
	// the image's own files. /tmp always gets the pod's scratch directory.
	systemDirs = map[string]bool{"/tmp": true, "/bin": true, "/boot": true, "/etc": true, "/lib": true,
		"/lib64": true, "/root": true, "/run": true, "/sbin": true, "/usr": true, "/var": true, "/home": true}
	// reservedAliases would collide with the generator's own name parts
	// (<app>-preview, <app>-env, <app>-v-<volume>, <app>-h-<port>,
	// <app>-d-<alias>).
	reservedAliases = map[string]bool{"preview": true, "env": true, "v": true, "h": true, "d": true}
)

// field is a value with references and where it is.
type field struct {
	loc   []string
	where string
	text  string
	// allowed are the reference kinds this place takes.
	allowed map[string]bool
}

var (
	allKinds    = map[string]bool{"config": true, "secret": true, "cred": true, "dep": true, "size": true, "app": true}
	plainKinds  = map[string]bool{"config": true, "size": true, "app": true}
	exportKinds = map[string]bool{"config": true, "secret": true, "size": true, "app": true}
	// loginKinds are what login.env may read: the sign-in client only
	// there.
	loginKinds = map[string]bool{"config": true, "app": true, "login": true}
)

func (p *parser) checkRules(r *Recipe) {
	p.checkMeta(r)
	p.checkWords(r)
	p.checkSource(r)
	p.checkRun(r)
	p.checkConfig(r)
	p.checkSizes(r)
	p.checkSecrets(r)
	p.checkNeeds(r)
	p.checkRequires(r)
	p.checkEnvNames(r)
	p.checkRefs(r)
	p.checkHealth(r)
	p.checkHosts(r)
	p.checkUpgrade(r)
	p.checkBackup(r)
	p.checkTools(r)
	p.checkListing(r)
	p.checkBootstrap(r)
	p.checkUpdate(r)
	if _, _, err := ParseSleep(r.Sleep); err != nil {
		p.at(RuleDuration, err.Error(), "sleep")
	}
	p.checkAccess(r)
	p.checkLogin(r)
}

// checkAccess checks default_access and open_paths.
func (p *parser) checkAccess(r *Recipe) {
	switch r.DefaultAccess {
	case "", model.AccessMembers, model.AccessAnyone:
	default:
		p.at(RuleAccess, "default_access is members or anyone", "default_access")
	}
	if len(r.OpenPaths) > 20 {
		p.at(RuleAccess, "a recipe may list at most 20 open paths", "open_paths")
	}
	seen := map[string]bool{}
	for i, o := range r.OpenPaths {
		if err := model.CheckOpenPath(o); err != nil {
			p.at(RuleAccess, err.Error(), "open_paths", fmt.Sprint(i))
		}
		if seen[o] {
			p.at(RuleDuplicate, "open path "+o+" is listed twice", "open_paths", fmt.Sprint(i))
		}
		seen[o] = true
	}
}

// NewAppAccess is who may open a new app of r: its default_access, or
// members when it says none.
func (r *Recipe) NewAppAccess() string {
	if r.DefaultAccess == model.AccessAnyone {
		return model.AccessAnyone
	}
	return model.AccessMembers
}

// checkUpdate checks the update: block the update bot reads.
func (p *parser) checkUpdate(r *Recipe) {
	u := r.Update
	if u == nil {
		return
	}
	for _, pr := range upstream.Check(u) {
		p.at(RuleUpdate, pr.Msg, append([]string{"update"}, pr.Loc...)...)
	}
	if u.Chart != nil {
		p.at(RuleUpdate, "chart is for building blocks installed with Helm; a recipe moves its image", "update", "chart")
	}
	if len(u.Images) == 0 && r.Source.Image == "" {
		p.at(RuleUpdate, "this recipe builds its own image, so update needs images: the base images to move, such as the FROM line of its Dockerfile", "update")
	}
}

func (p *parser) checkListing(r *Recipe) {
	l := r.Listing
	if l == nil {
		return
	}
	for _, pr := range listing.Check(l) {
		p.at(RuleListing, pr.Msg, append([]string{"listing"}, pr.Loc...)...)
	}
	// The verified badge is for recipes that need no special trust.
	if l.Verified && r.RunsAsRoot() {
		p.at(RuleListingVerified, "a recipe that runs as root (run.user: 0) cannot be verified; run as the image's own user, or drop verified", "listing", "verified")
	}
	// A verified recipe is listed on the front of the marketplace, so it
	// must say what someone gets and when to pick it.
	if l.Verified && strings.TrimSpace(r.Headline) == "" {
		p.at(RuleListingVerified, "a verified recipe needs a headline: a short plain phrase that says what someone gets, such as \"Your own photo library\"", "listing", "verified")
	}
	if l.Verified && strings.TrimSpace(r.UseWhen) == "" {
		p.at(RuleListingVerified, "a verified recipe needs use_when: one plain sentence on when to pick it", "listing", "verified")
	}
	if l.Verified && r.Source.Image == "" {
		p.at(RuleListingVerified, "a recipe built from source cannot be verified yet; only a pinned image from the project's own publisher can", "listing", "verified")
	}
	if s := l.Scan; s != nil && r.ImageDigest() != "" && s.Digest != "" && s.Digest != r.ImageDigest() {
		p.at(RuleListing, fmt.Sprintf("the scan is of %s, but the recipe runs %s; scan the pinned image again", s.Digest, r.ImageDigest()), "listing", "scan", "digest")
	}
}

// checkWords checks what people and AIs choose an app by: headline,
// search_terms, use_when, tags, upgrade.notes and the category.
func (p *parser) checkWords(r *Recipe) {
	for _, pr := range listing.CheckWords(listing.Words{Headline: r.Headline, Summary: r.Summary, SearchTerms: r.SearchTerms, UseWhen: r.UseWhen, Tags: r.Tags, UpgradeNotes: r.Upgrade.Notes}) {
		p.at(RuleWords, pr.Msg, pr.Loc...)
	}
	if msg := listing.CheckCategory(r.Category); msg != "" {
		p.at(RuleCategory, msg, "category")
	}
}

func (p *parser) checkMeta(r *Recipe) {
	if _, _, ok := find(p.root, "recipe"); ok && r.Format != Format {
		p.at(RuleFormat, fmt.Sprintf("recipe: %d is a format this Hatchyard does not read; write recipe: %d", r.Format, Format), "recipe")
	}
	// The marketplace links to it, so it must be a plain https address.
	if _, _, ok := find(p.root, "homepage"); ok && !listing.HTTPSURL(r.Homepage) {
		p.at(RuleSchema, fmt.Sprintf("homepage %q must be an https address", r.Homepage), "homepage")
	}
	if _, _, ok := find(p.root, "name"); !ok {
		return
	}
	if !nameRe.MatchString(r.Name) {
		p.at(RuleNameFormat, fmt.Sprintf("name %q must be lower-case letters, digits and dashes, start with a letter and be at most 40 characters", r.Name), "name")
	}
	if dir := path.Dir(p.file); dir != "." && path.Base(dir) != r.Name {
		p.at(RuleNameMatchesFolder, fmt.Sprintf("name %q does not match its folder %q", r.Name, path.Base(dir)), "name")
	}
	if r.Name == "hatchyard" || r.Name == "default" || strings.HasPrefix(r.Name, "kube-") {
		p.at(RuleNameReserved, fmt.Sprintf("%s is a name Hatchyard or Kubernetes uses for itself; choose another", r.Name), "name")
	} else if IsReservedHost(r.Name) {
		p.at(RuleNameReserved, fmt.Sprintf("%s would be the default host %s.<domain>, which Hatchyard keeps for itself; choose another name", r.Name, r.Name), "name")
	}
}

func (p *parser) checkSource(r *Recipe) {
	s := r.Source
	if (s.Image == "") == (s.Build == nil) {
		p.at(RuleSource, "source needs exactly one of image or build", "source")
	}
	if s.Image != "" && !imageRe.MatchString(s.Image) {
		msg := fmt.Sprintf("image %q must be pinned by digest, like docker.io/library/postgres:17@sha256:<64 hex>", s.Image)
		if !strings.Contains(s.Image, "@sha256:") {
			msg = fmt.Sprintf("image %q has no digest; a tag can change under you. Pin it: <image>:<tag>@sha256:<64 hex> (docker buildx imagetools inspect <image>:<tag> prints it)", s.Image)
		}
		p.at(RuleImageDigest, msg, "source", "image")
	}
	if b := s.Build; b != nil {
		if !commitRe.MatchString(b.Ref) {
			p.at(RuleBuildRef, fmt.Sprintf("build ref %q must be a full 40-character commit, never a branch or tag", b.Ref), "source", "build", "ref")
		}
		for _, f := range []struct{ key, v string }{{"dockerfile", b.Dockerfile}, {"context", b.Context}} {
			if f.v != "" && f.v != "." && (!fs.ValidPath(f.v) || strings.Contains(f.v, "..")) {
				p.at(RuleBuildPath, fmt.Sprintf("build %s %q must be a relative path inside the repository", f.key, f.v), "source", "build", f.key)
			}
		}
		if b.Buildpack != "" {
			p.at(RuleSource, "buildpack builds are not available yet; use a dockerfile", "source", "build", "buildpack")
		}
	}
}

func (p *parser) checkRun(r *Recipe) {
	ports := map[string]bool{}
	numbers := map[int]bool{}
	for i, pt := range r.Run.Ports {
		loc := []string{"run", "ports", strconv.Itoa(i)}
		if !portNameRe.MatchString(pt.Name) {
			p.at(RuleIdent, fmt.Sprintf("port name %q must be lower-case letters, digits and dashes, at most 15 characters", pt.Name), append(loc, "name")...)
		}
		if ports[pt.Name] {
			p.at(RuleDuplicate, fmt.Sprintf("port %q is declared more than once", pt.Name), append(loc, "name")...)
		}
		ports[pt.Name] = true
		if pt.Port < 1 || pt.Port > 65535 {
			p.at(RulePortRange, fmt.Sprintf("port %q number %d is outside 1-65535", pt.Name, pt.Port), append(loc, "port")...)
		} else if numbers[pt.Port] {
			p.at(RuleDuplicate, fmt.Sprintf("port number %d is declared more than once", pt.Port), append(loc, "port")...)
		}
		numbers[pt.Port] = true
	}

	paths := map[string]bool{}
	checkPath := func(loc []string, what, v string) {
		if !strings.HasPrefix(v, "/") || path.Clean(v) != v || v == "/" {
			p.at(RulePath, fmt.Sprintf("%s %q must be an absolute, clean path inside the container, not /", what, v), loc...)
			return
		}
		if systemDirs[v] {
			p.at(RulePath, fmt.Sprintf("%s %q would hide a system folder of the image; mount a folder below it", what, v), loc...)
			return
		}
		for _, bad := range noMount {
			if v == bad || strings.HasPrefix(v, bad+"/") {
				p.at(RulePath, fmt.Sprintf("%s %q is under %s, which belongs to the system", what, v, bad), loc...)
				return
			}
		}
		if paths[v] {
			p.at(RuleDuplicate, fmt.Sprintf("path %q is mounted more than once", v), loc...)
		}
		paths[v] = true
	}
	vols := map[string]bool{}
	for i, v := range r.Run.Volumes {
		loc := []string{"run", "volumes", strconv.Itoa(i)}
		if !volumeRe.MatchString(v.Name) {
			p.at(RuleIdent, fmt.Sprintf("volume name %q must be lower-case letters, digits and dashes, at most 20 characters", v.Name), append(loc, "name")...)
		}
		if vols[v.Name] {
			p.at(RuleDuplicate, fmt.Sprintf("volume %q is declared more than once", v.Name), append(loc, "name")...)
		}
		vols[v.Name] = true
		checkPath(append(loc, "path"), "volume path", v.Path)
		p.checkVolumeSize(r, append(loc, "size"), v.Size)
	}
	for i, t := range r.Run.Tmp {
		if t == "/tmp" {
			continue // always mounted; listing it is harmless
		}
		checkPath([]string{"run", "tmp", strconv.Itoa(i)}, "tmp path", t)
	}
	for i, n := range r.Needs {
		for _, fp := range sortedKeys(n.Files) {
			checkPath([]string{"needs", strconv.Itoa(i), "files", fp}, "credential file", fp)
		}
	}

	if r.Run.Replicas < 0 || r.Run.Replicas > MaxReplicas {
		p.at(RuleReplicas, fmt.Sprintf("replicas must be 1 to %d", MaxReplicas), "run", "replicas")
	} else if r.Run.Replicas > 1 && len(r.Run.Volumes) > 0 {
		p.at(RuleReplicas, "an app with a volume runs one replica: volumes are ReadWriteOnce", "run", "replicas")
	}
}

func (p *parser) checkVolumeSize(r *Recipe, loc []string, v string) {
	if v == "${size.storage}" {
		for _, s := range SizeNames {
			if sz, ok := r.Sizes[s]; ok && sz.Storage == "" {
				p.at(RuleRefUndeclared, fmt.Sprintf("a volume uses ${size.storage}, but size %s has no storage", s), "sizes", s)
			}
		}
		return
	}
	if strings.Contains(v, "${") {
		p.at(RuleRefPlace, fmt.Sprintf("volume size %q must be a quantity like 5Gi or exactly ${size.storage}", v), loc...)
		return
	}
	p.checkQuantity(loc, "volume size", v, MinStorage, MaxStorage)
}

func (p *parser) checkQuantity(loc []string, what, v string, lo, hi resource.Quantity) {
	q, err := resource.ParseQuantity(v)
	if err != nil {
		p.at(RuleQuantity, fmt.Sprintf("%s %q is not a Kubernetes quantity, like 500m, 1, 256Mi or 5Gi", what, v), loc...)
		return
	}
	if q.Cmp(lo) < 0 || q.Cmp(hi) > 0 {
		p.at(RuleBound, fmt.Sprintf("%s %s must be between %s and %s", what, v, lo.String(), hi.String()), loc...)
	}
}

// checkValue reports whether v is a valid value of the config item.
func checkValue(c ConfigItem, v string) error {
	switch c.Type {
	case "int":
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return fmt.Errorf("%q is not a whole number", v)
		}
		if c.Min != nil && n < *c.Min {
			return fmt.Errorf("%d is below the minimum %d", n, *c.Min)
		}
		if c.Max != nil && n > *c.Max {
			return fmt.Errorf("%d is above the maximum %d", n, *c.Max)
		}
	case "bool":
		if v != "true" && v != "false" {
			return fmt.Errorf("%q is not true or false", v)
		}
	case "enum":
		if !slices.Contains(c.Values, v) {
			return fmt.Errorf("%q is not one of %s", v, strings.Join(c.Values, ", "))
		}
	case "string":
		if c.MaxLength > 0 && len(v) > c.MaxLength {
			return fmt.Errorf("is longer than %d characters", c.MaxLength)
		}
		if c.Pattern != "" {
			re, err := regexp.Compile(`^(?:` + c.Pattern + `)$`)
			if err != nil {
				return fmt.Errorf("pattern %q is not a valid regular expression", c.Pattern)
			}
			if !re.MatchString(v) {
				return fmt.Errorf("%q does not match %s", v, c.Pattern)
			}
		}
	}
	return nil
}

func (p *parser) checkConfig(r *Recipe) {
	for _, name := range r.ConfigOrder {
		c := r.Config[name]
		loc := []string{"config", name}
		if !identRe.MatchString(name) {
			p.at(RuleIdent, fmt.Sprintf("config name %q must be lower-case letters, digits and underscores, starting with a letter", name), loc...)
		}
		if c.Type == "enum" && len(c.Values) == 0 {
			p.at(RuleConfig, fmt.Sprintf("config %s is an enum and needs values", name), loc...)
		}
		if c.Type != "enum" && len(c.Values) > 0 {
			p.at(RuleConfig, fmt.Sprintf("config %s has values, but only an enum takes them", name), append(loc, "values")...)
		}
		if c.Type != "int" && (c.Min != nil || c.Max != nil) {
			p.at(RuleConfig, fmt.Sprintf("config %s has min or max, but only an int takes them", name), loc...)
		}
		if c.Type != "string" && (c.Pattern != "" || c.MaxLength > 0) {
			p.at(RuleConfig, fmt.Sprintf("config %s has pattern or maxLength, but only a string takes them", name), loc...)
		}
		if c.Pattern != "" {
			if _, err := regexp.Compile(c.Pattern); err != nil {
				p.at(RuleConfig, fmt.Sprintf("config %s pattern %q is not a valid regular expression", name, c.Pattern), append(loc, "pattern")...)
			}
		}
		if c.Min != nil && c.Max != nil && *c.Min > *c.Max {
			p.at(RuleConfig, fmt.Sprintf("config %s has min above max", name), append(loc, "min")...)
		}
		if c.Secret {
			if c.Type != "string" {
				p.at(RuleConfig, fmt.Sprintf("config %s is secret, so it must be a string", name), append(loc, "type")...)
			}
			if c.Default != nil {
				p.at(RuleConfig, fmt.Sprintf("config %s is secret, so it cannot have a default: a default would be a secret written in the recipe", name), append(loc, "default")...)
			}
		} else if secretConfigRe.MatchString(name) || (c.Env != "" && secretConfigRe.MatchString(c.Env)) {
			p.at(RuleConfig, fmt.Sprintf("config %s looks like it holds a secret; mark it secret: true so its value goes to the app's Secret and is never shown", name), loc...)
		}
		if c.Default != nil {
			if err := checkValue(c, *c.Default); err != nil {
				p.at(RuleConfig, fmt.Sprintf("config %s default: %v", name, err), append(loc, "default")...)
			}
		}
	}
}

func (p *parser) checkSizes(r *Recipe) {
	for _, s := range SizeNames {
		sz, ok := r.Sizes[s]
		if !ok {
			continue
		}
		loc := []string{"sizes", s}
		p.checkQuantity(append(loc, "cpu"), "cpu of size "+s, sz.CPU, MinCPU, MaxCPU)
		p.checkQuantity(append(loc, "memory"), "memory of size "+s, sz.Memory, MinMemory, MaxMemory)
		if sz.Storage != "" {
			p.checkQuantity(append(loc, "storage"), "storage of size "+s, sz.Storage, MinStorage, MaxStorage)
		}
		if sz.Ephemeral != "" {
			p.checkQuantity(append(loc, "ephemeral"), "ephemeral of size "+s, sz.Ephemeral, MinEphemeral, MaxEphemeral)
		}
		if sz.Reserve != "" {
			if hi, err := resource.ParseQuantity(sz.Memory); err == nil {
				p.checkQuantity(append(loc, "reserve"), "reserve of size "+s, sz.Reserve, MinMemory, hi)
			}
		}
		// The bound is per app, not per copy.
		if n := int64(max(r.Run.Replicas, 1)); n > 1 {
			for _, b := range []struct {
				key, v string
				hi     resource.Quantity
			}{{"cpu", sz.CPU, MaxCPU}, {"memory", sz.Memory, MaxMemory}} {
				q, err := resource.ParseQuantity(b.v)
				if err != nil {
					continue
				}
				total := q.DeepCopy()
				for i := int64(1); i < n; i++ {
					total.Add(q)
				}
				if total.Cmp(b.hi) > 0 {
					p.at(RuleBound, fmt.Sprintf("size %s: %s %s times %d replicas is %s, above the per-app limit of %s", s, b.key, b.v, n, total.String(), b.hi.String()), append(loc, b.key)...)
				}
			}
		}
		for _, k := range sortedKeys(sz.Config) {
			c, ok := r.Config[k]
			if !ok {
				p.at(RuleConfig, fmt.Sprintf("size %s sets config %s, which is not declared in config", s, k), append(loc, "config", k)...)
				continue
			}
			if c.Secret {
				p.at(RuleConfig, fmt.Sprintf("size %s sets config %s, which is secret; a secret setting comes only from the user", s, k), append(loc, "config", k)...)
				continue
			}
			if err := checkValue(c, sz.Config[k]); err != nil {
				p.at(RuleConfig, fmt.Sprintf("size %s config %s: %v", s, k, err), append(loc, "config", k)...)
			}
		}
	}
}

func (p *parser) checkSecrets(r *Recipe) {
	seen := map[string]bool{}
	for i, s := range r.Secrets {
		loc := []string{"secrets", strconv.Itoa(i), "name"}
		if !identRe.MatchString(s.Name) {
			p.at(RuleIdent, fmt.Sprintf("secret name %q must be lower-case letters, digits and underscores, starting with a letter", s.Name), loc...)
		}
		if seen[s.Name] {
			p.at(RuleDuplicate, fmt.Sprintf("secret %q is declared more than once", s.Name), loc...)
		}
		seen[s.Name] = true
	}
}

func (p *parser) checkNeeds(r *Recipe) {
	seen := map[string]bool{}
	for i, n := range r.Needs {
		loc := []string{"needs", strconv.Itoa(i)}
		if !identRe.MatchString(n.As) {
			p.at(RuleIdent, fmt.Sprintf("needs as %q must be lower-case letters, digits and underscores, starting with a letter", n.As), append(loc, "as")...)
		}
		if seen[n.As] {
			p.at(RuleDuplicate, fmt.Sprintf("needs as %q is used more than once", n.As), append(loc, "as")...)
		}
		if n.As == SettingsNeed {
			p.at(RuleAliasReserved, fmt.Sprintf("needs as %q is kept for the app's secret settings; choose another", n.As), append(loc, "as")...)
		}
		seen[n.As] = true
		fields, ok := p.types.Fields(n.Type)
		if !ok {
			p.at(RuleCredentialType, fmt.Sprintf("credential type %q is not a known type; known types are listed in the registry's types folder", n.Type), append(loc, "type")...)
			continue
		}
		for _, k := range sortedKeys(n.Env) {
			if !slices.Contains(fields, n.Env[k]) {
				p.at(RuleCredentialField, fmt.Sprintf("%s has no field %q; its fields are %s", n.Type, n.Env[k], strings.Join(fields, ", ")), append(loc, "env", k)...)
			}
		}
		for _, k := range sortedKeys(n.Files) {
			if !slices.Contains(fields, n.Files[k]) {
				p.at(RuleCredentialField, fmt.Sprintf("%s has no field %q; its fields are %s", n.Type, n.Files[k], strings.Join(fields, ", ")), append(loc, "files", k)...)
			}
		}
	}
}

func (p *parser) checkRequires(r *Recipe) {
	seen := map[string]bool{}
	for i, q := range r.Requires {
		loc := []string{"requires", strconv.Itoa(i)}
		if !nameRe.MatchString(q.Recipe) {
			p.at(RuleNameFormat, fmt.Sprintf("requires recipe %q is not a recipe name", q.Recipe), append(loc, "recipe")...)
		}
		if q.Recipe == r.Name {
			p.at(RuleRequiresCycle, fmt.Sprintf("%s requires itself", r.Name), append(loc, "recipe")...)
		}
		if !labelRe.MatchString(q.As) || strings.Contains(q.As, "-") {
			p.at(RuleIdent, fmt.Sprintf("requires as %q must be lower-case letters and digits, starting with a letter, at most 30 characters", q.As), append(loc, "as")...)
		}
		if reservedAliases[q.As] {
			p.at(RuleAliasReserved, fmt.Sprintf("requires as %q is a name Hatchyard uses for the app's own objects; choose another", q.As), append(loc, "as")...)
		}
		if seen[q.As] {
			p.at(RuleDuplicate, fmt.Sprintf("requires as %q is used more than once", q.As), append(loc, "as")...)
		}
		seen[q.As] = true
		if q.Version != "" && !versionRe.MatchString(q.Version) {
			p.at(RuleVersionRange, fmt.Sprintf("version %q must be constraints like \">=16 <18\"", q.Version), append(loc, "version")...)
		}
	}
	for _, k := range sortedKeys(r.Exports) {
		if !identRe.MatchString(k) {
			p.at(RuleIdent, fmt.Sprintf("export name %q must be lower-case letters, digits and underscores, starting with a letter", k), "exports", k)
		}
	}
}

// envSources lists every environment variable the recipe sets and where.
func (r *Recipe) envSources() []field {
	var out []field
	for _, k := range sortedKeys(r.Run.Env) {
		out = append(out, field{loc: []string{"run", "env", k}, where: k})
	}
	for _, name := range r.ConfigOrder {
		if e := r.Config[name].Env; e != "" {
			out = append(out, field{loc: []string{"config", name, "env"}, where: e})
		}
	}
	for i, s := range r.Secrets {
		if s.Env != "" {
			out = append(out, field{loc: []string{"secrets", strconv.Itoa(i), "env"}, where: s.Env})
		}
	}
	for i, n := range r.Needs {
		for _, k := range sortedKeys(n.Env) {
			out = append(out, field{loc: []string{"needs", strconv.Itoa(i), "env", k}, where: k})
		}
	}
	for i, q := range r.Requires {
		for _, k := range sortedKeys(q.Env) {
			out = append(out, field{loc: []string{"requires", strconv.Itoa(i), "env", k}, where: k})
		}
	}
	return out
}

func (p *parser) checkEnvNames(r *Recipe) {
	seen := map[string]bool{}
	for _, f := range r.envSources() {
		if !envNameRe.MatchString(f.where) {
			p.at(RuleEnvName, fmt.Sprintf("%q is not an environment variable name: letters, digits and underscores, not starting with a digit", f.where), f.loc...)
		}
		if seen[f.where] {
			p.at(RuleDuplicate, fmt.Sprintf("environment variable %s is set more than once", f.where), f.loc...)
		}
		seen[f.where] = true
	}
}

// refFields lists every value that may hold references, with the kinds
// each place takes.
func (r *Recipe) refFields() []field {
	var out []field
	for _, k := range sortedKeys(r.Run.Env) {
		out = append(out, field{[]string{"run", "env", k}, "run.env." + k, r.Run.Env[k], allKinds})
	}
	for i, c := range r.Run.Command {
		out = append(out, field{[]string{"run", "command", strconv.Itoa(i)}, "run.command", c, plainKinds})
	}
	for i, a := range r.Run.Args {
		out = append(out, field{[]string{"run", "args", strconv.Itoa(i)}, "run.args", a, plainKinds})
	}
	for i, q := range r.Requires {
		for _, k := range sortedKeys(q.Env) {
			out = append(out, field{[]string{"requires", strconv.Itoa(i), "env", k}, "requires." + q.As + ".env." + k, q.Env[k], allKinds})
		}
	}
	for _, k := range sortedKeys(r.Exports) {
		out = append(out, field{[]string{"exports", k}, "exports." + k, r.Exports[k], exportKinds})
	}
	if r.Login != nil {
		for _, k := range sortedKeys(r.Login.Env) {
			out = append(out, field{[]string{"login", "env", k}, "login.env." + k, r.Login.Env[k], loginKinds})
		}
	}
	return out
}

func (p *parser) checkRefs(r *Recipe) {
	for _, f := range r.refFields() {
		refs, err := refsOf(f.text)
		if err != nil {
			p.at(RuleRef, f.where+": "+err.Error(), f.loc...)
			continue
		}
		for _, ref := range refs {
			if !f.allowed[ref.Kind] {
				p.at(RuleRefPlace, fmt.Sprintf("%s: %s cannot be used here; %s", f.where, ref, placeHint(f.allowed)), f.loc...)
				continue
			}
			// A secret setting is a secret wherever it goes: never in the
			// pod spec (command, args).
			if ref.Kind == "config" && !f.allowed["secret"] && r.Config[ref.Path[0]].Secret {
				p.at(RuleRefPlace, fmt.Sprintf("%s: %s is a secret setting and cannot be used here; %s", f.where, ref, placeHint(f.allowed)), f.loc...)
				continue
			}
			if msg := r.undeclared(ref, p.types); msg != "" {
				p.at(RuleRefUndeclared, f.where+": "+msg, f.loc...)
			}
		}
		p.checkLiteral(f, refs)
	}
	for _, name := range r.ConfigOrder {
		if d := r.Config[name].Default; d != nil {
			p.checkLiteral(field{loc: []string{"config", name, "default"}, where: "config." + name + ".default", text: *d}, nil)
		}
	}
	for _, s := range SizeNames {
		for _, k := range sortedKeys(r.Sizes[s].Config) {
			p.checkLiteral(field{loc: []string{"sizes", s, "config", k}, where: "sizes." + s + ".config." + k, text: r.Sizes[s].Config[k]}, nil)
		}
	}
}

func placeHint(allowed map[string]bool) string {
	if allowed["login"] {
		return "login.env may use login, config and app"
	}
	if allowed["cred"] {
		return "see the list in the guide"
	}
	if allowed["secret"] {
		return "exports may use config, secret, size and app"
	}
	return "command and args are visible in the pod spec, so they may use only config, size and app; pass secrets in env"
}

// checkLiteral refuses values that look like real credentials, and plain
// literals in variables whose names say they hold a secret.
func (p *parser) checkLiteral(f field, refs []Ref) {
	for _, re := range secretShapes {
		if re.MatchString(f.text) {
			p.at(RuleSecretLiteral, f.where+": this looks like a real credential. Never put one in a recipe: name its type in needs, or generate one in secrets", f.loc...)
			return
		}
	}
	if len(f.loc) == 3 && f.loc[0] == "run" && f.loc[1] == "env" && len(refs) == 0 && secretNameRe.MatchString(f.loc[2]) {
		if v := strings.TrimSpace(f.text); v != "" && v != "true" && v != "false" {
			if _, err := strconv.Atoi(v); err != nil {
				p.at(RuleSecretLiteral, fmt.Sprintf("%s holds a fixed value, but its name says it is a secret; use ${secret.<name>} or ${cred.<need>.<field>}", f.loc[2]), f.loc...)
			}
		}
	}
}

// undeclared explains why ref names something the recipe does not declare,
// or returns "".
func (r *Recipe) undeclared(ref Ref, types CredentialTypes) string {
	switch ref.Kind {
	case "config":
		if _, ok := r.Config[ref.Path[0]]; !ok {
			return fmt.Sprintf("%s reads config %s, which is not declared in config", ref, ref.Path[0])
		}
	case "secret":
		if _, ok := r.secret(ref.Path[0]); !ok {
			return fmt.Sprintf("%s reads secret %s, which is not declared in secrets", ref, ref.Path[0])
		}
	case "cred":
		n, ok := r.need(ref.Path[0])
		if !ok {
			return fmt.Sprintf("%s reads credential %s, which is not an as name in needs", ref, ref.Path[0])
		}
		if fields, ok := types.Fields(n.Type); ok && !slices.Contains(fields, ref.Path[1]) {
			return fmt.Sprintf("%s: %s has no field %q", ref, n.Type, ref.Path[1])
		}
	case "dep":
		if _, ok := r.require(ref.Path[0]); !ok {
			return fmt.Sprintf("%s reads dependency %s, which is not an as name in requires", ref, ref.Path[0])
		}
	case "size":
		if ref.Path[0] == "storage" {
			for _, s := range SizeNames {
				if sz, ok := r.Sizes[s]; ok && sz.Storage == "" {
					return fmt.Sprintf("%s is used, but size %s has no storage", ref, s)
				}
			}
		}
	case "app":
		if (ref.Path[0] == "host" || ref.Path[0] == "url") && !r.hasPublicPort() {
			return fmt.Sprintf("%s is used, but the recipe has no public port", ref)
		}
	}
	return ""
}

func (p *parser) checkHealth(r *Recipe) {
	h := r.Health
	n := 0
	if h.HTTP != nil {
		n++
		if _, ok := r.port(h.HTTP.Port); !ok {
			p.at(RulePortRef, fmt.Sprintf("health checks port %q, which is not in run.ports", h.HTTP.Port), "health", "http", "port")
		}
	}
	if h.TCP != nil {
		n++
		if _, ok := r.port(h.TCP.Port); !ok {
			p.at(RulePortRef, fmt.Sprintf("health checks port %q, which is not in run.ports", h.TCP.Port), "health", "tcp", "port")
		}
	}
	if len(h.Exec) > 0 {
		n++
	}
	if n > 1 {
		p.at(RuleHealth, "health takes one of http, tcp or exec", "health")
	}
	for _, d := range []struct {
		key    string
		v      string
		lo, hi time.Duration
	}{{"start", h.Start, time.Second, MaxStart}, {"interval", h.Interval, time.Second, 5 * time.Minute}} {
		if d.v == "" {
			continue
		}
		v, err := time.ParseDuration(d.v)
		if err != nil {
			p.at(RuleDuration, fmt.Sprintf("health %s %q is not a duration like 90s or 2m", d.key, d.v), "health", d.key)
		} else if v < d.lo || v > d.hi {
			p.at(RuleBound, fmt.Sprintf("health %s must be between %s and %s", d.key, d.lo, d.hi), "health", d.key)
		}
	}
}

func (p *parser) checkHosts(r *Recipe) {
	ports := map[string]bool{}
	prefixes := map[string]bool{}
	for i, h := range r.Hosts {
		loc := []string{"hosts", strconv.Itoa(i)}
		pt, ok := r.port(h.Port)
		switch {
		case !ok:
			p.at(RulePortRef, fmt.Sprintf("host names port %q, which is not in run.ports", h.Port), append(loc, "port")...)
		case !pt.Public:
			p.at(RulePortRef, fmt.Sprintf("host names port %q, which is not public", h.Port), append(loc, "port")...)
		case ports[h.Port]:
			p.at(RuleDuplicate, fmt.Sprintf("port %q has more than one host", h.Port), append(loc, "port")...)
		}
		ports[h.Port] = true
		if h.Prefix != "" {
			if !labelRe.MatchString(h.Prefix) {
				p.at(RuleIdent, fmt.Sprintf("host prefix %q must be a DNS label: lower-case letters, digits and dashes", h.Prefix), append(loc, "prefix")...)
			} else if IsReservedHost(h.Prefix) {
				p.at(RuleHostReserved, fmt.Sprintf("host prefix %q is a host Hatchyard keeps for itself; choose another", h.Prefix), append(loc, "prefix")...)
			}
			if prefixes[h.Prefix] {
				p.at(RuleDuplicate, fmt.Sprintf("host prefix %q is used more than once", h.Prefix), append(loc, "prefix")...)
			}
			prefixes[h.Prefix] = true
		}
	}
}

func (p *parser) checkUpgrade(r *Recipe) {
	// Ruling E3: two copies of an app writing one volume can corrupt it.
	if r.Upgrade.Strategy == "bluegreen" && len(r.Run.Volumes) > 0 && r.Upgrade.SharedVolume != "safe" {
		p.at(RuleStrategy, "bluegreen runs two copies at once, and this app has a volume; use recreate, or add sharedVolume: safe if the app tolerates two copies on one volume", "upgrade", "strategy")
	}
}

func (p *parser) checkTools(r *Recipe) {
	o := r.Tools.OpenAPI
	if o == nil {
		return
	}
	if _, ok := r.port(o.Port); !ok {
		p.at(RulePortRef, fmt.Sprintf("tools.openapi names port %q, which is not in run.ports", o.Port), "tools", "openapi", "port")
	}
	if o.Auth != nil {
		if name, ok := strings.CutPrefix(o.Auth.From, "output."); ok {
			if b := r.Bootstrap; !b.Automatic() || b.Outputs[name] == "" {
				p.at(RuleTools, fmt.Sprintf("tools.openapi.auth.from %q names no output of the bootstrap", o.Auth.From), "tools", "openapi", "auth", "from")
			}
			return
		}
		name, ok := strings.CutPrefix(o.Auth.From, "secret.")
		if _, declared := r.secret(name); !ok || !declared {
			p.at(RuleTools, fmt.Sprintf("tools.openapi.auth.from %q must be secret.<name> of a declared secret or output.<name> of a bootstrap output", o.Auth.From), "tools", "openapi", "auth", "from")
		}
	}
}
