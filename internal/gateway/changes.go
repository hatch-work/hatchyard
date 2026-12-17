package gateway

// The change queue: anything that puts new code or new settings live is a
// change, asked for, decided and put live in the team's change windows.
// Names, states, kinds and limits are in model/change.go; who may do what
// in changes_authority.go; when in changes_windows.go.
//
//	request -> building -> waiting_approval -> scheduled -> going_live -> live
//
// A code change waits in building for its build's candidates
// (OfferCandidates); other kinds start waiting for approval. A requester
// with free rein is approved at once. Approved changes wait for the next
// window (lock-downs and removals don't), are approved again at go-live
// against the policy then in force, and are released through the
// Releaser. A newer unapproved change of the same group for an app
// supersedes an older one; of two approved ones due together, the newer
// goes live. Waiting too long expires a change.
//
// The queue is enforced: only a release moves what runs
// (changes_release.go). Builds stop after the scan, pushes and tools open
// changes, install requests and saved settings wait for theirs, and
// ArgoCD applications are made and moved only by a release.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/registrygc"
)

// Releaser puts an approved change live. It is called once a change is
// going_live, again after a restart for one still going_live, so it must
// be safe to repeat.
type Releaser interface {
	Release(ctx context.Context, ch model.Change) error
}

// changeState is the queue's in-memory part.
type changeState struct {
	// mu makes every state change one at a time.
	mu sync.Mutex
	// kick wakes the scheduler early.
	kick chan struct{}
	// releaser puts changes live; releasing are the changes whose release
	// runs now, started when this process first started each one's
	// release (the live time out counts from it).
	releaser  Releaser
	releasing map[int64]bool
	started   map[int64]time.Time
	// busy are the changes going live whose release found the app busy
	// (errReleaseBusy): released again each tick until the time out.
	busy map[int64]bool
	// outside is, per ArgoCD application, what the last "changed outside
	// the queue" check found ("" for nothing), so each finding is logged
	// and recorded once; outsideMu keeps one check at a time.
	outside   map[string]string
	outsideMu sync.Mutex
	// outsideNext is when the next outside check is due.
	outsideNext time.Time
	// replay are the routes a person's call is held on as a whole
	// (heldRoute), by route, for the release to make the call.
	replay map[string]http.HandlerFunc
	// images puts built images live, and pins what runs on the first
	// start (the build queue); nil where there is none.
	images ImageReleaser
	// baselineMu makes the first start's pinning run once at a time.
	baselineMu sync.Mutex
	// baselineNext is when a first start that failed tries again.
	baselineNext time.Time
	// joinSince is when a building change got its first reported
	// candidate: it waits for its repository's other components until
	// model.ChangeJoinWindow has passed.
	joinMu    sync.Mutex
	joinSince map[int64]time.Time
	// pusherNoAccess is set while Gitea's admin access for crediting a
	// push fails, so that is logged once (pusherAccount).
	pusherNoAccess atomic.Bool
	// pusherUnreachable is set while Gitea cannot be asked who pushed.
	pusherUnreachable atomic.Bool
	// clearedMu guards clearedApps: per removal request, the ArgoCD
	// applications it forgot (no cascade), said if it fails.
	clearedMu   sync.Mutex
	clearedApps map[string][]string
}

// init readies the queue, releasing through g (changes_release.go).
func (c *changeState) init(g *Gateway) {
	c.kick = make(chan struct{}, 1)
	c.releaser = gatewayReleaser{g: g}
	c.releasing = map[int64]bool{}
	c.started = map[int64]time.Time{}
	c.busy = map[int64]bool{}
	c.outside = map[string]string{}
	c.replay = map[string]http.HandlerFunc{}
	c.joinSince = map[int64]time.Time{}
}

// SetReleaser sets what puts changes live. Call it before serving.
func (g *Gateway) SetReleaser(r Releaser) { g.chg.releaser = r }

// kickChanges wakes the scheduler.
func (g *Gateway) kickChanges() {
	select {
	case g.chg.kick <- struct{}{}:
	default:
	}
}

// RunChanges is the scheduler: every model.ChangeTick, or when kicked, it
// expires, schedules and puts live what is due, until ctx ends.
func (g *Gateway) RunChanges(ctx context.Context) {
	g.closeRemovedAppChanges(ctx)
	t := time.NewTicker(model.ChangeTick)
	defer t.Stop()
	for {
		g.changesTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-g.chg.kick:
		}
	}
}

// noteCleared records that removal request forgot ArgoCD application name.
func (c *changeState) noteCleared(request, name string) {
	c.clearedMu.Lock()
	defer c.clearedMu.Unlock()
	if c.clearedApps == nil {
		c.clearedApps = map[string][]string{}
	}
	if !slices.Contains(c.clearedApps[request], name) {
		c.clearedApps[request] = append(c.clearedApps[request], name)
	}
}

// cleared are the ArgoCD applications removal request forgot.
func (c *changeState) cleared(request string) []string {
	c.clearedMu.Lock()
	defer c.clearedMu.Unlock()
	return slices.Clone(c.clearedApps[request])
}

func (c *changeState) forgetCleared(request string) {
	c.clearedMu.Lock()
	defer c.clearedMu.Unlock()
	delete(c.clearedApps, request)
}

func (g *Gateway) changeLog() *slog.Logger { return slog.Default().With("kind", "changes") }

// --- the policy ---

// ChangePolicy is the change policy in force: as the console last sent it,
// or DefaultChangePolicy when it never has.
func (g *Gateway) ChangePolicy() (model.ChangePolicy, error) {
	raw, ok, err := g.store.ChangePolicy()
	if err != nil {
		return model.ChangePolicy{}, asServerError("the change policy could not be read", err)
	}
	if !ok {
		return model.DefaultChangePolicy(), nil
	}
	var p model.ChangePolicy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return model.ChangePolicy{}, asServerError("the change policy could not be read", err)
	}
	return p, nil
}

// staleChangePolicy is a policy sent with an older version than have, or
// with other content at the same one.
func staleChangePolicy(have int) *envStaleError {
	return &envStaleError{have: have, what: fmt.Sprintf("the change policy here is at version %d, newer than or different from the one sent. Send the console's current policy with a higher version.", have)}
}

// PutChangePolicy takes the team's change policy from the console, whole:
// a version below the one held, or the same with other content, is stale;
// the same version and content changes nothing.
func (g *Gateway) PutChangePolicy(ctx context.Context, keyName string, in model.ChangePolicy) (model.ChangePolicy, error) {
	if err := checkChangePolicy(in); err != nil {
		return model.ChangePolicy{}, refuse(http.StatusBadRequest, "%s", err.Error())
	}
	if in.Windows == nil {
		in.Windows = []model.ChangeWindow{}
	}
	if in.Freezes == nil {
		in.Freezes = []model.ChangeFreeze{}
	}
	if in.Members == nil {
		in.Members = []model.ChangeMember{}
	}
	// The approver mark counts for developers only (approverCounts): any
	// other is taken off, so what this server holds is what it enforces.
	for i, m := range in.Members {
		if m.Approver && !approverCounts(m) {
			in.Members[i].Approver = false
			g.changeLog().WarnContext(ctx, "changes: an approver mark on a member who isn't a developer was ignored", "account", m.Account, "role", m.Role)
		}
	}
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	cur, err := g.ChangePolicy()
	if err != nil {
		return model.ChangePolicy{}, err
	}
	if cur.Version > 0 {
		switch {
		case in.Version == cur.Version && in.ContentHash == cur.ContentHash:
			return cur, nil
		case in.Version <= cur.Version:
			return model.ChangePolicy{}, staleChangePolicy(cur.Version)
		}
	}
	js, err := json.Marshal(in)
	if err != nil {
		return model.ChangePolicy{}, err
	}
	if err := g.store.PutChangePolicy(in.Version, in.ContentHash, string(js), g.now()); err != nil {
		return model.ChangePolicy{}, asServerError("the change policy could not be saved", err)
	}
	summary, _ := json.Marshal(map[string]any{"version": in.Version, "time_zone": in.TimeZone, "any_time": in.AnyTime,
		"windows": len(in.Windows), "freezes": len(in.Freezes), "members": len(in.Members)})
	g.audit(ctx, keyName, model.ChangePolicyAudit, string(summary), StatusOK, "")
	g.kickChanges()
	return in, nil
}

// --- reading ---

// ChangeView is a change with its history.
type ChangeView struct {
	Change model.Change        `json:"change"`
	Events []model.ChangeEvent `json:"events"`
}

// GetChange reads change n with its history.
func (g *Gateway) GetChange(ctx context.Context, n int64) (ChangeView, error) {
	ch, err := g.store.Change(n)
	if errors.Is(err, store.ErrNotFound) {
		return ChangeView{}, refuse(http.StatusNotFound, "There is no change #%d.", n)
	}
	if err != nil {
		return ChangeView{}, asServerError("the change could not be read", err)
	}
	evs, err := g.store.ChangeEvents(n)
	if err != nil {
		return ChangeView{}, asServerError("the change's history could not be read", err)
	}
	return ChangeView{Change: ch, Events: evs}, nil
}

// ChangeList is a page of changes, with where the queue stands.
type ChangeList struct {
	Changes []model.Change `json:"changes"`
	// Seq is the newest event's seq: the since= of the next poll.
	Seq int64 `json:"seq"`
	// NextWindow is when an approved change would go live now; omitted
	// when no window is open to one.
	NextWindow time.Time `json:"next_window,omitzero"`
	// FreezeNow is the freeze in force, if any.
	FreezeNow *model.ChangeFreeze `json:"freeze_now,omitempty"`
	Note      string              `json:"note"`
}

// ChangeQuery picks changes to list.
type ChangeQuery struct {
	App    string // a name or an id
	All    bool   // every state, not only open ones
	Member string
	Key    string
	Since  int64
	Limit  int
}

// ListChanges lists changes, newest first.
func (g *Gateway) ListChanges(ctx context.Context, q ChangeQuery) (ChangeList, error) {
	f := store.ChangeFilter{Open: !q.All, Member: q.Member, Key: q.Key, Since: q.Since, Limit: q.Limit}
	if f.Limit <= 0 {
		f.Limit = model.DefaultChangeList
	}
	if f.Limit > model.MaxChangeList {
		f.Limit = model.MaxChangeList
	}
	if q.Since < 0 {
		return ChangeList{}, refuse(http.StatusBadRequest, "since must be an event number from an earlier list, 0 or more")
	}
	if q.App != "" {
		a, err := g.siteApp(ctx, q.App)
		if err != nil {
			return ChangeList{}, err
		}
		f.AppID = a.ID
	}
	// The seq is read first, so a change made while listing is in the next
	// poll too.
	seq, err := g.store.ChangeSeq()
	if err != nil {
		return ChangeList{}, asServerError("the changes could not be read", err)
	}
	list, err := g.store.ListChanges(f)
	if err != nil {
		return ChangeList{}, asServerError("the changes could not be read", err)
	}
	out := ChangeList{Changes: list, Seq: seq, Note: model.ChangeWaitsNote}
	if pol, err := g.ChangePolicy(); err == nil {
		now := g.now()
		if at, err := NextLiveTime(pol, now); err == nil {
			out.NextWindow = at
		}
		if f, _, ok := FreezeAt(pol, now); ok {
			out.FreezeNow = &f
		}
	}
	return out, nil
}

// --- requests ---

// ChangeRequest is what a change is asked with.
type ChangeRequest struct {
	Kind model.ChangeKind `json:"kind"`
	// App is the app's name or id.
	App string `json:"app"`
	// Commit (40 hex) and Ref, for code.
	Commit string `json:"commit,omitempty"`
	Ref    string `json:"ref,omitempty"`
	// RollbackTo, for a rollback: the live change to put back.
	RollbackTo      int64            `json:"rollback_to,omitempty"`
	Summary         string           `json:"summary"`
	Risk            model.ChangeRisk `json:"risk,omitempty"`
	EstimateMinutes int              `json:"estimate_minutes,omitempty"`
	Pages           []string         `json:"pages,omitempty"`
	Checks          []string         `json:"checks,omitempty"`
	PRURL           string           `json:"pr_url,omitempty"`
	PreviewURL      string           `json:"preview_url,omitempty"`
	// ClientRef is the client's own id for the change: asking again with
	// it is the same change.
	ClientRef string `json:"client_ref,omitempty"`
}

var (
	fullCommitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	clientRefRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)
)

// checkChangeText refuses a text that is too long or not UTF-8.
func checkChangeText(what, s string, max int) error {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > max {
		return refuse(http.StatusBadRequest, "%s may be at most %d characters.", what, max)
	}
	return nil
}

// checkChangeURL refuses a link that is not https.
func checkChangeURL(what, s string) error {
	if s == "" {
		return nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(s) > model.MaxChangeURL {
		return refuse(http.StatusBadRequest, "%s must be an https link, at most %d characters.", what, model.MaxChangeURL)
	}
	return nil
}

// checkChangeRequest checks a request's own fields, and fills the risk.
func checkChangeRequest(in *ChangeRequest) error {
	rule, ok := model.ChangeKindRules[in.Kind]
	if !ok || !rule.Requestable {
		return refuse(http.StatusBadRequest, "kind must be %s.", model.OrWords(model.RequestableChangeKinds))
	}
	if strings.TrimSpace(in.App) == "" {
		return refuse(http.StatusBadRequest, "app is required: the app's name, from apps.list.")
	}
	if strings.TrimSpace(in.Summary) == "" {
		return refuse(http.StatusBadRequest, "summary is required: what changes, in plain words, for whoever approves it.")
	}
	if err := checkChangeText("summary", in.Summary, model.MaxChangeSummary); err != nil {
		return err
	}
	if in.Risk == "" {
		in.Risk = model.ChangeRiskUnknown
	}
	if !slices.Contains(model.ChangeRisks, in.Risk) {
		return refuse(http.StatusBadRequest, "risk must be %s.", model.OrWords(model.ChangeRisks))
	}
	if in.EstimateMinutes < 0 || in.EstimateMinutes > model.MaxChangeEstimate {
		return refuse(http.StatusBadRequest, "estimate_minutes must be 0 to %d.", model.MaxChangeEstimate)
	}
	for what, list := range map[string][]string{"pages": in.Pages, "checks": in.Checks} {
		if len(list) > model.MaxChangePages {
			return refuse(http.StatusBadRequest, "%s may list at most %d items.", what, model.MaxChangePages)
		}
		for _, s := range list {
			if err := checkChangeText("each of "+what, s, model.MaxChangeItem); err != nil {
				return err
			}
		}
	}
	if err := checkChangeURL("pr_url", in.PRURL); err != nil {
		return err
	}
	if err := checkChangeURL("preview_url", in.PreviewURL); err != nil {
		return err
	}
	if in.ClientRef != "" && (len(in.ClientRef) > model.MaxChangeClientRef || !clientRefRe.MatchString(in.ClientRef)) {
		return refuse(http.StatusBadRequest, "client_ref must be letters, digits and . _ : / -, at most %d characters.", model.MaxChangeClientRef)
	}
	if err := checkChangeText("ref", in.Ref, model.MaxChangeRef); err != nil {
		return err
	}
	switch {
	case in.Kind == model.ChangeKindCode && !fullCommitRe.MatchString(in.Commit):
		return refuse(http.StatusBadRequest, "A code change needs commit: the full 40-character commit to put live.")
	case in.Kind != model.ChangeKindCode && (in.Commit != "" || in.Ref != ""):
		return refuse(http.StatusBadRequest, "commit and ref are only for a code change.")
	case in.Kind == model.ChangeKindRollback && in.RollbackTo <= 0:
		return refuse(http.StatusBadRequest, "A rollback needs rollback_to: the number of the live change to put back.")
	case in.Kind != model.ChangeKindRollback && in.RollbackTo != 0:
		return refuse(http.StatusBadRequest, "rollback_to is only for a rollback.")
	}
	return nil
}

// changeClient is the client id a key or a token asks as.
func changeClient(k Key) string {
	if k.ClientID != "" {
		return k.ClientID
	}
	return model.ChangeKeyClientPrefix + k.Name
}

// changeAppRepo is the repository a built app's plan named, or "".
func (g *Gateway) changeAppRepo(a App) string {
	return g.runRepo(a.ID)
}

// runRepo is the repository app id's install plan named, or "" (also
// when the plan cannot be read).
func (g *Gateway) runRepo(id string) string {
	repo, _ := g.planRepo(id)
	return repo
}

// planRepo is the repository app id's install plan named, "" when it has
// no plan or names none, or the error reading it.
func (g *Gateway) planRepo(id string) (string, error) {
	run, err := g.loadRun(id)
	if err != nil {
		return "", err
	}
	if run == nil || run.Plan == nil {
		return "", nil
	}
	for _, st := range run.Plan.Steps {
		if st.Repo != nil && st.Repo.Org != "" && st.Repo.Name != "" {
			return st.Repo.Org + "/" + st.Repo.Name, nil
		}
	}
	return "", nil
}

// RequestChange opens a change for actor. existing is true when the client
// had asked for it before with the same client_ref.
func (g *Gateway) RequestChange(ctx context.Context, actor model.ChangeActor, approverSet, clientID string, in ChangeRequest) (ch model.Change, existing bool, err error) {
	if err := checkChangeRequest(&in); err != nil {
		return model.Change{}, false, err
	}
	if !actor.MayDoKind(in.Kind) {
		return model.Change{}, false, refuse(http.StatusForbidden, "This AI may not ask for a %s change: that needs %s, which it doesn't hold. An admin can add it on the Keys page.", in.Kind, model.KindGrantWords(in.Kind))
	}
	a, err := g.siteApp(ctx, in.App)
	if err != nil {
		return model.Change{}, false, err
	}
	switch {
	case gone(a) || a.State == "removed":
		return model.Change{}, false, refuse(http.StatusConflict, "%s is removed, so there is nothing to change.", a.Name)
	case a.State == "removing":
		return model.Change{}, false, refuse(http.StatusConflict, "%s is being removed, so it takes no new changes. Wait for the removal to finish, which apps.get shows; to use it again, install it again.", a.Name)
	case (in.Kind == model.ChangeKindCode || in.Kind == model.ChangeKindRollback) && a.Template == "":
		return model.Change{}, false, refuse(http.StatusConflict, "%s is a ready-made app: it has no code of its own to change.", a.Name)
	}
	if in.Kind == model.ChangeKindRollback {
		// Never a rollback to an image the registry no longer holds; a
		// registry that does not answer blocks nothing.
		if r, gone := g.goneRelease(ctx, a.ID, in.RollbackTo); gone {
			return model.Change{}, false, refuse(http.StatusConflict, "Change #%d can't be put back: the image of its version (commit %s) was cleaned up from the registry, as older versions are. The newest %d released versions of %s can be rolled back to.",
				in.RollbackTo, r.Commit[:min(12, len(r.Commit))], registrygc.KeepReleases, a.Name)
		}
	}
	if approverSet != model.ChangeApproversAdmins {
		approverSet = model.ChangeApproversAny
	}
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	pol, err := g.ChangePolicy()
	if err != nil {
		return model.Change{}, false, err
	}
	if in.ClientRef != "" {
		old, err := g.store.ChangeByClientRef(clientID, actor.Member, in.ClientRef)
		switch {
		case err == nil && old.Kind == in.Kind && old.AppID == a.ID:
			return old, true, nil
		case err == nil:
			return model.Change{}, false, refuse(http.StatusConflict, "client_ref %s is already change #%d, for another app or kind.", in.ClientRef, old.Number)
		case !errors.Is(err, store.ErrNotFound):
			return model.Change{}, false, asServerError("the changes could not be read", err)
		}
	}
	if in.Kind == model.ChangeKindRollback {
		target, err := g.store.Change(in.RollbackTo)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return model.Change{}, false, refuse(http.StatusNotFound, "There is no change #%d to roll back to.", in.RollbackTo)
		case err != nil:
			return model.Change{}, false, asServerError("the changes could not be read", err)
		case target.AppID != a.ID || target.State != model.ChangeLive || !model.ReleasesWhatRuns(target.Kind):
			return model.Change{}, false, refuse(http.StatusConflict, "Change #%d isn't a live release of %s, so it can't be put back.", in.RollbackTo, a.Name)
		}
	}
	now := g.now()
	ch = model.Change{
		Kind: in.Kind, AppID: a.ID, AppName: a.Name, Commit: in.Commit, Ref: in.Ref,
		Summary: in.Summary, Risk: in.Risk, EstimateMinutes: in.EstimateMinutes, Pages: in.Pages, Checks: in.Checks,
		PreviewURL: in.PreviewURL, PRURL: in.PRURL, ClientID: clientID, ClientRef: in.ClientRef,
		RequestedBy: actor, ApprovalNeeded: !freeRein(actor, pol), ApproverSet: approverSet,
		RollbackOf: in.RollbackTo, OpenedAt: now, Candidates: []model.ChangeCandidate{},
	}
	if ch.Kind == model.ChangeKindCode || ch.Kind == model.ChangeKindRollback {
		ch.Repo = g.changeAppRepo(a)
	}
	err = g.insertChange(&ch, pol, now)
	if errors.Is(err, store.ErrChangeRefTaken) {
		return model.Change{}, false, refuse(http.StatusConflict, "client_ref %s is already taken.", in.ClientRef)
	}
	if err != nil {
		return model.Change{}, false, asServerError("the change could not be saved", err)
	}
	g.kickChanges()
	if ch.State == model.ChangeBuilding {
		// Its builds may have ended already.
		repo, commit := ch.Repo, ch.Commit
		g.goBackground(func() { _ = g.BuildEnded(context.WithoutCancel(ctx), repo, commit) })
	}
	return ch, false, nil
}

// insertChange saves ch, new, under the queue's lock: building when its
// kind builds, else ready (approved at once for free rein); the older
// changes of its app and group still waiting are superseded.
func (g *Gateway) insertChange(ch *model.Change, pol model.ChangePolicy, now time.Time) error {
	actor := ch.RequestedBy
	opened := model.ChangeEvent{At: now, What: model.ChangeEventOpened, Actor: &actor, Detail: ch.Summary}
	var auto *model.ChangeEvent
	if model.ChangeKindRules[ch.Kind].Builds {
		ch.State, ch.StateReason = model.ChangeBuilding, fmt.Sprintf("Waits for the build of %s.", shortCommit(ch.Commit))
	} else {
		auto = ready(ch, pol, now)
	}
	older, err := g.store.ListChanges(store.ChangeFilter{AppID: ch.AppID, States: []model.ChangeState{model.ChangeBuilding, model.ChangeWaitingApproval}})
	if err != nil {
		return err
	}
	return g.store.Changes(func(tx *store.ChangeTx) error {
		if err := tx.Insert(ch); err != nil {
			return err
		}
		opened.Change = ch.Number
		if err := tx.Event(opened); err != nil {
			return err
		}
		if auto != nil {
			auto.Change = ch.Number
			if err := tx.Event(*auto); err != nil {
				return err
			}
		}
		group := model.SupersedeGroup(*ch)
		for _, o := range older {
			if group == "" || model.SupersedeGroup(o) != group {
				continue
			}
			if err := supersede(tx, o, ch.Number, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// shortCommit is a commit's first 12 characters.
func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}

// ready moves a change that has all it needs on: waiting for approval, or,
// for a requester with free rein, approved and scheduled. It returns the
// auto-approval's event, or nil.
func ready(ch *model.Change, pol model.ChangePolicy, now time.Time) *model.ChangeEvent {
	ch.ReadyAt = now
	if ch.ApprovalNeeded {
		ch.State = model.ChangeWaitingApproval
		ch.StateReason = "Waits for approval by an admin or an approver."
		if ch.ApproverSet == model.ChangeApproversAdmins {
			ch.StateReason = "Waits for approval by an admin."
		}
		return nil
	}
	by := ch.RequestedBy
	ch.DecidedBy, ch.DecidedAt = &by, now
	ch.DecisionNote = "Approved automatically: whoever asked for it acts as an admin."
	schedule(ch, pol, now)
	return &model.ChangeEvent{At: now, What: model.ChangeEventAutoApproved, Actor: &by, Detail: ch.DecisionNote}
}

// schedule makes an approved change scheduled, with when it goes live.
func schedule(ch *model.Change, pol model.ChangePolicy, now time.Time) {
	ch.State = model.ChangeScheduled
	at, err := liveTimeOf(ch.Kind, pol, now)
	if err != nil {
		ch.GoesLiveAt, ch.StateReason = time.Time{}, "Approved, but "+err.Error()+"."
		return
	}
	ch.GoesLiveAt = at
	if !at.After(now) {
		ch.StateReason = "Approved; goes live now."
		return
	}
	if !model.ChangeKindRules[ch.Kind].SkipsFreezes {
		if _, end, ok := FreezeAt(pol, now); ok {
			ch.StateReason = model.ChangeFreezeWait + " (" + liveTimeWords(end, pol, now) + "), then goes live at " + liveTimeWords(at, pol, now) + "."
			return
		}
	}
	ch.StateReason = "Approved; goes live at " + liveTimeWords(at, pol, now) + "."
}

// liveTimeWords is t in the policy's zone, as people read it; with its
// year when that is not now's.
func liveTimeWords(t time.Time, pol model.ChangePolicy, now time.Time) string {
	loc, err := policyZone(pol)
	if err != nil {
		loc = time.UTC
	}
	layout := "Mon 2 Jan 15:04"
	if t.In(loc).Year() != now.In(loc).Year() {
		layout = "Mon 2 Jan 2006 15:04"
	}
	return t.In(loc).Format(layout) + " " + loc.String()
}

// supersede ends o, replaced by change by.
func supersede(tx *store.ChangeTx, o model.Change, by int64, now time.Time) error {
	from := o.State
	o.State, o.SupersededBy, o.EndedAt = model.ChangeSuperseded, by, now
	o.StateReason = fmt.Sprintf("Replaced by change #%d.", by)
	if err := tx.Update(o, from); err != nil {
		return err
	}
	return tx.Event(model.ChangeEvent{Change: o.Number, At: now, What: model.ChangeEventSuperseded, Detail: o.StateReason})
}

// --- candidates (the builds, phase 1b) ---

// OfferCandidates gives the open code changes for repo at commit their
// built and scanned components: one blocked or failed scan fails the
// change; all passed makes it ready for approval.
func (g *Gateway) OfferCandidates(ctx context.Context, repo, commit string, cands []model.ChangeCandidate) error {
	return g.offerCandidates(ctx, repo, commit, cands, nil)
}

// offerCandidates gives the code changes building repo at commit cands.
// With expect nil the candidates are the commit's whole build (the build
// queue's own, which waits for every component); else a change waits until
// every component in expect has reported, or model.ChangeJoinWindow has
// passed since its first report (checkBuilding).
func (g *Gateway) offerCandidates(ctx context.Context, repo, commit string, cands []model.ChangeCandidate, expect []string) error {
	if len(cands) == 0 {
		return refuse(http.StatusBadRequest, "no candidates were given")
	}
	for _, c := range cands {
		if c.Image == "" || c.Digest == "" || !slices.Contains([]string{model.ChangeScanPassed, model.ChangeScanBlocked, model.ChangeScanError}, c.Scan) {
			return refuse(http.StatusBadRequest, "each candidate needs image, digest and scan (passed, blocked or error)")
		}
	}
	return g.changesOfCommit(repo, commit, func(tx *store.ChangeTx, ch model.Change, pol model.ChangePolicy, now time.Time) error {
		if err := tx.PutCandidates(ch.Number, cands); err != nil {
			return err
		}
		detail := make([]string, len(cands))
		for i, c := range cands {
			detail[i] = c.Component + ": " + c.Scan
		}
		if err := tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventCandidates, Detail: strings.Join(detail, ", ")}); err != nil {
			return err
		}
		for _, c := range cands {
			if c.Scan != model.ChangeScanPassed {
				g.chg.forgetJoin(ch.Number)
				return fail(tx, ch, now, fmt.Sprintf("The scan of %s didn't pass (%s), so it can't go live.", cmp.Or(c.Component, "the image"), scanWords(c.Scan)))
			}
		}
		if expect != nil {
			full, err := tx.Get(ch.Number)
			if err != nil {
				return err
			}
			if !g.chg.joined(ch.Number, full.Candidates, expect, now) {
				return nil // more components still to report
			}
		}
		return readyBuilt(tx, ch, pol, now)
	})
}

// readyBuilt makes building change ch, built, ready for approval.
func readyBuilt(tx *store.ChangeTx, ch model.Change, pol model.ChangePolicy, now time.Time) error {
	auto := ready(&ch, pol, now)
	if err := tx.Update(ch, model.ChangeBuilding); err != nil {
		return err
	}
	if err := tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventReady, Detail: ch.StateReason}); err != nil {
		return err
	}
	if auto != nil {
		auto.Change = ch.Number
		return tx.Event(*auto)
	}
	return nil
}

// joined reports whether change n, with cands so far, has every component
// in expect, or has waited model.ChangeJoinWindow since its first report.
func (c *changeState) joined(n int64, cands []model.ChangeCandidate, expect []string, now time.Time) bool {
	have := map[string]bool{}
	for _, cd := range cands {
		have[cd.Component] = true
	}
	all := true
	for _, e := range expect {
		all = all && have[e]
	}
	c.joinMu.Lock()
	defer c.joinMu.Unlock()
	since, ok := c.joinSince[n]
	if !ok {
		since = now
		c.joinSince[n] = now
	}
	if all || !now.Before(since.Add(model.ChangeJoinWindow)) {
		delete(c.joinSince, n)
		return true
	}
	return false
}

// forgetJoin drops change n's wait for its other components.
func (c *changeState) forgetJoin(n int64) {
	c.joinMu.Lock()
	defer c.joinMu.Unlock()
	delete(c.joinSince, n)
}

// joinDue reports whether change n waited for its other components for
// model.ChangeJoinWindow already.
func (c *changeState) joinDue(n int64, now time.Time) bool {
	c.joinMu.Lock()
	defer c.joinMu.Unlock()
	since, ok := c.joinSince[n]
	return ok && !now.Before(since.Add(model.ChangeJoinWindow))
}

// FailBuild fails the open code changes for repo at commit: their build
// did not finish.
func (g *Gateway) FailBuild(ctx context.Context, repo, commit, why string) error {
	return g.changesOfCommit(repo, commit, func(tx *store.ChangeTx, ch model.Change, _ model.ChangePolicy, now time.Time) error {
		return fail(tx, ch, now, "The build didn't finish: "+why)
	})
}

// scanWords is a candidate's scan result in a customer's words.
func scanWords(scan string) string {
	switch scan {
	case model.ChangeScanBlocked:
		return "the security policy blocks it"
	case model.ChangeScanError:
		return "it couldn't be scanned"
	}
	return scan
}

// changesOfCommit runs fn on each code change building repo at commit.
func (g *Gateway) changesOfCommit(repo, commit string, fn func(*store.ChangeTx, model.Change, model.ChangePolicy, time.Time) error) error {
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	pol, err := g.ChangePolicy()
	if err != nil {
		return err
	}
	list, err := g.store.ListChanges(store.ChangeFilter{States: []model.ChangeState{model.ChangeBuilding}, Repo: repo, Commit: commit})
	if err != nil {
		return asServerError("the changes could not be read", err)
	}
	now := g.now()
	err = g.store.Changes(func(tx *store.ChangeTx) error {
		for _, ch := range list {
			if err := fn(tx, ch, pol, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return asServerError("the changes could not be saved", err)
	}
	g.kickChanges()
	return nil
}

// fail ends ch as failed.
func fail(tx *store.ChangeTx, ch model.Change, now time.Time, why string) error {
	from := ch.State
	ch.State, ch.EndedAt, ch.Error, ch.StateReason = model.ChangeFailed, now, why, why
	if err := tx.Update(ch, from); err != nil {
		return err
	}
	return tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventFailed, Detail: why})
}

// --- decisions ---

// decide runs one decision on change n under the queue's lock: check says
// whether actor may, and apply changes the change and names its event.
func (g *Gateway) decide(n int64, actor model.ChangeActor, check func(model.Change, model.ChangePolicy, time.Time) error, apply func(*model.Change, model.ChangePolicy, time.Time) model.ChangeEvent) (model.Change, error) {
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	ch, err := g.store.Change(n)
	if errors.Is(err, store.ErrNotFound) {
		return model.Change{}, refuse(http.StatusNotFound, "There is no change #%d.", n)
	}
	if err != nil {
		return model.Change{}, asServerError("the change could not be read", err)
	}
	pol, err := g.ChangePolicy()
	if err != nil {
		return model.Change{}, err
	}
	now := g.now()
	if err := check(ch, pol, now); err != nil {
		return model.Change{}, err
	}
	from := ch.State
	ev := apply(&ch, pol, now)
	ev.Change, ev.At, ev.Actor = ch.Number, now, &actor
	err = g.store.Changes(func(tx *store.ChangeTx) error {
		if err := tx.Update(ch, from); err != nil {
			return err
		}
		if err := tx.Event(ev); err != nil {
			return err
		}
		if ch.State == model.ChangeGoingLive {
			return supersedeOlder(tx, ch, now)
		}
		return nil
	})
	if errors.Is(err, store.ErrChangeMoved) {
		return model.Change{}, refuse(http.StatusConflict, "Change #%d moved on while you asked: another decision or its release came first, so nothing was done. Read it again with changes.get, then decide.", n)
	}
	if err != nil {
		return model.Change{}, asServerError("the change could not be saved", err)
	}
	g.kickChanges()
	return ch, nil
}

// ApproveChange approves change n: it is scheduled for the next window
// open to it.
func (g *Gateway) ApproveChange(ctx context.Context, actor model.ChangeActor, n int64, note string) (model.Change, error) {
	if err := checkChangeText("note", note, model.MaxChangeSummary); err != nil {
		return model.Change{}, err
	}
	return g.decide(n, actor, func(ch model.Change, pol model.ChangePolicy, _ time.Time) error {
		return mayApprove(actor, ch, pol)
	}, func(ch *model.Change, pol model.ChangePolicy, now time.Time) model.ChangeEvent {
		by := actor
		ch.DecidedBy, ch.DecidedAt, ch.DecisionNote = &by, now, note
		schedule(ch, pol, now)
		return model.ChangeEvent{What: model.ChangeEventApproved, Detail: note}
	})
}

// DeclineChange declines change n, with the reason the requester reads.
func (g *Gateway) DeclineChange(ctx context.Context, actor model.ChangeActor, n int64, reason string) (model.Change, error) {
	if strings.TrimSpace(reason) == "" {
		return model.Change{}, refuse(http.StatusBadRequest, "A decline needs a reason: whoever asked reads it.")
	}
	if err := checkChangeText("reason", reason, model.MaxChangeSummary); err != nil {
		return model.Change{}, err
	}
	return g.decide(n, actor, func(ch model.Change, pol model.ChangePolicy, _ time.Time) error {
		return mayApprove(actor, ch, pol)
	}, func(ch *model.Change, _ model.ChangePolicy, now time.Time) model.ChangeEvent {
		by := actor
		ch.State, ch.DecidedBy, ch.DecidedAt, ch.EndedAt = model.ChangeDeclined, &by, now, now
		ch.DecisionNote, ch.StateReason = reason, "Declined: "+reason
		return model.ChangeEvent{What: model.ChangeEventDeclined, Detail: reason}
	})
}

// CancelChange withdraws change n.
func (g *Gateway) CancelChange(ctx context.Context, actor model.ChangeActor, n int64) (model.Change, error) {
	return g.decide(n, actor, func(ch model.Change, pol model.ChangePolicy, _ time.Time) error {
		return mayCancel(actor, ch, pol)
	}, func(ch *model.Change, _ model.ChangePolicy, now time.Time) model.ChangeEvent {
		ch.State, ch.EndedAt, ch.StateReason = model.ChangeCancelled, now, "Cancelled."
		return model.ChangeEvent{What: model.ChangeEventCancelled}
	})
}

// GoLiveNow puts approved change n live at once, outside a window: an
// admin's call, refused during a freeze. Its approval is checked again
// first, as at any go-live.
func (g *Gateway) GoLiveNow(ctx context.Context, actor model.ChangeActor, n int64) (model.Change, error) {
	var lost error
	ch, err := g.decide(n, actor, func(ch model.Change, pol model.ChangePolicy, now time.Time) error {
		var frozen *model.ChangeFreeze
		if f, _, ok := FreezeAt(pol, now); ok {
			frozen = &f
		}
		if err := mayGoLiveNow(actor, ch, pol, frozen); err != nil {
			return err
		}
		decider, err := g.currentDecider(ch, pol)
		if err == nil {
			err = stillApproved(ch, decider, pol)
		}
		lost = err
		return nil
	}, func(ch *model.Change, _ model.ChangePolicy, now time.Time) model.ChangeEvent {
		if lost != nil {
			approvalLost(ch, now, lost)
			return model.ChangeEvent{What: model.ChangeEventApprovalLost, Detail: ch.StateReason}
		}
		goingLive(ch, now)
		return model.ChangeEvent{What: model.ChangeEventGoLiveNow, Detail: "Put live now, outside a window."}
	})
	if err == nil && lost != nil {
		return ch, refuse(http.StatusConflict, "Change #%d can't go live: %s.", n, sentenceOf(lost))
	}
	return ch, err
}

// approvalLost puts ch back to waiting for approval, saying why.
func approvalLost(ch *model.Change, now time.Time, why error) {
	ch.State, ch.ApprovalNeeded, ch.DecidedBy, ch.DecidedAt, ch.GoesLiveAt, ch.ReadyAt = model.ChangeWaitingApproval, true, nil, time.Time{}, time.Time{}, now
	ch.DecisionNote = ""
	ch.StateReason = "Waits for approval again: " + strings.TrimSuffix(sentenceOf(why), ".") + "."
}

// goingLive marks ch going live.
func goingLive(ch *model.Change, now time.Time) {
	ch.State, ch.GoingLiveAt, ch.StateReason = model.ChangeGoingLive, now, "Going live."
}

// currentDecider is whoever approved ch (its requester, for free rein), as
// they stand now under pol: a key is read again by its row, so one that
// was revoked or expired (or a new key given its name) approves nothing.
func (g *Gateway) currentDecider(ch model.Change, pol model.ChangePolicy) (model.ChangeActor, error) {
	if ch.DecidedBy == nil {
		return model.ChangeActor{}, errors.New("no one approved it")
	}
	d := *ch.DecidedBy
	if d.Key == "" || d.Client != "" {
		return d, nil
	}
	k, err := g.store.ActiveKey(d.Key)
	if errors.Is(err, store.ErrNotFound) || err == nil && (k.ID != d.KeyID || !k.ExpiresAt.IsZero() && !g.now().Before(k.ExpiresAt)) {
		return model.ChangeActor{}, fmt.Errorf("the key %s that approved it was revoked", d.Key)
	}
	if err != nil {
		return model.ChangeActor{}, err
	}
	return keyActor(k, ch.AppName, pol), nil
}

// --- the scheduler ---

// changesTick moves the queue on once: expiries, new go-live times, the
// approval check at go-live, and the releases of changes going live. A
// policy that cannot be read moves nothing.
func (g *Gateway) changesTick(ctx context.Context) {
	g.baselineTick(ctx)
	g.checkBuilding(ctx)
	for _, ch := range g.advanceUnderLock(ctx) {
		g.goBackground(func() {
			obs.Safely(ctx, "the release of a change", func() { g.release(ctx, ch) })
		})
	}
	g.sweepHeld(ctx)
	g.clearRemovals(ctx)
	g.sweepHeldValues(ctx)
	g.retrySyncs(ctx)
	g.outsideTick(ctx)
}

// advanceUnderLock reads the policy and moves the queue on, under the
// queue's lock; it returns the changes whose release must start.
func (g *Gateway) advanceUnderLock(ctx context.Context) []model.Change {
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	pol, err := g.ChangePolicy()
	if err != nil {
		g.changeLog().WarnContext(ctx, "changes: the change policy could not be read; nothing moves until it can", "err", err.Error())
		return nil
	}
	release, err := g.advanceChanges(pol, g.now())
	if err != nil {
		g.changeLog().WarnContext(ctx, "changes: the queue could not be moved on", "err", err.Error())
	}
	return release
}

// advanceChanges is one pass over the open changes, under the queue's
// lock. It returns the changes going live whose release must start.
func (g *Gateway) advanceChanges(pol model.ChangePolicy, now time.Time) ([]model.Change, error) {
	open, err := g.store.ListChanges(store.ChangeFilter{Open: true})
	if err != nil {
		return nil, err
	}
	sort.Slice(open, func(i, j int) bool { return open[i].Number < open[j].Number })
	// First what each change needs, reading the store (never inside the
	// transaction: the store has one connection), then all of it at once.
	var steps []func(*store.ChangeTx) error
	var due, release []model.Change
	lost := map[int64]error{}
	for _, ch := range open {
		switch ch.State {
		case model.ChangeBuilding:
			if now.Sub(ch.OpenedAt) > model.ChangeAwaitMaxAge {
				steps = append(steps, func(tx *store.ChangeTx) error { return expire(tx, ch, now, "Its build didn't come in time.") })
			}
		case model.ChangeWaitingApproval:
			since := ch.ReadyAt
			if since.IsZero() {
				since = ch.OpenedAt
			}
			if now.Sub(since) > model.ChangeAwaitMaxAge {
				steps = append(steps, func(tx *store.ChangeTx) error { return expire(tx, ch, now, "No one approved it in time.") })
			}
		case model.ChangeGoingLive:
			// The time out counts from when this process started its
			// release: after a restart, a change going live is released
			// again (the Releaser is idempotent) before it can fail.
			started, ok := g.chg.started[ch.Number]
			switch {
			case !ok:
				release = append(release, ch)
			case now.Sub(started) > model.ChangeLiveTimeout:
				why := fmt.Sprintf("It didn't go live within %d minutes; what ran before still runs.", int(model.ChangeLiveTimeout.Minutes()))
				if g.chg.busy[ch.Number] {
					why = fmt.Sprintf("Another request for this app was still waiting or running after %d minutes, so this change's request never ran; what ran before still runs. Ask again once that one has finished.", int(model.ChangeLiveTimeout.Minutes()))
				}
				delete(g.chg.busy, ch.Number)
				delete(g.chg.started, ch.Number)
				steps = append(steps, func(tx *store.ChangeTx) error { return fail(tx, ch, now, why) })
			case !g.chg.releasing[ch.Number]:
				release = append(release, ch)
			}
		case model.ChangeScheduled:
			if now.Sub(ch.DecidedAt) > model.ChangeScheduledMaxAge {
				steps = append(steps, func(tx *store.ChangeTx) error {
					return expire(tx, ch, now, "It was approved but couldn't go live in time.")
				})
				continue
			}
			was := ch
			schedule(&ch, pol, now)
			if !ch.GoesLiveAt.IsZero() && !ch.GoesLiveAt.After(now) {
				decider, err := g.currentDecider(ch, pol)
				if err == nil {
					err = stillApproved(ch, decider, pol)
				}
				lost[ch.Number] = err
				due = append(due, ch)
				continue
			}
			if ch.StateReason != was.StateReason || !ch.GoesLiveAt.Equal(was.GoesLiveAt) {
				steps = append(steps, func(tx *store.ChangeTx) error { return tx.Update(ch, model.ChangeScheduled) })
			}
		}
	}
	var going []model.Change
	err = g.store.Changes(func(tx *store.ChangeTx) error {
		for _, step := range steps {
			if err := step(tx); err != nil {
				return err
			}
		}
		var err error
		going, err = dueToGo(tx, due, lost, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	release = append(release, going...)
	for _, ch := range release {
		g.chg.releasing[ch.Number] = true
		if _, ok := g.chg.started[ch.Number]; !ok {
			g.chg.started[ch.Number] = now
		}
	}
	return release, nil
}

// dueToGo takes the changes due now: one whose approval was lost (by
// number in lost) goes back to waiting; of the others of one group for one
// app, the newest goes live and the older are superseded. It returns the
// ones going live.
func dueToGo(tx *store.ChangeTx, due []model.Change, lost map[int64]error, now time.Time) ([]model.Change, error) {
	var ok []model.Change
	for _, ch := range due {
		if why := lost[ch.Number]; why != nil {
			approvalLost(&ch, now, why)
			if err := tx.Update(ch, model.ChangeScheduled); err != nil {
				return nil, err
			}
			if err := tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventApprovalLost, Detail: ch.StateReason}); err != nil {
				return nil, err
			}
			continue
		}
		ok = append(ok, ch)
	}
	newest := map[string]int64{}
	for _, ch := range ok {
		if grp := model.SupersedeGroup(ch); grp != "" {
			if k := ch.AppID + "/" + grp; ch.Number > newest[k] {
				newest[k] = ch.Number
			}
		}
	}
	var going []model.Change
	for _, ch := range ok {
		if grp := model.SupersedeGroup(ch); grp != "" {
			if n := newest[ch.AppID+"/"+grp]; n != ch.Number {
				if err := supersede(tx, ch, n, now); err != nil {
					return nil, err
				}
				continue
			}
		}
		going = append(going, ch)
	}
	for i := range going {
		if err := startGoingLive(tx, &going[i], model.ChangeEvent{What: model.ChangeEventGoingLive}, now); err != nil {
			return nil, err
		}
	}
	return going, nil
}

// startGoingLive marks a scheduled ch going live with event ev, and
// supersedes the older changes still waiting in its group, so none of them
// goes live after it.
func startGoingLive(tx *store.ChangeTx, ch *model.Change, ev model.ChangeEvent, now time.Time) error {
	goingLive(ch, now)
	if err := tx.Update(*ch, model.ChangeScheduled); err != nil {
		return err
	}
	ev.Change, ev.At = ch.Number, now
	if err := tx.Event(ev); err != nil {
		return err
	}
	return supersedeOlder(tx, *ch, now)
}

// expire ends ch as expired.
func expire(tx *store.ChangeTx, ch model.Change, now time.Time, why string) error {
	from := ch.State
	ch.State, ch.EndedAt, ch.StateReason = model.ChangeExpired, now, "Expired: "+why
	if err := tx.Update(ch, from); err != nil {
		return err
	}
	return tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventExpired, Detail: why})
}

// release puts a change going live live through the Releaser, and records
// how it went. A rollback that went live marks the releases after the one
// it put back rolled back.
func (g *Gateway) release(ctx context.Context, ch model.Change) {
	rctx, cancel := context.WithTimeout(ctx, model.ChangeLiveTimeout)
	rerr := g.chg.releaser.Release(rctx, ch)
	cancel()
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	delete(g.chg.releasing, ch.Number)
	if rerr != nil && ctx.Err() != nil {
		return // shutting down: the next start releases it again
	}
	if errors.Is(rerr, errReleaseBusy) {
		// Still going live: the next tick tries again, and the time out
		// counts from the first try.
		if !g.chg.busy[ch.Number] {
			g.chg.busy[ch.Number] = true
			g.changeLog().InfoContext(ctx, "changes: a held request waits for another request of its app", "change", ch.Number)
		}
		return
	}
	delete(g.chg.busy, ch.Number)
	delete(g.chg.started, ch.Number)
	now := g.now()
	err := g.store.Changes(func(tx *store.ChangeTx) error {
		cur, err := tx.Get(ch.Number)
		if err != nil || cur.State != model.ChangeGoingLive {
			return err // it timed out meanwhile
		}
		var over errReleaseOvertaken
		if errors.As(rerr, &over) {
			cur.State, cur.EndedAt, cur.StateReason = model.ChangeSuperseded, now, over.why
			if err := tx.Update(cur, model.ChangeGoingLive); err != nil {
				return err
			}
			return tx.Event(model.ChangeEvent{Change: cur.Number, At: now, What: model.ChangeEventSuperseded, Detail: over.why})
		}
		if rerr != nil {
			return fail(tx, cur, now, "It didn't go live: "+strings.TrimSuffix(sentenceOf(rerr), ".")+".")
		}
		return wentLive(tx, cur, now)
	})
	if err != nil {
		g.changeLog().WarnContext(ctx, "changes: how a release went could not be saved", "change", ch.Number, "err", err.Error())
	}
}

// supersedeOlder ends the changes of cur's app and supersede group with a
// lower number that are still waiting (for a build, for approval or for a
// window): cur goes live, so they would put back what it replaces.
func supersedeOlder(tx *store.ChangeTx, cur model.Change, now time.Time) error {
	group := model.SupersedeGroup(cur)
	if group == "" {
		return nil
	}
	open, err := tx.List(store.ChangeFilter{AppID: cur.AppID, States: []model.ChangeState{model.ChangeBuilding, model.ChangeWaitingApproval, model.ChangeScheduled}})
	if err != nil {
		return err
	}
	for _, o := range open {
		if o.Number < cur.Number && model.SupersedeGroup(o) == group {
			if err := supersede(tx, o, cur.Number, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// wentLive records cur live, and supersedes the older changes still
// waiting in its group; for a rollback, the live releases after the one it
// put back are rolled back.
func wentLive(tx *store.ChangeTx, cur model.Change, now time.Time) error {
	cur.State, cur.LiveAt, cur.StateReason = model.ChangeLive, now, "Live."
	if err := tx.Update(cur, model.ChangeGoingLive); err != nil {
		return err
	}
	if err := tx.Event(model.ChangeEvent{Change: cur.Number, At: now, What: model.ChangeEventLive}); err != nil {
		return err
	}
	if err := supersedeOlder(tx, cur, now); err != nil {
		return err
	}
	if cur.Kind != model.ChangeKindRollback {
		return nil
	}
	later, err := tx.List(store.ChangeFilter{AppID: cur.AppID, States: []model.ChangeState{model.ChangeLive}})
	if err != nil {
		return err
	}
	for _, l := range later {
		if l.Number <= cur.RollbackOf || l.Number >= cur.Number || !model.ReleasesWhatRuns(l.Kind) {
			continue
		}
		l.State, l.RolledBackAt = model.ChangeRolledBack, now
		l.StateReason = fmt.Sprintf("Rolled back by change #%d.", cur.Number)
		if err := tx.Update(l, model.ChangeLive); err != nil {
			return err
		}
		if err := tx.Event(model.ChangeEvent{Change: l.Number, At: now, What: model.ChangeEventRolledBack, Detail: l.StateReason}); err != nil {
			return err
		}
	}
	return nil
}
