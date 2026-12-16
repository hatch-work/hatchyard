package console

// The change queue's words, in one place (design: change queue, 3). A
// change's state is always the gateway model's ChangeStateWords; what is
// here are the console's own labels for kinds, risks, history lines and
// the pages' sentences. The tests check every kind, risk and event has
// its words.

import (
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// changeKindWords name each kind of change.
var changeKindWords = map[model.ChangeKind]string{
	model.ChangeKindCode:     "New code",
	model.ChangeKindInstall:  "New app",
	model.ChangeKindSettings: "Settings",
	model.ChangeKindRemove:   "Removal",
	model.ChangeKindLockdown: "Tighter access",
	model.ChangeKindRollback: "Rollback",
	model.ChangeKindBaseline: "Starting point",
}

// changeRiskWords say how much a change could break, as its requester
// said.
var changeRiskWords = map[model.ChangeRisk]string{
	model.ChangeRiskContent: "Content only",
	model.ChangeRiskDesign:  "Design",
	model.ChangeRiskFeature: "Feature",
	model.ChangeRiskData:    "Touches data",
	model.ChangeRiskUnknown: "Not given",
}

// changeEventWords say what happened to a change, in its history.
var changeEventWords = map[model.ChangeEventWhat]string{
	model.ChangeEventOpened:         "Asked for",
	model.ChangeEventCandidates:     "Built and scanned",
	model.ChangeEventReady:          "Ready for approval",
	model.ChangeEventApproved:       "Approved",
	model.ChangeEventAutoApproved:   "Needed no approval",
	model.ChangeEventDeclined:       "Declined",
	model.ChangeEventCancelled:      "Cancelled",
	model.ChangeEventSuperseded:     "Replaced by a newer change",
	model.ChangeEventExpired:        "Expired",
	model.ChangeEventApprovalLost:   "Approval no longer holds",
	model.ChangeEventGoLiveNow:      "Go live now",
	model.ChangeEventGoingLive:      "Going live",
	model.ChangeEventLive:           "Live",
	model.ChangeEventFailed:         "Didn't go live",
	model.ChangeEventRolledBack:     "Rolled back",
	model.ChangeEventClosed:         "Closed: its app was removed",
	model.ChangeEventChangedOutside: sentenceCase(gateway.ChangedOutsideWords),
}

// changeDecisionWords are each decision's button and what the page says
// once it is made.
var changeDecisionWords = map[model.ChangeDecision]struct{ Button, Done string }{
	model.ChangeApprove:   {"Approve", "Approved. It goes live in the next window open to it."},
	model.ChangeDecline:   {"Decline", "Declined. The requester sees your reason."},
	model.ChangeCancel:    {"Cancel this change", "Cancelled. Nothing of it goes live."},
	model.ChangeGoLiveNow: {"Go live now", "It goes live now."},
}

// changeGroupTitles head the Changes list's groups, in their order.
var changeGroupTitles = map[string]string{
	changeGroupYours:     "Waiting for you",
	changeGroupWaiting:   "Waiting for approval",
	changeGroupBuilding:  "Building",
	changeGroupScheduled: "Scheduled",
	changeGroupDone:      "Done",
}

// The Changes list's groups, in their order.
const (
	changeGroupYours     = "yours"
	changeGroupWaiting   = "waiting"
	changeGroupBuilding  = "building"
	changeGroupScheduled = "scheduled"
	changeGroupDone      = "done"
)

var changeGroupOrder = []string{changeGroupYours, changeGroupWaiting, changeGroupBuilding, changeGroupScheduled, changeGroupDone}

// changeScanWords say how a part's scan went, with its pill tone.
var changeScanWords = map[string]struct{ Words, Tone string }{
	model.ChangeScanPassed:  {"Scan passed", "ok"},
	model.ChangeScanBlocked: {"Scan found problems", "bad"},
	model.ChangeScanError:   {"Scan could not run", "warn"},
}

// The change queue's sentences.
const (
	// changeStepUpApprove and changeStepUpGoLive are the buttons that
	// take a person to sign in again before deciding; changeStepUpHelp
	// says why under them.
	changeStepUpApprove = "Sign in to approve"
	changeStepUpGoLive  = "Sign in to go live now"
	changeStepUpHelp    = "Approving or declining asks you to sign in again. You come back to this change after."
	// changeViewAsText is a change's decision area for an admin viewing
	// an account.
	changeViewAsText = "You are viewing this account, so you can't decide its changes."
	// changeNoneText is the Changes page of a workspace with no changes.
	changeNoneText = "No changes yet. When someone or an AI asks to put new code or settings live, it waits here."
	// changeOwnText is on an approver's own change: the button is off.
	changeOwnText = "You asked for this change, so someone else approves it."
	// changeAdminsOnlyText is on a change only an admin may approve.
	changeAdminsOnlyText = "Only an admin approves this change."
	// changeNotApproverText is for a member who may not approve.
	changeNotApproverText = "Only admins and the members an admin marks “Can approve changes” approve changes."
	// changeReasonText is a decline without a reason.
	changeReasonText = "Say why you decline it. The requester sees your reason."
	// changePreviewLabel names the requester's own preview link.
	changePreviewLabel = "Preview given by the requester"
	// changeUnknownMember is a requester the team doesn't know.
	changeUnknownMember = "Not known"
	// changeOperatorName is the box's operator as a requester.
	changeOperatorName = "The server's operator"
	// changeApproverLabel is the Team page's per-member switch.
	changeApproverLabel = "Can approve changes"
	// changeAdminApproves is said of an admin on the Team page.
	changeAdminApproves = "Approves as an admin"
	// changeWindowsNoneText refuses "In these windows" with none.
	changeWindowsNoneText = "Add at least one window, or choose Any time. With no window, nothing would go live."
	// changeMayApproveLabel is an AI key's switch to approve others'
	// changes.
	changeMayApproveLabel = "May approve others' changes"
	// changeOwnerUnknown is an AI key nobody is known to act for.
	changeOwnerUnknown = "Owner unknown — set who acts for this key"
	// changeOwnerGone is an AI key whose owner left the team.
	changeOwnerGone = "Its owner left the team, so it asks for approval"
	// changeContributorText refuses the approver mark to a contributor.
	changeContributorText = "Contributors can't approve changes. Make them a developer first."
	// changeWaitsText and changeGoesLiveText are what a page says when
	// what someone saved was held as a change (acting.go).
	changeWaitsText    = "Your change waits for approval."
	changeGoesLiveText = "Your change goes live at "
	// changeSecretWaitsText is the same for a new secret value.
	changeSecretWaitsText = "The new value waits for approval; the app keeps the current one until then."
	// changeCredDeleteWaitsText says a revoked credential's values stay in
	// the workspace until the change that deletes them goes live.
	changeCredDeleteWaitsText = "Deleting the workspace's copy of the values waits for approval; until it goes live, the app keeps them."
	// changeZoneText refuses a time zone the console doesn't know.
	changeZoneText = "Choose a time zone such as Europe/Amsterdam or America/New_York."
)

// Key change modes on the Keys page.
var changeModeWords = map[string]string{
	model.ChangeModeAdmin:   "Acts as an admin (no approval)",
	model.ChangeModeRequest: "Asks for approval",
}

// Who approves an AI key's changes, on the Keys page.
var changeApproverSetWords = map[string]string{
	model.ChangeApproversAny:    "Approvers and admins",
	model.ChangeApproversAdmins: "Admins only",
}

// changeWeekdays are the days a window may take, Monday first, as the
// Team page lists them.
var changeWeekdays = []struct {
	Day   int
	Short string
}{{1, "Mon"}, {2, "Tue"}, {3, "Wed"}, {4, "Thu"}, {5, "Fri"}, {6, "Sat"}, {0, "Sun"}}

// andMoreChanges names change first and how many more a page's one link
// stands for.
func andMoreChanges(first int64, more int) string {
	w := "changes wait"
	if more == 1 {
		w = "change waits"
	}
	return "The link is change #" + strconv.FormatInt(first, 10) + "; " + strconv.Itoa(more) + " more " + w + " with it."
}

// sentenceCase is s with its first letter a capital, as a label: the
// gateway's words where the console shows them on their own.
func sentenceCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
