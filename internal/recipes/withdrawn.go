package recipes

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Withdrawn revisions (section 2.8 of docs/specs/2026-12-08-hatchyard-catalog.md).
//
// A shipped revision of a recipe or bundle that must not be run any more,
// such as one whose upstream release was compromised, is marked in
// withdrawn.yaml next to its manifest:
//
//	withdrawn:
//	  - version: 2.5.12
//	    revision: 1
//	    date: 2026-12-08
//	    reason: The upstream release was compromised.
//	    action: Upgrade now, then rotate the keys this app could read.
//
// The marks live outside the manifest on purpose. An app's recorded
// SHA-256 (Digest) covers its recipe.yaml and those of the recipes it
// requires, and a bundle's covers its hatchyard.yaml: a mark written into
// a manifest would change the digest of a revision people run, and of
// every recipe that requires it, without a new revision, and their
// installs would look tampered with. withdrawn.yaml changes no digest. It
// ships in the Hatchyard binary, like the manifests, so it is covered by
// the signed release.

// WithdrawnFile is the file, next to a recipe.yaml or a bundle's
// hatchyard.yaml, that marks withdrawn revisions.
const WithdrawnFile = "withdrawn.yaml"

// RuleWithdrawn is the rule a broken withdrawn.yaml breaks.
const RuleWithdrawn = "withdrawn"

// Limits on withdrawn.yaml.
const (
	maxWithdrawnFile  = 64 << 10
	maxWithdrawals    = 50
	maxWithdrawnText  = 300
	maxWithdrawnVersn = 64
)

var withdrawnDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// Withdrawal marks one shipped revision as withdrawn.
type Withdrawal struct {
	Version  string `yaml:"version" json:"version"`
	Revision int    `yaml:"revision" json:"revision"`
	// Date is when it was withdrawn, YYYY-MM-DD.
	Date string `yaml:"date" json:"date"`
	// Reason says, in plain words, why the revision must not run, such as
	// "the upstream release was compromised".
	Reason string `yaml:"reason" json:"reason"`
	// Action says what people running it must do besides upgrading, such
	// as "rotate the keys this app could read".
	Action string `yaml:"action" json:"action"`
}

// ParseWithdrawn reads withdrawn.yaml (file names it in messages). version
// and revision are the manifest's own: every mark must name an older
// revision, so an install on a withdrawn revision always has a newer one
// to move to, and nothing new is installed from a withdrawn one.
func ParseWithdrawn(file string, data []byte, version string, revision int) ([]Withdrawal, Violations) {
	bad := func(line int, format string, args ...any) Violations {
		return Violations{{File: file, Line: line, Rule: RuleWithdrawn, Msg: fmt.Sprintf(format, args...)}}
	}
	if len(data) > maxWithdrawnFile {
		return nil, bad(1, "the file is larger than %d bytes", maxWithdrawnFile)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, bad(1, "not valid YAML: %s", strings.TrimPrefix(err.Error(), "yaml: "))
	}
	var top struct {
		Withdrawn []Withdrawal `yaml:"withdrawn"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&top); err != nil && !errors.Is(err, io.EOF) {
		return nil, bad(1, "%s; the file holds one list, withdrawn:, of {version, revision, date, reason, action}", strings.TrimPrefix(err.Error(), "yaml: "))
	}
	lines := withdrawnLines(&doc)
	if len(top.Withdrawn) > maxWithdrawals {
		return nil, bad(1, "%d marks; at most %d", len(top.Withdrawn), maxWithdrawals)
	}
	var vs Violations
	for i, w := range top.Withdrawn {
		line := 1
		if i < len(lines) {
			line = lines[i]
		}
		add := func(format string, args ...any) { vs = append(vs, bad(line, format, args...)...) }
		switch {
		case w.Version == "":
			add("version is required: the version of the withdrawn revision")
		case len(w.Version) > maxWithdrawnVersn || strings.ContainsAny(w.Version, " \t\r\n"):
			add("version %q must be one short word, such as 2.5.12", w.Version)
		}
		if w.Revision < 1 {
			add("revision is required: the withdrawn revision, 1 or more")
		}
		if !withdrawnDateRe.MatchString(w.Date) {
			add("date %q must be YYYY-MM-DD: the day the revision was withdrawn", w.Date)
		}
		checkText := func(field, value, example string) {
			switch {
			case strings.TrimSpace(value) == "":
				add("%s is required: %s", field, example)
			case !utf8.ValidString(value) || utf8.RuneCountInString(value) > maxWithdrawnText:
				add("%s must be plain text of at most %d characters", field, maxWithdrawnText)
			case strings.ContainsAny(value, "<>"):
				add("%s must be plain words, without < or >", field)
			}
		}
		checkText("reason", w.Reason, `why it must not run, in plain words, such as "The upstream release was compromised."`)
		checkText("action", w.Action, `what people running it must do, such as "Upgrade now, then rotate the keys this app could read."`)
		if w.Version == "" || w.Revision < 1 {
			continue
		}
		if FindWithdrawal(top.Withdrawn[:i], w.Version, w.Revision) != nil {
			add("version %s revision %d is listed twice", w.Version, w.Revision)
		}
		if CompareRevision(w.Version, w.Revision, version, revision) >= 0 {
			add("version %s revision %d is not older than the version %s revision %d this file sits next to. Only an older revision can be withdrawn: ship a new revision that fixes it first, so the people on the bad one have something to move to", w.Version, w.Revision, version, revision)
		}
	}
	if len(vs) > 0 {
		return nil, vs
	}
	return top.Withdrawn, nil
}

// ReadWithdrawn reads dir/withdrawn.yaml from fsys; none is no marks. The
// error is Violations when the file breaks a rule.
func ReadWithdrawn(fsys fs.FS, dir, version string, revision int) ([]Withdrawal, error) {
	file := path.Join(dir, WithdrawnFile)
	data, err := fs.ReadFile(fsys, file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", file, err)
	}
	ws, vs := ParseWithdrawn(file, data, version, revision)
	if len(vs) > 0 {
		return nil, vs
	}
	return ws, nil
}

// FindWithdrawal is the mark in ws for version at revision, or nil. The
// versions are compared as the catalog orders them, so 1.2 is 1.2.0.
func FindWithdrawal(ws []Withdrawal, version string, revision int) *Withdrawal {
	for i := range ws {
		if CompareRevision(ws[i].Version, ws[i].Revision, version, revision) == 0 {
			w := ws[i]
			return &w
		}
	}
	return nil
}

// withdrawnLines is the line of each item of the withdrawn: list.
func withdrawnLines(doc *yaml.Node) []int {
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	m := doc.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == "withdrawn" && m.Content[i+1].Kind == yaml.SequenceNode {
			var out []int
			for _, it := range m.Content[i+1].Content {
				out = append(out, it.Line)
			}
			return out
		}
	}
	return nil
}
