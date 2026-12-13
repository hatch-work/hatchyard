package templates

// An install that brings the team's own repository (templates.install's
// source_repo and source_ref, for a template whose source says own_repo):
// the repository is copied into the yard organisation where the starter
// would have gone, and gets only the build and deploy files it lacks. A
// file the repository already has is never overwritten.

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
)

// The install inputs that name the team's own repository. They are not
// template inputs: they choose where the code comes from, not a value the
// running site reads.
const (
	SourceRepoInput = "source_repo"
	SourceRefInput  = "source_ref"
	// MaxSourceRepo caps the repository's address.
	MaxSourceRepo = 512
)

// ImportBranch is the branch an imported repository is built and deployed
// from, as a starter repository's: pushes to it build, and ArgoCD follows
// it.
const ImportBranch = "main"

// CopyingMarker is in the description of a repository still being copied
// for an install, until main is its default branch: the build queue gives
// such a repository no first build of its own.
const CopyingMarker = "hatchyard-copying"

// importBuildFiles are the starter's build files an imported repository
// gets when it has no Dockerfile of its own; with one, it gets neither.
var importBuildFiles = []string{"Dockerfile", ".dockerignore"}

var (
	// repoPathRe is a repository's path on its host: one or more plain
	// segments, such as /example/site or /example/site.git.
	repoPathRe = regexp.MustCompile(`^(/[A-Za-z0-9_][A-Za-z0-9._-]*)+/?$`)
	// refNameRe is a branch name: letters, digits, dots, dashes,
	// underscores and slashes, starting with a letter or digit.
	refNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)
)

// CheckSourceRepo checks the address of a repository to copy: https to a
// public host name, with no user name, password, port, query or fragment,
// and a plain path. Whether the name resolves to a public address is
// checked again where it is copied (the gateway's repo_migrate guard).
// Its errors never quote the address.
func CheckSourceRepo(s string) error {
	if s == "" {
		return errors.New("source_repo is empty: give the https address of a public Git repository, such as https://github.com/example/site")
	}
	if len(s) > MaxSourceRepo {
		return fmt.Errorf("source_repo is longer than %d characters", MaxSourceRepo)
	}
	if u, err := url.Parse(s); strings.Contains(s, "@") || err == nil && u.User != nil {
		return errors.New("source_repo must not hold a user name, password or token: only public repositories can be copied for now")
	}
	if strings.ContainsAny(s, " \t\r\n\x00\\%") {
		return errors.New("source_repo holds characters an address may not")
	}
	if err := checkGitURL(s); err != nil {
		return errors.New("source_repo " + err.Error())
	}
	u, _ := url.Parse(s)
	p := u.EscapedPath()
	if !repoPathRe.MatchString(p) || strings.Contains(p, "..") || strings.Count(strings.Trim(p, "/"), "/") < 1 {
		return errors.New("source_repo must be the address of a repository, such as https://github.com/example/site")
	}
	return nil
}

// CheckSourceRef checks a branch name to copy from.
func CheckSourceRef(s string) error {
	if !refNameRe.MatchString(s) || strings.Contains(s, "..") || strings.Contains(s, "//") ||
		strings.HasSuffix(s, "/") || strings.HasSuffix(s, ".") || strings.HasSuffix(s, ".lock") || strings.Contains(s, "/.") {
		return errors.New("source_ref must be the name of a branch, such as main: letters, digits, dots, dashes, underscores and slashes, at most 100 characters")
	}
	return nil
}

// TakesOwnRepo reports whether an install of t may bring the team's own
// repository (source_repo).
func (t *Template) TakesOwnRepo() bool {
	return !t.AppStack() && t.Source != nil && t.Source.OwnRepo && t.Source.Starter != ""
}

// checkSourceInputs refuses a source_repo or source_ref the template does
// not take, or that is not well formed.
func (t *Template) checkSourceInputs(repo, ref string) error {
	if repo == "" && ref == "" {
		return nil
	}
	if !t.TakesOwnRepo() {
		return fmt.Errorf("%s cannot use a repository of your own: it has no source_repo input", t.Name)
	}
	if repo == "" {
		return errors.New("source_ref goes with source_repo: give the repository's address too")
	}
	if err := CheckSourceRepo(repo); err != nil {
		return err
	}
	if ref != "" {
		return CheckSourceRef(ref)
	}
	return nil
}

// ImportFiles are the files an imported repository gets in its one
// commit: the files Hatchyard writes (rs.Files: deploy/ and the pipeline)
// and, when the repository has no Dockerfile of its own, the starter's
// Dockerfile and .dockerignore. A path the repository has already (has
// reports it) is left out, so nothing of the team's is overwritten. In
// path order; empty when the repository has every file.
func ImportFiles(fsys fs.FS, template string, rs *RepoStep, has func(path string) (bool, error)) ([]StarterFile, error) {
	if rs == nil || rs.Import == "" || rs.Starter == "" {
		return nil, errors.New("this install does not copy a repository; this is a bug in hatchyard")
	}
	want := map[string][]byte{}
	for p, c := range rs.Files {
		want[p] = []byte(c)
	}
	own, err := has("Dockerfile")
	if err != nil {
		return nil, err
	}
	if !own {
		for _, name := range importBuildFiles {
			data, err := fs.ReadFile(fsys, path.Join(template, rs.Starter, name))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("the template's build files could not be read: %v", err)
			}
			want[name] = data
		}
	}
	out := make([]StarterFile, 0, len(want))
	for p, d := range want {
		there, err := has(p)
		if err != nil {
			return nil, err
		}
		if !there {
			out = append(out, StarterFile{Path: p, Data: d})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
