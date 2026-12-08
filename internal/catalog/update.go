package catalog

import (
	"errors"
	"strings"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// UpdateKind is how big an update is.
type UpdateKind string

// Update kinds, smallest first.
const (
	// UpdateRevision: the same upstream version, a fix to the entry.
	UpdateRevision UpdateKind = "revision"
	UpdatePatch    UpdateKind = "patch"
	UpdateMinor    UpdateKind = "minor"
	// UpdateMajor is also what an update between versions that are not
	// dotted numbers counts as, since nothing tells how big it is.
	UpdateMajor UpdateKind = "major"
)

// Update is a newer entry for an installed app (section 2.7). It only
// says what is there: upgrading is the stack's own upgrade, with its
// snapshot first.
type Update struct {
	ToVersion  string     `json:"to_version"`
	ToRevision int        `json:"to_revision"`
	Kind       UpdateKind `json:"kind"`
	// Security is the newer entry's SecurityFix.
	Security bool `json:"security"`
	// Notes is the newer entry's upgrade notes.
	Notes string        `json:"notes,omitempty"`
	Scan  *listing.Scan `json:"scan,omitempty"`
	// Withdrawn is set when the installed revision is withdrawn (section
	// 2.8): its reason and what to do. The page shows it as a warning
	// before anything else, and this update is the way off it.
	Withdrawn *Withdrawal `json:"withdrawn,omitempty"`
}

// WithdrawnAt is the mark withdrawing version at revision of this entry,
// or nil. Versions compare as the catalog orders them, so 1.2 is 1.2.0.
// The mark says nothing about the installed contents: Update still
// refuses the same version and revision with another SHA-256.
func (e *Entry) WithdrawnAt(version string, revision int) *Withdrawal {
	return recipes.FindWithdrawal(e.Withdrawn, version, revision)
}

// ReadFirst reports whether the page should say "read before you
// upgrade": a major update, or one with upgrade notes.
func (u *Update) ReadFirst() bool { return u.Kind == UpdateMajor || u.Notes != "" }

// ErrTampered is Update's answer when the installed app has the entry's
// version and revision but not its contents. That is never an update: the
// catalog or the install was changed, and nothing is offered.
var ErrTampered = errors.New("the installed app has the same version and revision as the catalog's, but different contents: the catalog or the install was changed. Nothing is offered; check where this Hatchyard and the stack got them")

// Update compares an installed app's version, revision and SHA-256 (as the
// gateway records them) with e, the newest entry of the same kind, name
// and origin (see Newest). It returns the update when e is newer, nil when
// the app is up to date, newer, or e is revoked, and ErrTampered when the
// version and revision match but the SHA-256 does not. An empty installed
// SHA-256 (an app recorded before it was kept) skips that check. When the
// installed revision is withdrawn, the update carries the mark.
func (e *Entry) Update(version string, revision int, sha256 string) (*Update, error) {
	if e.Revoked != nil {
		return nil, nil
	}
	newer, kind := compare(e.Version, e.Revision, version, revision)
	switch {
	case newer < 0:
		return nil, nil
	case newer == 0:
		if sha256 != "" && e.SHA256 != "" && !strings.EqualFold(sha256, e.SHA256) {
			return nil, ErrTampered
		}
		return nil, nil
	}
	return &Update{ToVersion: e.Version, ToRevision: e.Revision, Kind: kind, Security: e.SecurityFix, Notes: e.UpgradeNotes, Scan: e.Scan,
		Withdrawn: e.WithdrawnAt(version, revision)}, nil
}

// Newest is the newest entry in entries with the given kind, name and
// origin that is not revoked, or nil. Newest means the higher version,
// compared as up to three dotted numbers, then the higher revision. When
// versions are not numbers and differ, the later entry in entries wins:
// list them in the order they were published.
func Newest(entries []Entry, kind Kind, name string, origin Origin) *Entry {
	var best *Entry
	for i := range entries {
		e := &entries[i]
		if e.Kind != kind || e.Name != name || e.Origin != origin || e.Revoked != nil {
			continue
		}
		if best == nil {
			best = e
			continue
		}
		if c, _ := compare(e.Version, e.Revision, best.Version, best.Revision); c >= 0 {
			best = e
		}
	}
	return best
}

// compare is 1 when version a at revision ra is newer than b at rb, 0
// when they are the same, -1 when older, with the kind of change from b to
// a. Versions that are not both dotted numbers are the same only when
// they are equal; otherwise a counts as newer, by a major step.
// The order is recipes.CompareRevision, which the gateway's upgrade uses
// too.
func compare(a string, ra int, b string, rb int) (int, UpdateKind) {
	c := recipes.CompareRevision(a, ra, b, rb)
	if c == 0 {
		return 0, ""
	}
	va, okA := recipes.ParseVersion(a)
	vb, okB := recipes.ParseVersion(b)
	switch {
	case !okA || !okB:
		if a != b {
			return c, UpdateMajor
		}
		return c, UpdateRevision
	case va[0] != vb[0]:
		return c, UpdateMajor
	case va[1] != vb[1]:
		return c, UpdateMinor
	case va[2] != vb[2]:
		return c, UpdatePatch
	}
	return c, UpdateRevision
}
