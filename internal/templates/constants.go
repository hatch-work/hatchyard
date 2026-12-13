package templates

// The names, limits and markers of an install's repository, in one place:
// a starter, a copy of the team's own repository (source_repo) or an
// upload of the team's files.

import (
	"slices"
	"strings"
)

// SiteBranch is the branch a website's repository is built and deployed
// from, whatever its code came from: pushes to it build, and ArgoCD
// follows it.
const SiteBranch = "main"

// ImportBranch is the branch an imported repository is built and deployed
// from: SiteBranch.
const ImportBranch = SiteBranch

// The install inputs that name the team's own repository. They are not
// template inputs: they choose where the code comes from, not a value the
// running site reads.
const (
	SourceRepoInput = "source_repo"
	SourceRefInput  = "source_ref"
	// MaxSourceRepo caps the repository's address.
	MaxSourceRepo = 512
)

// CopyingMarker is in the description of a repository still being copied
// or uploaded for an install, until its build files are in and main is its
// default branch: the build queue gives such a repository no first build
// of its own.
const CopyingMarker = "hatchyard-copying"

// BuildFiles are the starter's build files a repository the team brought
// (copied or uploaded) gets when it has no Dockerfile of its own; with
// one, it gets neither. DockerfileName is the one that decides.
var BuildFiles = []string{DockerfileName, ".dockerignore"}

// DockerfileName is the file that says how a repository is built.
const DockerfileName = "Dockerfile"

// HatchyardFolders are the folders Hatchyard writes into a site's
// repository and owns: its deploy files and its pipeline. An upload that
// replaces the site's files keeps them.
var HatchyardFolders = []string{"deploy/", ".hatchyard/"}

// KeptOnUpload reports whether the file at p stays when an upload
// replaces a site's files and does not hold p: Hatchyard's own folders
// always, and the build files (BuildFiles) when the upload has no
// Dockerfile of its own (ownDockerfile false).
func KeptOnUpload(p string, ownDockerfile bool) bool {
	for _, dir := range HatchyardFolders {
		if strings.HasPrefix(p, dir) {
			return true
		}
	}
	return !ownDockerfile && slices.Contains(BuildFiles, p)
}
