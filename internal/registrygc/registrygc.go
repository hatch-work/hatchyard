// Package registrygc keeps the in-cluster registry (bundles/registry) from
// growing forever: it lists the images the registry holds and deletes the
// manifests nothing needs any more. What is needed is the gateway's to say
// (gateway/imagegc.go); this package lists, plans and deletes.
//
// Only manifests are deleted, through the registry's own API, while the
// registry keeps serving. The layers they leave unreferenced stay on disk
// until distribution's garbage-collect sweeps them; that sweep must not run
// while anything pushes (it would delete the layers of a push in flight),
// so it is not run here (see bundles/registry/README.md, "Disk").
package registrygc

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// The cleanup's rules, in one place.
const (
	// KeepReleases is how many of the newest released versions of each
	// app's component are kept; the newest is the live one and the one
	// before it is what a rollback puts back.
	KeepReleases = 5
	// Grace is how long an image is kept after the gateway first saw it
	// in the registry, whatever else holds: builds in flight, and images
	// whose change is not written yet, are never touched.
	Grace = 7 * 24 * time.Hour
	// Every is how often the cleanup runs.
	Every = 24 * time.Hour
	// FailuresBeforeProblem is how many cleanups in a row must fail before
	// the operators' Health page shows a problem.
	FailuresBeforeProblem = 3
)

// Host is the name every image in the registry is named with.
const Host = templates.RegistryHost

// Manifest is one image in the registry: a manifest of a repository, by
// digest, with the tags that point to it and when the gateway first saw it.
type Manifest struct {
	Repository string
	Digest     string
	Tags       []string
	FirstSeen  time.Time
	// Created is the image's own creation time (its config's created);
	// zero when it could not be read.
	Created time.Time
}

// Key is the manifest's repository@digest.
func (m Manifest) Key() string { return m.Repository + "@" + m.Digest }

// Keep is what must stay.
type Keep struct {
	// Digests are repository@digest pairs.
	Digests map[string]bool
	// Tags are repository:tag pairs.
	Tags map[string]bool
	// Commits are commits by repository family: the repository <org>/<repo>
	// and its components' <org>/<repo>--c-<component>. Any manifest of the
	// family tagged with one of them stays.
	Commits map[string][]string
	// Repositories are kept whole: a build of theirs is in flight.
	Repositories map[string]bool
	// Released are the repositories some release recorded: the release
	// rules cover them. Every other repository keeps its KeepReleases
	// newest manifests, as nothing says which of them ran.
	Released map[string]bool
	// Newest are repository families whose newest image in each
	// repository stays: an open change of their app may deploy it (a
	// template install waiting for approval names no image yet).
	Newest map[string]bool
}

// NewKeep is an empty Keep.
func NewKeep() *Keep {
	return &Keep{Digests: map[string]bool{}, Tags: map[string]bool{}, Commits: map[string][]string{},
		Repositories: map[string]bool{}, Released: map[string]bool{}, Newest: map[string]bool{}}
}

// AddImage keeps the image named by ref: host/repository@digest or
// host/repository:tag (a tag and a digest together keep both). Images of
// other registries are not this registry's and are ignored; it reports
// whether ref was one of this registry's.
func (k *Keep) AddImage(ref string) bool {
	repo, tag, digest, ok := ParseImage(ref)
	if !ok {
		return false
	}
	if digest != "" {
		k.Digests[repo+"@"+digest] = true
	}
	if tag != "" {
		k.Tags[repo+":"+tag] = true
	}
	return true
}

// AddCommit keeps every manifest of family tagged with commit.
func (k *Keep) AddCommit(family, commit string) {
	if family == "" || commit == "" {
		return
	}
	if !slices.Contains(k.Commits[family], commit) {
		k.Commits[family] = append(k.Commits[family], commit)
	}
}

// ParseImage splits a reference to an image of this registry into its
// repository, tag and digest. ok is false for another registry's image.
func ParseImage(ref string) (repo, tag, digest string, ok bool) {
	rest, found := strings.CutPrefix(ref, Host+"/")
	if !found {
		return "", "", "", false
	}
	named := strings.Contains(rest, "@") // by digest, even a bad one
	if i := strings.Index(rest, "@"); i >= 0 {
		rest, digest = rest[:i], rest[i+1:]
		if !DigestOK(digest) {
			digest = ""
		}
	}
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		rest, tag = rest[:i], rest[i+1:]
	}
	if tag == "" && !named {
		tag = "latest" // what a bare name pulls
	}
	if rest == "" {
		return "", "", "", false
	}
	return rest, tag, digest, true
}

// Repository is the repository of an image name of this registry (with or
// without a tag or digest), or "".
func Repository(image string) string {
	repo, _, _, _ := ParseImage(image)
	return repo
}

// InFamily reports whether repo is family's repository or one of its
// components'.
func InFamily(repo, family string) bool {
	return repo == family || strings.HasPrefix(repo, family+"--c-")
}

// DigestOK reports whether d is a sha256 digest.
func DigestOK(d string) bool {
	h, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(h) != 64 {
		return false
	}
	for _, c := range h {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Rules is how Plan decides.
type Rules struct {
	Keep *Keep
	Now  time.Time
	// Grace keeps manifests first seen less than Grace ago.
	Grace time.Duration
	// Purge is the removal of an app with its data, at PurgeAt: the
	// newest manifests of unreleased repositories keep nothing, and the
	// grace period keeps only manifests first seen at or after PurgeAt (a
	// build that may still be on its way); the rest of Keep holds.
	Purge   bool
	PurgeAt time.Time
}

// kept reports whether k keeps m.
func (k *Keep) kept(m Manifest) bool {
	if k.Repositories[m.Repository] || k.Digests[m.Key()] {
		return true
	}
	for _, t := range m.Tags {
		if k.Tags[m.Repository+":"+t] {
			return true
		}
	}
	for family, commits := range k.Commits {
		if !InFamily(m.Repository, family) {
			continue
		}
		for _, t := range m.Tags {
			if slices.Contains(commits, t) {
				return true
			}
		}
	}
	return false
}

// newest marks the n newest manifests of ms (one repository) in out, by
// their creation time, then when first seen; manifests tied with the n-th
// are marked too. When any creation time is unknown, nothing says which
// are newest, so all of them are marked.
func newest(ms []Manifest, n int, out map[string]bool) {
	for _, m := range ms {
		if m.Created.IsZero() {
			for _, m := range ms {
				out[m.Key()] = true
			}
			return
		}
	}
	ms = slices.Clone(ms)
	slices.SortFunc(ms, func(a, b Manifest) int {
		return cmp.Or(b.Created.Compare(a.Created), b.FirstSeen.Compare(a.FirstSeen), strings.Compare(a.Digest, b.Digest))
	})
	for i, m := range ms {
		// Past the n newest, only a tie with the last of them stays: the
		// order between images made and first seen at the same time
		// says nothing (a build tool may write its base image's time).
		if i >= n && !(m.Created.Equal(ms[n-1].Created) && m.FirstSeen.Equal(ms[n-1].FirstSeen)) {
			break
		}
		out[m.Key()] = true
	}
}

// Plan says which manifests to delete: those the rules do not keep. It
// never deletes a manifest whose digest is not a sha256 digest.
func Plan(all []Manifest, r Rules) (del []Manifest) {
	keep := r.Keep
	if keep == nil {
		keep = NewKeep()
	}
	byRepo := map[string][]Manifest{}
	for _, m := range all {
		byRepo[m.Repository] = append(byRepo[m.Repository], m)
	}
	top := map[string]bool{} // keys kept as the newest of their repository
	for repo, ms := range byRepo {
		for family := range keep.Newest {
			if InFamily(repo, family) {
				newest(ms, 1, top)
				break
			}
		}
		if !r.Purge && !keep.Released[repo] {
			newest(ms, KeepReleases, top)
		}
	}
	for _, m := range all {
		young := m.FirstSeen.IsZero() || r.Now.Sub(m.FirstSeen) < r.Grace
		if r.Purge && !m.FirstSeen.IsZero() && m.FirstSeen.Before(r.PurgeAt) {
			young = false // there before the app was removed: it goes with it
		}
		switch {
		case !DigestOK(m.Digest), keep.kept(m), top[m.Key()], young:
		default:
			del = append(del, m)
		}
	}
	return del
}

// Both is the manifests of a that are also in b, by key: what two plans
// made over different looks at the records agree to delete.
func Both(a, b []Manifest) []Manifest {
	in := map[string]bool{}
	for _, m := range b {
		in[m.Key()] = true
	}
	var out []Manifest
	for _, m := range a {
		if in[m.Key()] {
			out = append(out, m)
		}
	}
	return out
}
