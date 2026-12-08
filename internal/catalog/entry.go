// Package catalog is the marketplace's one view of what it lists: an Entry
// per app (a recipe), template or platform tool (a bundle), whatever its
// trust level. The pages read Entry and nothing else, so the three kinds
// and three trust levels do not leak into every page (Ruling C1).
//
// Entry is computed when the catalog loads; there is no new manifest
// format. Fields marked CI are filled by the catalog's CI jobs and are
// empty until those exist. Update says whether an installed app has a
// newer entry, and what kind of update it is.
//
// The contract is section 2 of docs/specs/2026-12-08-hatchyard-catalog.md.
package catalog

import (
	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Kind is what an entry is.
type Kind string

// Entry kinds.
const (
	KindApp      Kind = "app"      // one program, from a recipe
	KindTemplate Kind = "template" // a proven stack, from a template
	KindTool     Kind = "tool"     // a platform building block, from a bundle
)

// Trust is who checked an entry. The pages show Trust, never
// listing.verified directly.
type Trust string

// Trust levels.
const (
	// TrustVerified: shipped in the Hatchyard binary, asks for the badge
	// and passes the verified rules (Ruling C2).
	TrustVerified Trust = "verified"
	// TrustCommunity: reviewed, but without the badge: shipped and not
	// verified (Uptime Kuma, not yet run on a test stack), or from the signed
	// index.
	TrustCommunity Trust = "community"
	// TrustPrivate: a team's own draft, checked only by the importer.
	TrustPrivate Trust = "private"
)

// Origin is where an entry came from.
type Origin string

// Origins.
const (
	OriginShipped Origin = "shipped" // the Hatchyard binary
	OriginIndex   Origin = "index"   // the signed Community index
	OriginTeam    Origin = "team"    // the team's own stack
)

// Entry is one item of the marketplace: exactly the fields of section 2 of
// the catalog spec. Treat it as read-only: Listing is shared with the
// manifest it came from.
type Entry struct {
	// Identity and words (2.1).
	Kind  Kind   `json:"kind"`
	Name  string `json:"name"`
	Title string `json:"title"`
	// Summary says what the entry is, in one or two sentences.
	Summary string `json:"summary"`
	// Headline is a plain outcome phrase, such as "Your own photo
	// library"; cards fall back to Title when it is empty.
	Headline string `json:"headline,omitempty"`
	// SearchTerms are up to three names people may search for. Search
	// matches them; no page ever shows them (no other company's brand names
	// appear in the console).
	SearchTerms []string `json:"search_terms,omitempty"`
	UseWhen     string   `json:"use_when,omitempty"`
	// Category is one of listing.Categories, or "platform" for a tool.
	Category string   `json:"category,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Homepage string   `json:"homepage,omitempty"`
	// License is the upstream licence: the listing's text when it has one,
	// otherwise the manifest's SPDX id.
	License string `json:"license,omitempty"`

	// Listing is the manifest's listing: block (2.2): icon, screenshots,
	// publisher, links and the last scan. nil when it has none.
	Listing *listing.Listing `json:"listing,omitempty"`

	// Trust and origin (2.3).
	Trust  Trust  `json:"trust"`
	Origin Origin `json:"origin"`
	// Revoked is set when the index revokes this revision (section 3.6);
	// nil for every shipped entry.
	Revoked *Revoked `json:"revoked,omitempty"`

	// Version and checks (2.4).
	Version  string `json:"version"`
	Revision int    `json:"revision"`
	// SHA256 is the hex SHA-256 of the entry's manifest. For an app it is
	// recipes.Digest, which covers the recipes it requires too: the value
	// the gateway records as RecipeSHA256.
	SHA256 string `json:"sha256"`
	// Images is every image the entry runs, its dependencies' included;
	// empty for a pure build.
	Images []Image `json:"images"`
	// Released is the date this version and revision was published, and
	// Added the date the entry first appeared (YYYY-MM-DD). CI fills both:
	// for a shipped entry, the Hatchyard release that carried it. Empty
	// until then.
	Released string `json:"released,omitempty"`
	Added    string `json:"added,omitempty"`
	// SecurityFix is true when this revision fixes a CRITICAL or HIGH
	// finding the previous revision's scan had. CI fills it; false until
	// then.
	SecurityFix bool `json:"security_fix"`
	// Upstream is the newest upstream release the update bot saw. CI
	// fills it; nil until then.
	Upstream *Upstream `json:"upstream,omitempty"`
	// Scan is the worst of the scans of Images; nil when any image has not
	// been scanned yet, or there are none.
	Scan *listing.Scan `json:"scan,omitempty"`
	// Smoke is the last smoke install. CI fills it; nil until then.
	Smoke *Smoke `json:"smoke,omitempty"`
	// UpgradeNotes is what to do before upgrading to this revision, from
	// the manifest's upgrade.notes.
	UpgradeNotes string `json:"upgrade_notes,omitempty"`
	// Withdrawn are older revisions of this entry that must not run any
	// more (section 2.8), from the withdrawn.yaml next to the manifest:
	// each with the date, the reason and what people running it must do.
	// Every one is older than Version and Revision. Apps and tools only.
	Withdrawn []Withdrawal `json:"withdrawn,omitempty"`

	// What it installs and needs (2.5).
	Components []Component `json:"components"`
	// NeedsPlatform are the platform tools a template runs on, as the
	// template names them; empty for apps and tools.
	NeedsPlatform []string     `json:"needs_platform,omitempty"`
	Credentials   []Credential `json:"credentials"`
	AITools       AITools      `json:"ai_tools"`
	Resources     Resources    `json:"resources"`
	Facts         Facts        `json:"facts"`
}

// Withdrawal marks one older revision of an entry as withdrawn (section
// 2.8): {version, revision, date, reason, action}.
type Withdrawal = recipes.Withdrawal

// Revoked is a revocation from the index.
type Revoked struct {
	Date   string `json:"date"`
	Reason string `json:"reason"`
	// Action is "warn" (leaves the marketplace) or "stop" (and the agent
	// refuses new installs and upgrades to it).
	Action string `json:"action"`
}

// Image is one image an entry runs.
type Image struct {
	Ref    string `json:"ref"`    // such as docker.io/library/postgres:17.12
	Digest string `json:"digest"` // sha256:<64 hex>
}

// Upstream is the newest upstream release the update bot saw.
type Upstream struct {
	Latest  string `json:"latest"`
	Checked string `json:"checked"` // YYYY-MM-DD
}

// Smoke is one smoke install in CI.
type Smoke struct {
	Date       string `json:"date"`
	Passed     bool   `json:"passed"`
	K3s        string `json:"k3s"`
	Seconds    int    `json:"seconds"`
	PeakMemory string `json:"peak_memory"`
}

// Component is one part installing an entry creates: the app itself first
// for an app, then its own copy of each recipe it requires; for a
// template, its starter repository, then each component.
type Component struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	// Role is "app", "repository", "platform tool", the recipe's category
	// (such as "database"), or "dependency".
	Role string `json:"role"`
	Note string `json:"note,omitempty"`
	// Recipe is the recipe the part runs from; empty for a part that is
	// not a recipe (a repository, a built app, a platform tool).
	Recipe string `json:"recipe,omitempty"`
}

// Credential is a credential type an entry asks for.
type Credential struct {
	Type     string `json:"type"`
	Required bool   `json:"required"`
}

// AITools is what installing an entry gives the team's AI through the
// gateway.
type AITools struct {
	// Groups are the gateway tool groups, such as gitea or apps.
	Groups []string `json:"groups"`
	// Count is the number of tools in Groups; Read are those the read
	// right opens, Write the rest.
	Count int `json:"count"`
	Read  int `json:"read"`
	Write int `json:"write"`
	// FromAppAPI is true for an app whose own OpenAPI document becomes
	// tools when it is installed: those are not known before then.
	FromAppAPI bool `json:"from_app_api"`
}

// Resources is what an entry uses at its smallest size, summed over its
// parts. Size is one of recipes.SizeNames, the names the install form
// offers: the smallest that covers every part (a template or a dependency
// may fix a part's size). Quantities are Kubernetes quantities; an empty
// one is none. A platform tool's resources are set by its chart and are
// not computed: all empty.
type Resources struct {
	Size    string `json:"size,omitempty"`
	CPU     string `json:"cpu,omitempty"`
	Memory  string `json:"memory,omitempty"`
	Storage string `json:"storage,omitempty"`
}

// Facts are plain facts the pages show about an entry, over all its parts.
type Facts struct {
	RunsAsRoot       bool `json:"runs_as_root"`
	BuildsFromSource bool `json:"builds_from_source"`
	// KeepsData: some part has a volume (an app) or data worth a backup
	// (a tool).
	KeepsData bool `json:"keeps_data"`
	// PublicWeb: some part answers on a public address.
	PublicWeb bool `json:"public_web"`
}
