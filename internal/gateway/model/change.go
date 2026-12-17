package model

// The change queue (gateway/changes*.go): every name, state, kind, limit
// and duration of it lives here, so the gateway, its store, its client and
// the console read one list.
//
// A change is anything that puts new code or new settings live. It is
// requested, approved (by a person with the right, or at once when the
// requester has free rein), scheduled into the team's next change window
// and then released: only the release moves what runs
// (gateway/changes_release.go).

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// ChangeKind is what a change puts live.
type ChangeKind string

const (
	// ChangeKindCode is a new commit of a built app.
	ChangeKindCode ChangeKind = "code"
	// ChangeKindInstall is a new app.
	ChangeKindInstall ChangeKind = "install"
	// ChangeKindSettings is new settings of an app.
	ChangeKindSettings ChangeKind = "settings"
	// ChangeKindRemove takes an app down.
	ChangeKindRemove ChangeKind = "remove"
	// ChangeKindLockdown tightens who may reach an app.
	ChangeKindLockdown ChangeKind = "lockdown"
	// ChangeKindRollback puts an earlier live change back.
	ChangeKindRollback ChangeKind = "rollback"
	// ChangeKindBaseline records what ran when the queue started.
	ChangeKindBaseline ChangeKind = "baseline"
)

// ChangeKindRule is how a kind of change moves through the queue.
type ChangeKindRule struct {
	// Requestable kinds may be asked for with changes.request.
	Requestable bool
	// Builds: the change waits in building for its candidates first.
	Builds bool
	// SkipsWindows: once approved it goes live at once, not in the next
	// window (the owner's rule for lock-downs and removals).
	SkipsWindows bool
	// SkipsFreezes: it goes live during a freeze too. Only a lock-down
	// does: holding it would leave an app open for the freeze's length.
	SkipsFreezes bool
	// Group: two changes of one group for one app replace each other (a
	// newer unapproved one supersedes an older unapproved one; of two
	// approved ones due together, the newer goes live). "" never.
	Group string
}

// ChangeKindRules are the rules of each kind. A kind not listed is unknown
// and refused.
var ChangeKindRules = map[ChangeKind]ChangeKindRule{
	ChangeKindCode:     {Requestable: true, Builds: true, Group: "release"},
	ChangeKindRollback: {Requestable: true, Group: "release"},
	ChangeKindSettings: {Requestable: true, Group: "settings"},
	ChangeKindRemove:   {Requestable: true, SkipsWindows: true},
	ChangeKindLockdown: {Requestable: true, SkipsWindows: true, SkipsFreezes: true},
	ChangeKindInstall:  {Group: "install"},
	ChangeKindBaseline: {},
}

// ReleasesWhatRuns reports whether a live change of kind put a version of
// the app's code live, so a rollback can put it back: a code change, a
// rollback, the first start's baseline and an install (a template app's
// first version).
func ReleasesWhatRuns(kind ChangeKind) bool {
	switch kind {
	case ChangeKindCode, ChangeKindRollback, ChangeKindBaseline, ChangeKindInstall:
		return true
	}
	return false
}

// RequestableChangeKinds lists, in order, the kinds changes.request takes.
var RequestableChangeKinds = []ChangeKind{ChangeKindCode, ChangeKindSettings, ChangeKindRemove, ChangeKindLockdown, ChangeKindRollback}

// ChangeKindGrants are, for each kind, the grants that do that work
// without the queue: an AI asks for (or approves) a change of a kind only
// while it holds one of them, so the queue never lets it do more than its
// grants. A kind not listed needs a grant no key holds.
var ChangeKindGrants = map[ChangeKind][]string{
	ChangeKindCode:     {"sites:publish", "templates:deploy", "builds:build"},
	ChangeKindSettings: {"env:write", "apps:deploy"},
	ChangeKindRemove:   {"apps:admin"},
	ChangeKindLockdown: {"apps:admin"},
	ChangeKindRollback: {"argocd:deploy", "apps:deploy"},
	ChangeKindInstall:  {"templates:deploy", "apps:deploy"},
}

// What changes.list and GET /api/changes list.
const (
	ChangeListOpen = "open" // changes still waiting or going live (the default)
	ChangeListAll  = "all"  // every change
)

// ChangeListStates are the values of a list's state, in order.
var ChangeListStates = []string{ChangeListOpen, ChangeListAll}

// ChangeState is where a change stands.
type ChangeState string

const (
	ChangeBuilding        ChangeState = "building"
	ChangeWaitingApproval ChangeState = "waiting_approval"
	ChangeScheduled       ChangeState = "scheduled"
	ChangeGoingLive       ChangeState = "going_live"
	ChangeLive            ChangeState = "live"
	ChangeDeclined        ChangeState = "declined"
	ChangeFailed          ChangeState = "failed"
	ChangeCancelled       ChangeState = "cancelled"
	ChangeSuperseded      ChangeState = "superseded"
	ChangeExpired         ChangeState = "expired"
	ChangeRolledBack      ChangeState = "rolled_back"
	// ChangeClosed: its app was removed (or its record deleted), so it can
	// never go live (ChangeClosedAppRemoved).
	ChangeClosed ChangeState = "closed"
)

// ChangeClosedAppRemoved is the reason of a change closed because its app
// was removed.
const ChangeClosedAppRemoved = "The app was removed, so this change was closed."

// ChangeClosedByRemoval is the reason of an install's change closed
// because the app's removal (the change it names, %d) was asked for while
// the install still waited for it.
const ChangeClosedByRemoval = "The app's removal was asked for (change #%d) while this install still waited, so this change was closed."

// ClosableChangeStates are the open states a change is closed from when
// its app is removed. A change going live is left to its release and its
// time out (ChangeLiveTimeout): it ends either way.
var ClosableChangeStates = []ChangeState{ChangeBuilding, ChangeWaitingApproval, ChangeScheduled}

// OpenChangeStates are the states a change can still move on from by
// itself or by a decision; every other state is an end (live moves on
// only to rolled_back).
var OpenChangeStates = []ChangeState{ChangeBuilding, ChangeWaitingApproval, ChangeScheduled, ChangeGoingLive}

// Open reports whether s is one of OpenChangeStates.
func (s ChangeState) Open() bool {
	for _, o := range OpenChangeStates {
		if s == o {
			return true
		}
	}
	return false
}

// ChangeStateWords are the states in plain words.
var ChangeStateWords = map[ChangeState]string{
	ChangeBuilding:        "waiting for its build",
	ChangeWaitingApproval: "waiting for approval",
	ChangeScheduled:       "approved and waiting to go live",
	ChangeGoingLive:       "going live",
	ChangeLive:            "live",
	ChangeDeclined:        "declined",
	ChangeFailed:          "didn't go live",
	ChangeCancelled:       "cancelled",
	ChangeSuperseded:      "replaced by a newer change",
	ChangeExpired:         "expired",
	ChangeRolledBack:      "rolled back",
	ChangeClosed:          "closed because its app was removed",
}

// Words is s in plain words.
func (s ChangeState) Words() string {
	if w, ok := ChangeStateWords[s]; ok {
		return w
	}
	return "in an unknown state"
}

// Cancellable reports whether a change in s may still be cancelled: not
// once it is going live.
func (s ChangeState) Cancellable() bool {
	return s == ChangeBuilding || s == ChangeWaitingApproval || s == ChangeScheduled
}

// ChangeRisk is how much a change could break, in Hatch's words.
type ChangeRisk string

const (
	ChangeRiskContent ChangeRisk = "content"
	ChangeRiskDesign  ChangeRisk = "design"
	ChangeRiskFeature ChangeRisk = "feature"
	ChangeRiskData    ChangeRisk = "data"
	ChangeRiskUnknown ChangeRisk = "unknown"
)

// ChangeRisks lists every risk, in order.
var ChangeRisks = []ChangeRisk{ChangeRiskContent, ChangeRiskDesign, ChangeRiskFeature, ChangeRiskData, ChangeRiskUnknown}

// Member roles, as the console's tokens and change policy carry them.
const (
	RoleAdmin       = "admin"
	RoleDeveloper   = "developer"
	RoleContributor = "contributor"
)

// MemberRoles are the roles a member may have.
var MemberRoles = []string{RoleAdmin, RoleDeveloper, RoleContributor}

// How a key's or a token's changes are decided.
const (
	// ChangeModeAdmin: the key acts with its owner's admin rights, so its
	// changes need no approval (free rein) when its owner is an admin.
	ChangeModeAdmin = "admin"
	// ChangeModeRequest: its changes always wait for approval.
	ChangeModeRequest = "request"
	// ChangeClaimRequest is the only value of a token's optional chg
	// claim: an admin narrowing one OAuth client to requests.
	ChangeClaimRequest = "request"
)

// Who may approve a change.
const (
	// ChangeApproversAny: admins and the policy's approvers (the default).
	ChangeApproversAny = "approvers"
	// ChangeApproversAdmins: admins only (an AI key's narrower rule).
	ChangeApproversAdmins = "admins"
)

// Limits and durations of the queue.
const (
	// ChangeAwaitMaxAge: building or waiting_approval longer than this
	// expires.
	ChangeAwaitMaxAge = 14 * 24 * time.Hour
	// ChangeScheduledMaxAge: approved but not live after this expires.
	ChangeScheduledMaxAge = 30 * 24 * time.Hour
	// ChangeWindowMinLeft: a go-live never starts closer than this to a
	// window's end.
	ChangeWindowMinLeft = 10 * time.Minute
	// ChangeTick is how often the scheduler looks at the queue.
	ChangeTick = 30 * time.Second
	// ChangeLiveTimeout: going_live longer than this has failed, and what
	// ran before still runs.
	ChangeLiveTimeout = 15 * time.Minute
	// HeldValueOrphanAge: a held value no change holds is deleted after
	// this, longer than any change can stay open.
	HeldValueOrphanAge = ChangeAwaitMaxAge + ChangeScheduledMaxAge + ChangeLiveTimeout
	// ChangeSearchDays is how far ahead the next window is looked for.
	ChangeSearchDays = 400

	MaxChangeWindows      = 14
	MaxChangeFreezes      = 50
	MaxChangeMembers      = 1000
	MaxChangeSummary      = 500 // runes, also a decision note or a reason
	MaxChangePages        = 50
	MaxChangeChecks       = 50
	MaxChangeItem         = 200 // runes of one page or check, or a freeze's reason
	MaxChangeEstimate     = 24 * 60
	MaxChangeURL          = 512
	MaxChangeRef          = 255
	MaxChangeClientRef    = 128
	MaxChangeApps         = 50
	MaxChangeList         = 100
	DefaultChangeList     = 50
	MaxChangeFreezeID     = 64
	MaxChangeEmail        = 254
	MaxChangePolicyHash   = 128
	ChangeOperatorClient  = "operator"
	ChangeKeyClientPrefix = "key:"
	// ChangePushClient asks for the change of a push to Gitea, as its
	// pusher; ChangeGatewayClient for the changes the gateway opens
	// itself (the first start's).
	ChangePushClient    = "push"
	ChangeGatewayClient = "gateway"
	// ChangeConsoleClient asks for the changes a person makes in the
	// console (the acting person).
	ChangeConsoleClient = "console"
)

// ChangeWaitsNote says, in plain words, how a change goes live. Every tool
// that puts code or settings live says it in its description.
const ChangeWaitsNote = "Changes wait for approval by an admin or an approver, unless you act as an admin; approved changes go live in the team's change windows, never during a freeze."

// ChangeRelease is what going live does (Change.Release): at most one of
// its parts is set. A code or rollback change's images are its
// candidates, not here.
type ChangeRelease struct {
	// InstallRequest is an install request held for the change: going
	// live hands it to the installer on the box.
	InstallRequest string `json:"install_request,omitempty"`
	// EnvComponent and EnvVersion are a saved version of a built
	// component's settings: going live writes it to the component's
	// Secret. The app takes it at its next restart.
	EnvComponent string `json:"env_component,omitempty"`
	EnvVersion   int    `json:"env_version,omitempty"`
	// TemplateRun: a template install or remove run by the gateway waits
	// for the change, and carries on once it is live.
	TemplateRun bool `json:"template_run,omitempty"`
	// Deploy is the console's template deploy (POST /api/changes/deploy):
	// going live makes its ArgoCD application at the change's commit.
	Deploy *ConsoleDeploy `json:"deploy,omitempty"`
	// Secret is a secret setting's name (never its value) saved as
	// pending: going live makes the pending value the one deploys read,
	// and deploys a running app again to take it.
	Secret string `json:"secret,omitempty"`
	// Replay is a console call held as a whole (a route whose work has no
	// pending form of its own): going live makes the call, as the person
	// who asked. It never holds a secret value.
	Replay *ChangeReplay `json:"replay,omitempty"`
}

// ChangeReplay is a held call: its route (method and pattern), the app id
// in its path, and its JSON body ("" for none).
type ChangeReplay struct {
	Route string `json:"route"`
	ID    string `json:"id"`
	// Name is the route's {name} (a secret setting's), "" for none.
	Name string `json:"name,omitempty"`
	// Path and Values are the call's path and its path values; a held
	// call kept before they were has ID and Name only.
	Path   string            `json:"path,omitempty"`
	Values map[string]string `json:"values,omitempty"`
	// Body never holds a secret value: a held secret's value is kept
	// sealed until its release (Body {"held": <ref>}).
	Body json.RawMessage `json:"body,omitempty"`
}

// SupersedeGroup is the group two changes of one app must share to
// replace each other: the kind's group, and for settings, the same
// component's saved settings or the same secret setting. "" never.
func SupersedeGroup(ch Change) string {
	grp := ChangeKindRules[ch.Kind].Group
	rel := ReleaseOf(ch)
	if grp != "" && rel.Deploy != nil {
		// A console deploy replaces only its own application's.
		return grp + "/deploy:" + rel.Deploy.App
	}
	if grp != "" && rel.Replay != nil {
		// A held call: a PATCH says only what it changes, so each one
		// goes live; a secret's removal replaces the same secret's
		// change; another route's call replaces its own route's.
		switch {
		case rel.Replay.Name != "":
			return grp + "/secret:" + rel.Replay.Name
		case strings.HasPrefix(rel.Replay.Route, "PATCH "):
			return ""
		}
		return grp + "/replay:" + rel.Replay.Route
	}
	if grp == "" || ch.Kind != ChangeKindSettings {
		return grp
	}
	switch {
	case rel.Secret != "":
		return grp + "/secret:" + rel.Secret
	case rel.EnvVersion > 0:
		return grp + "/env:" + rel.EnvComponent
	}
	return grp + "/other"
}

// ConsoleDeploy is the ArgoCD application a console template install
// makes, as its plan's deploy step names it.
type ConsoleDeploy struct {
	Install string `json:"install,omitempty"`
	// Component is the plan's component the application runs; "" for
	// all of the commit's images.
	Component  string `json:"component,omitempty"`
	App        string `json:"app"`
	RepoURL    string `json:"repo_url"`
	Path       string `json:"path"`
	Namespace  string `json:"namespace"`
	Project    string `json:"project"`
	SourceRepo string `json:"source_repo"`
}

// ReleaseOf reads a change's release; an empty or unreadable one is none.
func ReleaseOf(ch Change) ChangeRelease {
	var r ChangeRelease
	if len(ch.Release) > 0 {
		_ = json.Unmarshal(ch.Release, &r)
	}
	return r
}

// Raw is r as a change keeps it.
func (r ChangeRelease) Raw() json.RawMessage {
	b, _ := json.Marshal(r)
	return b
}

// ReleaseImage is one built component put live: its ArgoCD application
// pinned to Commit, with Image (no tag) at Digest. Only the gateway's
// release asks for it (gateway.ImageReleaser).
type ReleaseImage struct {
	// App is the ArgoCD application; Repo the org/name it is built from.
	App    string
	Repo   string
	Commit string
	Image  string
	Digest string
	// Change is the change that puts it live, for the application's
	// annotation (ChangeAnnotation).
	Change int64
}

// ReleaseRecord is what one change put live for one component of an app:
// a rollback puts it back.
type ReleaseRecord struct {
	AppID     string `json:"app_id"`
	Component string `json:"component"`
	Change    int64  `json:"change"`
	// ArgoApp is the ArgoCD application the component runs as.
	ArgoApp string `json:"argo_app,omitempty"`
	Commit  string `json:"commit"`
	// Image and Digest are what it runs by digest; "" digest is the
	// manifests' own image, with no override.
	Image  string `json:"image"`
	Digest string `json:"digest"`
	// SyncPending: the image is set but ArgoCD's sync did not start yet.
	SyncPending bool      `json:"sync_pending,omitempty"`
	At          time.Time `json:"at"`
}

// The outcomes of the first start's pinning of one ArgoCD application.
const (
	BaselinePinned  = "pinned"
	BaselineSkipped = "skipped"
	BaselineFailed  = "failed"
	// BaselinePending: a sync is under way, or its spec names images it
	// never deployed; tried again on later rounds, and failed after
	// ChangeBaselinePendingLimit.
	BaselinePending = "pending"
)

// BaselineOutcome is how the first start's pinning went for one ArgoCD
// application: pinned, or skipped or failed with why in plain words.
type BaselineOutcome struct {
	App     string    `json:"argo_app"`
	Repo    string    `json:"repo"`
	Outcome string    `json:"outcome"`
	Reason  string    `json:"reason,omitempty"`
	Change  int64     `json:"change,omitempty"`
	Head    string    `json:"head,omitempty"`
	At      time.Time `json:"at"`
	// Outside is set when the read now finds its image changed since the
	// queue's last release: "changed outside the queue".
	Outside string `json:"outside,omitempty"`
}

// The change queue's marks on what it releases, and its other names.
const (
	// ChangeAnnotation is on an ArgoCD application: the change that last
	// put it live.
	ChangeAnnotation = "hatchyard.dev/change"
	// DeployedSHAAnnotation is on an ArgoCD application: the commit its
	// image was built from.
	DeployedSHAAnnotation = "hatchyard.dev/deployed-sha"
	// RolledBackFromAnnotation is an older rollback's note, removed by a
	// release.
	RolledBackFromAnnotation = "hatchyard.dev/rolled-back-from"
	// SourceRepoAnnotation marks an ArgoCD application as one Gitea
	// repository's (org/name).
	SourceRepoAnnotation = "hatchyard.dev/source-repo"
	// ChangeRepoAppPrefix starts the app id of a change to a repository
	// that no app of this server is built from (an ArgoCD application made
	// by hand): "repo:<org>/<name>".
	ChangeRepoAppPrefix = "repo:"
	// InstallHeld is the state of an install request that waits for its
	// change: the installer never gets it until the change goes live.
	InstallHeld = "held"
	// InstallArgoClearLimit is how long a template removal waits for its
	// install's ArgoCD applications to go before it fails, nothing of it
	// carried out.
	InstallArgoClearLimit = 30 * time.Minute
	// InstallArgoClearBudget is how long one tick spends removing
	// ArgoCD applications, so it never holds up the queue's other work.
	InstallArgoClearBudget = 10 * time.Second
	// InstallArgoClearing is a removal's progress while it waits for its
	// ArgoCD applications to go.
	InstallArgoClearing = "Stopping what ArgoCD runs for this install."
	// ChangeRequesterUnknown is who pushed a commit no member of the team
	// is known by.
	ChangeRequesterUnknown = "someone the team's members list doesn't name"
	// ChangeBaselineSummary is the summary of the change that records what
	// ran when the queue started (changes_baseline.go).
	ChangeBaselineSummary = "What ran when the change queue started."
	// ChangeBaselineAheadSummary is the change the queue opens on its
	// first start for an app whose branch is ahead of what runs.
	ChangeBaselineAheadSummary = "Commits pushed before the change queue started that weren't live yet."
	// ChangeBaselineFirstSummary is the change for an app that never ran.
	ChangeBaselineFirstSummary = "The first release of an app that wasn't running when the change queue started."
	// ChangeBaselineRetry is how often the first start's pinning is tried
	// again while ArgoCD can't be read.
	ChangeBaselineRetry = time.Minute
	// ChangeBaselineSyncRetry is how soon the pinning looks again at
	// applications that were syncing.
	ChangeBaselineSyncRetry = 15 * time.Second
	// ChangeBaselinePendingLimit is how long an application may stay
	// syncing, or waiting to sync, before its pinning counts as failed.
	ChangeBaselinePendingLimit = 30 * time.Minute
	// ChangeOutsideEvery is how often the "changed outside the queue"
	// check reads ArgoCD; opening the report checks at once too.
	ChangeOutsideEvery = 5 * time.Minute
	// ChangeJoinWindow is how long a code change waits, after a pipeline's
	// first report of what it built, for the other components of its
	// repository before it goes on with what it has.
	ChangeJoinWindow = 2 * time.Minute
)

// ChangeAnswer is what a tool that opened or joined a change answers with:
// the change, where it stands and when it goes live.
type ChangeAnswer struct {
	Change     int64       `json:"change"`
	State      ChangeState `json:"state"`
	GoesLiveAt time.Time   `json:"goes_live_at,omitzero"`
	// Words is State in plain words, with why.
	Words string `json:"state_words"`
}

// AnswerOf is ch as a tool answers it.
func AnswerOf(ch Change) ChangeAnswer {
	w := ch.State.Words()
	if ch.StateReason != "" {
		w = ch.StateReason
	}
	ans := ChangeAnswer{Change: ch.Number, State: ch.State, Words: w}
	if ch.State == ChangeScheduled && !ch.GoesLiveAt.IsZero() {
		// Known only once approved and scheduled: omitted otherwise
		// (waiting for approval, no window ahead).
		ans.GoesLiveAt = ch.GoesLiveAt.UTC().Truncate(time.Second)
	}
	return ans
}

// ChangeEventWhat names what happened to a change, in its history.
type ChangeEventWhat string

const (
	ChangeEventOpened       ChangeEventWhat = "opened"
	ChangeEventCandidates   ChangeEventWhat = "candidates"
	ChangeEventReady        ChangeEventWhat = "ready"
	ChangeEventApproved     ChangeEventWhat = "approved"
	ChangeEventAutoApproved ChangeEventWhat = "auto_approved"
	ChangeEventDeclined     ChangeEventWhat = "declined"
	ChangeEventCancelled    ChangeEventWhat = "cancelled"
	ChangeEventSuperseded   ChangeEventWhat = "superseded"
	ChangeEventExpired      ChangeEventWhat = "expired"
	ChangeEventApprovalLost ChangeEventWhat = "approval_lost"
	ChangeEventGoLiveNow    ChangeEventWhat = "go_live_now"
	ChangeEventGoingLive    ChangeEventWhat = "going_live"
	ChangeEventLive         ChangeEventWhat = "live"
	ChangeEventFailed       ChangeEventWhat = "failed"
	ChangeEventRolledBack   ChangeEventWhat = "rolled_back"
	ChangeEventClosed       ChangeEventWhat = "closed"
	// ChangeEventChangedOutside marks an app's latest change when what
	// runs moved outside the queue (ArgoCD changed by hand).
	ChangeEventChangedOutside ChangeEventWhat = "changed_outside"
)

// ChangeActor is who did something to a change: a person through the
// console, the box's operator, a key or a token.
type ChangeActor struct {
	// Member is the console account id: a token's sub, a key's owner or
	// the acting person. "" for the operator or a key made on the box.
	Member string `json:"member,omitempty"`
	Email  string `json:"email,omitempty"`
	// Role is the member's role as the token, the acting body or the
	// policy said when it acted.
	Role string `json:"role,omitempty"`
	// Key is the hy_ key's name, or a token's member:<sub> principal;
	// KeyID is a hy_ key's row id, so a new key given a revoked key's name
	// never counts as it.
	Key   string `json:"key,omitempty"`
	KeyID int64  `json:"key_id,omitempty"`
	// Client is a token's OAuth client; "" for a key or a person.
	Client string `json:"client,omitempty"`
	// Operator is the box's operator (the operator key, the CLI).
	Operator bool `json:"operator,omitempty"`
	// System is Hatchyard acting on its own (the first start's pinning, a
	// sweep): it never has free rein and never approves.
	System bool `json:"system,omitempty"`
	// Mode is a key's or a token's change mode (ChangeModeAdmin or
	// ChangeModeRequest) for this change's app; "" for a person.
	Mode string `json:"mode,omitempty"`
	// MayApprove is the key's may_approve switch.
	MayApprove bool `json:"may_approve,omitempty"`
	// Grants are a key's or a token's grants as they are now; never
	// stored, so a key is read again (and a token is as it asked).
	Grants []string `json:"-"`
}

// OperatorActor is the box's operator: the operator key, the CLI. Only
// code that knows it acts for the operator uses it, never a context
// without a caller.
func OperatorActor() ChangeActor { return ChangeActor{Operator: true} }

// SystemActor is Hatchyard acting on its own: what it asks for needs
// approval like an unknown person's.
func SystemActor() ChangeActor { return ChangeActor{System: true, Role: ChangeRequesterUnknown} }

// AI reports whether the actor is a key or a token, not a person.
func (a ChangeActor) AI() bool { return a.Key != "" || a.Client != "" }

// MayDoKind reports whether an AI actor holds a grant that does a change
// of kind without the queue (ChangeKindGrants). A person always may: their
// role decides.
func (a ChangeActor) MayDoKind(kind ChangeKind) bool {
	if !a.AI() {
		return true
	}
	for _, g := range ChangeKindGrants[kind] {
		if slices.Contains(a.Grants, g) {
			return true
		}
	}
	return false
}

// KindGrantWords lists the grants that do kind's work, in plain words.
func KindGrantWords(kind ChangeKind) string {
	switch gs := ChangeKindGrants[kind]; len(gs) {
	case 0:
		return "a grant no key holds"
	case 1:
		return "the grant " + gs[0]
	default:
		return "one of the grants " + OrWords(gs)
	}
}

// OrWords is xs as "a, b or c".
func OrWords[T ~string](xs []T) string {
	ss := make([]string, len(xs))
	for i, x := range xs {
		ss[i] = string(x)
	}
	if len(ss) < 2 {
		return strings.Join(ss, "")
	}
	return strings.Join(ss[:len(ss)-1], ", ") + " or " + ss[len(ss)-1]
}

// ForObserver is the actor as an observer key sees it: role and member id
// only, never an email, a key or a client.
func (a ChangeActor) ForObserver() ChangeActor {
	return ChangeActor{Member: a.Member, Role: a.Role, Operator: a.Operator}
}

// forObserver is p's actor for an observer, or nil.
func forObserver(p *ChangeActor) *ChangeActor {
	if p == nil {
		return nil
	}
	a := p.ForObserver()
	return &a
}

// ForObserver is c as an observer key sees it: its actors without
// emails, keys or clients, and without its client's own id for it.
func (c Change) ForObserver() Change {
	c.RequestedBy, c.DecidedBy = c.RequestedBy.ForObserver(), forObserver(c.DecidedBy)
	c.ClientID, c.ClientRef = "", ""
	return c
}

// ForObserver is e as an observer key sees it: its actor without an
// email, a key or a client.
func (e ChangeEvent) ForObserver() ChangeEvent {
	e.Actor = forObserver(e.Actor)
	return e
}

// ChangeCandidate is one built and scanned component of a code change.
type ChangeCandidate struct {
	Component string `json:"component"`
	Image     string `json:"image"`
	Digest    string `json:"digest"`
	BuildID   int64  `json:"build_id,omitempty"`
	// Scan is ChangeScanPassed, ChangeScanBlocked or ChangeScanError.
	Scan string `json:"scan"`
}

// A candidate's scan result.
const (
	ChangeScanPassed  = "passed"
	ChangeScanBlocked = "blocked"
	ChangeScanError   = "error"
)

// Change is one change in the queue.
type Change struct {
	// Number is the change's number on this server, never reused.
	Number      int64       `json:"number"`
	Kind        ChangeKind  `json:"kind"`
	State       ChangeState `json:"state"`
	StateReason string      `json:"state_reason"`
	// AppID and AppName are the target; "" for a new install until it is
	// made.
	AppID   string `json:"app_id"`
	AppName string `json:"app_name"`
	// Repo, Commit and Ref, for code: org/name, the full commit and the
	// branch or tag it was asked as.
	Repo            string     `json:"repo,omitempty"`
	Commit          string     `json:"commit,omitempty"`
	Ref             string     `json:"ref,omitempty"`
	Summary         string     `json:"summary"`
	Risk            ChangeRisk `json:"risk"`
	EstimateMinutes int        `json:"estimate_minutes"`
	Pages           []string   `json:"pages"`
	Checks          []string   `json:"checks"`
	PreviewURL      string     `json:"preview_url,omitempty"`
	PRURL           string     `json:"pr_url,omitempty"`
	// ClientID and ClientRef: the client that asked and its own id for the
	// change; a second request with both the same is the same change.
	ClientID    string      `json:"client_id"`
	ClientRef   string      `json:"client_ref,omitempty"`
	RequestedBy ChangeActor `json:"requested_by"`
	// ApprovalNeeded is false when the requester had free rein.
	ApprovalNeeded bool   `json:"approval_needed"`
	ApproverSet    string `json:"approver_set"`
	// DecidedBy approved or declined it; for free rein, the requester.
	DecidedBy    *ChangeActor `json:"decided_by,omitempty"`
	DecisionNote string       `json:"decision_note,omitempty"`
	// RollbackOf, for a rollback: the change whose release comes back.
	RollbackOf   int64             `json:"rollback_of,omitempty"`
	SupersededBy int64             `json:"superseded_by,omitempty"`
	Candidates   []ChangeCandidate `json:"candidates"`
	// Release is what going live does besides the candidates' images
	// (ChangeRelease: an environment version, an install request, a
	// template run).
	Release json.RawMessage `json:"release,omitempty"`
	// GoesLiveAt is when an approved change goes live: the next window
	// open to it.
	GoesLiveAt   time.Time `json:"goes_live_at,omitzero"`
	OpenedAt     time.Time `json:"opened_at"`
	ReadyAt      time.Time `json:"ready_at,omitzero"`
	DecidedAt    time.Time `json:"decided_at,omitzero"`
	GoingLiveAt  time.Time `json:"going_live_at,omitzero"`
	LiveAt       time.Time `json:"live_at,omitzero"`
	EndedAt      time.Time `json:"ended_at,omitzero"`
	RolledBackAt time.Time `json:"rolled_back_at,omitzero"`
	Error        string    `json:"error,omitempty"`
}

// ChangeEvent is one line of a change's history. Seq orders every event
// of the server: the cursor the console and clients poll with (since=).
type ChangeEvent struct {
	Seq    int64           `json:"seq"`
	Change int64           `json:"change"`
	At     time.Time       `json:"at"`
	What   ChangeEventWhat `json:"what"`
	Actor  *ChangeActor    `json:"actor,omitempty"`
	Detail string          `json:"detail,omitempty"`
}

// ChangeWindow is when changes may go live: on Days, from Start to End
// ("HH:MM", the team's zone). An End at or before Start ends the next day.
type ChangeWindow struct {
	// Days are weekdays, 0 Sunday to 6 Saturday.
	Days  []time.Weekday `json:"days"`
	Start string         `json:"start"`
	End   string         `json:"end"`
}

// ChangeFreeze is a time nothing goes live: From to To, whole days
// (YYYY-MM-DD, both included, the team's zone).
type ChangeFreeze struct {
	ID     string `json:"id"`
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

// ChangeMember is one member of the team as the policy knows them.
type ChangeMember struct {
	Account  string `json:"account"`
	Email    string `json:"email,omitempty"`
	Role     string `json:"role"`
	Approver bool   `json:"approver"`
}

// ChangePolicy is the team's change policy, sent whole by the console
// (PUT /api/change-policy); its version only goes up, as with the team's
// settings.
type ChangePolicy struct {
	// Version is 0 for none received: then DefaultChangePolicy holds.
	Version     int    `json:"version"`
	ContentHash string `json:"content_hash"`
	// TimeZone is an IANA zone, such as Europe/Amsterdam.
	TimeZone string `json:"time_zone"`
	// AnyTime: changes go live as soon as they are approved (no windows).
	// False with no Windows: nothing goes live until windows are set.
	AnyTime bool           `json:"any_time"`
	Windows []ChangeWindow `json:"windows"`
	Freezes []ChangeFreeze `json:"freezes"`
	Members []ChangeMember `json:"members"`
}

// Member is the policy's entry for account, if it has one.
func (p ChangePolicy) Member(account string) (ChangeMember, bool) {
	if account == "" {
		return ChangeMember{}, false
	}
	for _, m := range p.Members {
		if m.Account == account {
			return m, true
		}
	}
	return ChangeMember{}, false
}

// DefaultChangePolicy is the policy before the console sends one: changes
// go live at any time, and only admins approve (no members are known).
func DefaultChangePolicy() ChangePolicy {
	return ChangePolicy{TimeZone: "UTC", AnyTime: true, Windows: []ChangeWindow{}, Freezes: []ChangeFreeze{}, Members: []ChangeMember{}}
}

// The built-in changes bundle (gateway/changes_mcp.go): its scopes, so its
// grants changes:read and so on, and its tools.
const (
	ChangesBundleName   = "changes"
	ChangesReadScope    = "read"
	ChangesProposeScope = "propose"
	ChangesApproveScope = "approve"
	// ChangesReportScope is grant-only: a pipeline reports candidates
	// with it. It is never in a token.
	ChangesReportScope = "report"
	ChangesReportGrant = ChangesBundleName + ":" + ChangesReportScope

	ChangesListTool    = "changes.list"
	ChangesGetTool     = "changes.get"
	ChangesRequestTool = "changes.request"
	ChangesApproveTool = "changes.approve"
	ChangesDeclineTool = "changes.decline"
	ChangesCancelTool  = "changes.cancel"

	// ChangesGoLiveNowAudit names "Go live now" in the audit log (an
	// operator route, no tool).
	ChangesGoLiveNowAudit = "changes.go_live_now"
	// ChangePolicyAudit names a policy the console sent.
	ChangePolicyAudit = "change-policy.put"
	// KeysChangeAudit names a change to how a key's changes are decided.
	KeysChangeAudit = "keys.change"
)

// ChangeDecision is a decision on a change, as the last part of its route
// (POST /api/changes/{n}/<decision>).
type ChangeDecision string

const (
	ChangeApprove   ChangeDecision = "approve"
	ChangeDecline   ChangeDecision = "decline"
	ChangeCancel    ChangeDecision = "cancel"
	ChangeGoLiveNow ChangeDecision = "go-live-now"
)

// ChangeDecisions lists the decisions, in order.
var ChangeDecisions = []ChangeDecision{ChangeApprove, ChangeDecline, ChangeCancel, ChangeGoLiveNow}

// ChangeDecisionAudit names each decision in the audit log: its tool's
// name, or ChangesGoLiveNowAudit.
var ChangeDecisionAudit = map[ChangeDecision]string{
	ChangeApprove:   ChangesApproveTool,
	ChangeDecline:   ChangesDeclineTool,
	ChangeCancel:    ChangesCancelTool,
	ChangeGoLiveNow: ChangesGoLiveNowAudit,
}
