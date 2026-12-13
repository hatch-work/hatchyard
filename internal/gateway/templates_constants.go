package gateway

// The timings, markers and messages of a template install's repository
// (a starter, a copy of the team's repository, or an upload of its
// files), in one place.

import "time"

const (
	// importCopyWait is the longest one copy may run.
	importCopyWait = 15 * time.Minute
	// importBuildWait is how long the first build of a brought
	// repository's main is waited for before the run starts it.
	importBuildWait = 30 * time.Second
)

const (
	// repoMarkerPrefix begins the mark in the description of a repository
	// an install made (repoMarker).
	repoMarkerPrefix = "hatchyard-install:"
	// deployedSHAAnnotation is the ArgoCD application's annotation with the
	// commit it runs.
	deployedSHAAnnotation = "hatchyard.dev/deployed-sha"
	// argoSourceRepoAnnotation marks an ArgoCD application as a Gitea
	// repository's (argocd.AnnotationSourceRepo; that package imports this
	// one).
	argoSourceRepoAnnotation = "hatchyard.dev/source-repo"
)

// The commit messages of an install's repository, and of an upload.
const (
	// starterMessage begins the starter commit, then the template's name.
	starterMessage = "Starter code from the "
	// importMessagePrefix begins the commit that adds a brought
	// repository's build files, then the template's name.
	importMessagePrefix = "Build files from the "
	// uploadedBy begins an upload's commit message, then who uploaded.
	uploadedBy = "Uploaded by "
	// uploadedFromConsoleBy begins a console upload's commit message, then
	// the member.
	uploadedFromConsoleBy = "Uploaded from the console by "
	// maxUploadMember caps the console member's name in a commit message.
	maxUploadMember = 100
)

// uploadSlots is how many uploads the gateway commits at once: each
// holds up to the upload's total cap in memory, more while it is encoded
// for Gitea.
const uploadSlots = 2
