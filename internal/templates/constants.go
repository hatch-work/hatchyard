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
// one, it gets none of them. DockerfileName is the one that decides. A
// starter has those it needs (StarterBuildFiles skips the others).
var BuildFiles = []string{DockerfileName, ".dockerignore", SiteBuildScript}

// DockerfileName is the file that says how a repository is built.
const DockerfileName = "Dockerfile"

// IsDockerfile reports whether p is the repository's own Dockerfile, in
// any case: a team's dockerfile is theirs, and the template's is not
// added next to it.
func IsDockerfile(p string) bool { return strings.EqualFold(p, DockerfileName) }

// HatchyardFolders are the folders Hatchyard writes into a site's
// repository and owns: its deploy files and its pipeline. An upload that
// replaces the site's files keeps them.
var HatchyardFolders = []string{DeployFolder, ".hatchyard/"}

// DeployFolder holds a site's deploy files, which ArgoCD applies.
const DeployFolder = "deploy/"

// InHatchyardFolder reports whether p is in one of HatchyardFolders.
func InHatchyardFolder(p string) bool {
	return slices.ContainsFunc(HatchyardFolders, func(dir string) bool { return strings.HasPrefix(p, dir) })
}

// KeptOnUpload reports whether the file at p stays when an upload
// replaces a site's files and does not hold p: only what is in
// Hatchyard's own folders. The build files are not kept: an upload
// without a Dockerfile gets the template's again, in place of any earlier
// one.
func KeptOnUpload(p string) bool { return InHatchyardFolder(p) }
