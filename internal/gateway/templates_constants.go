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

// The author of a commit the gateway makes for someone (commitAuthor).
const (
	// maxCommitAuthor caps the local part of the author's address.
	maxCommitAuthor = 100
	// commitAuthorDefault is the local part when nothing of the name is
	// left.
	commitAuthorDefault = "ai"
	// commitAuthorDomain ends the author's address: never a real one.
	commitAuthorDomain = "@hatchyard.invalid"
)

// refFiles begins a brought repository's step ref once its code is in,
// then the commit the build files go on top of.
const refFiles = "files:"

const (
	// uploadSlots is how many uploads the gateway commits at once: each
	// holds up to the upload's total cap in memory, more while it is
	// encoded for Gitea.
	uploadSlots = 2
	// uploadSlotWait is how long an upload waits for a slot before it is
	// refused.
	uploadSlotWait = 5 * time.Second
	// uploadCommitWait is the longest Gitea may take to commit an upload:
	// up to the upload's total cap, base64 encoded.
	uploadCommitWait = 10 * time.Minute
	// uploadCheckWait bounds reading the branch back when Gitea's answer
	// to an upload's commit was lost.
	uploadCheckWait = 30 * time.Second
	// uploadIDTrailer names the trailer each upload commit's message ends
	// with: a random id of the call (uploadMarkerBytes), so reading the
	// branch back finds this call's commit and no other.
	uploadIDTrailer   = "Upload-Id"
	uploadMarkerBytes = 8
)

// The limits of upload sessions (sites_upload_sessions.go).
const (
	// uploadSessionsPerKey is the most sessions one key holds open;
	// uploadSessionsTotal the most the server does.
	uploadSessionsPerKey = 2
	uploadSessionsTotal  = 4
	// uploadSessionIdle is how long a session lives after its last part.
	uploadSessionIdle = 30 * time.Minute
	// uploadSessionMaxLife is the longest a session lives, parts or not.
	uploadSessionMaxLife = 2 * time.Hour
	// uploadPartBytes is what one part's files should hold as sent (base64
	// counted), so a part fits in one MCP message (MaxRequestBody) with
	// room for the rest of the call; below it, files go in one call.
	uploadPartBytes = 700 << 10
	// uploadIDBytes is the random bytes of an upload's id.
	uploadIDBytes = 16
)

// UploadStagingDirName is the folder, in the gateway's data folder, where
// upload sessions keep their files (Options.UploadStagingDir).
const UploadStagingDirName = "upload-staging"

// The limits of reading a repository's tree with gitea.get_tree: Gitea's
// largest page, and the most pages read.
const (
	treePageSize = 1000
	treeMaxPages = 20
)

// uploadTools are the tools an upload that replaces a site's files calls.
var uploadTools = []string{"gitea.repo_get", "gitea.get_tree", "gitea.repo_get_branch", "gitea.repo_get_single_commit", "gitea.repo_change_files"}

// publishTools are the tools sites.publish calls.
var publishTools = []string{"gitea.repo_get", "gitea.repo_get_contents", "gitea.repo_change_files", "builds.list", "builds.start", "builds.wait", "builds.get"}
