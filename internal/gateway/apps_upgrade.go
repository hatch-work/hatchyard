package gateway

// Upgrading an app to a newer revision of its recipe.
//
// An app record holds the recipe revision it runs (RecipeVersion,
// RecipeRevision, RecipeSHA256), and the engine deploys only a recipe whose
// bytes match that digest. When Hatchyard is updated, its built-in catalog
// may carry a newer revision; UpgradeApp is the one way an app moves to it:
//
//  1. The operator (the console, or hatchyard app upgrade) asks. The request
//     names no recipe bytes: the newer revision is always the one built into
//     this gateway, and the caller's expected version and digest must match
//     it. checkUpgrade holds the rules.
//  2. The record keeps the revision it runs and notes the one it is moving
//     to (UpgradeTo); an upgrade request carrying that digest is queued.
//  3. The agent backs the app up first (refusing when upgrade.backup says
//     the backup must succeed), deploys the new revision blue/green or
//     recreate, and reports the result with the digest it deployed.
//  4. Only the agent's report that the app runs the new revision moves
//     the record to it. A failure, or a request that ends without that
//     report, clears UpgradeTo: the record stays on the old revision.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// maxUpgradeTo is the longest version an upgrade request may name.
const maxUpgradeTo = 64

// checkUpgrade decides whether app a may move to to, the revision of its
// recipe built into this gateway, given what the caller expects (in). It
// returns nil only when to is strictly newer by the catalog's rules
// (recipes.CompareRevision: version as dotted numbers, then revision) and
// matches what the caller asked for. The same version and revision with
// other bytes is refused as tampering, never treated as an update.
func checkUpgrade(a App, to AppRevision, in AppUpgradeInput) error {
	if a.Template != "" {
		return refuse(http.StatusBadRequest, "%s is a template install; its parts are not upgraded this way", a.Name)
	}
	if in.SHA256 != "" {
		want := strings.ToLower(strings.TrimSpace(in.SHA256))
		if !sha256Re.MatchString(want) {
			return refuse(http.StatusBadRequest, "sha256 must be the recipe's SHA-256 as 64 hex characters")
		}
		if want != to.SHA256 {
			return refuse(http.StatusConflict, "the recipe asked for is not the %s recipe built into this Hatchyard (version %s, revision %d), so nothing was changed. An app can only be upgraded to a recipe this Hatchyard ships; if the console offered it, update Hatchyard on the box to the console's version", a.Recipe, to.Version, to.Revision)
		}
	}
	if in.To != "" {
		v := strings.TrimSpace(in.To)
		if len(v) > maxUpgradeTo || !sameVersion(v, to.Version) {
			return refuse(http.StatusConflict, "this Hatchyard carries %s version %s, not %q; update Hatchyard on the box to get a newer one, or upgrade to %s", a.Recipe, to.Version, capText(v, maxUpgradeTo), to.Version)
		}
	}
	switch recipes.CompareRevision(to.Version, to.Revision, a.RecipeVersion, a.RecipeRevision) {
	case 1:
		return nil
	case 0:
		if a.RecipeSHA256 != to.SHA256 {
			return refuse(http.StatusConflict, "app %s is recorded with %s version %s revision %d, the same as the recipe built into this Hatchyard, but with other contents. That means the recipe or the record was changed, so nothing is upgraded. Check where this Hatchyard came from", a.Name, a.Recipe, to.Version, to.Revision)
		}
		return refuse(http.StatusConflict, "app %s already runs %s version %s revision %d, the newest this Hatchyard carries", a.Name, a.Recipe, to.Version, to.Revision)
	}
	return refuse(http.StatusConflict, "app %s runs %s version %s revision %d, which is newer than the version %s revision %d this Hatchyard carries; Hatchyard does not move an app back to an older revision. Update Hatchyard on the box", a.Name, a.Recipe, a.RecipeVersion, a.RecipeRevision, to.Version, to.Revision)
}

// markWithdrawn sets a.Withdrawn when the revision a runs is marked
// withdrawn in the recipes built into this gateway (catalog spec 2.8),
// with the built-in revision to upgrade to. It reads the marks of the
// app's own recipe: a dependency's revision is withdrawn by marking each
// revision of the recipes that shipped it too.
func (g *Gateway) markWithdrawn(a *App) {
	a.Withdrawn = nil
	a.NotInCatalog = false
	if a.Template != "" {
		return
	}
	r, ok := g.recipes[a.Recipe]
	if !ok {
		a.NotInCatalog = true
		return
	}
	if a.RecipeVersion == "" {
		return
	}
	w := recipes.FindWithdrawal(r.Withdrawn, a.RecipeVersion, a.RecipeRevision)
	if w == nil {
		return
	}
	to := AppRevision{Version: r.Version, Revision: r.Revision}
	to.SHA256, _ = recipes.Digest(g.recipeFS, r.Name) // empty if it cannot be read; the upgrade says why
	a.Withdrawn = &AppWithdrawn{Version: a.RecipeVersion, Revision: a.RecipeRevision, Date: w.Date, Reason: w.Reason, Action: w.Action, UpgradeTo: to}
}

// sameVersion reports whether two versions are the same: equal, or equal
// as dotted numbers ("1.2" and "1.2.0").
func sameVersion(a, b string) bool {
	if a == b {
		return true
	}
	va, okA := recipes.ParseVersion(a)
	vb, okB := recipes.ParseVersion(b)
	return okA && okB && recipes.CompareVersions(va, vb) == 0
}

// upgradeStates are the states an app may be upgraded from: on the box,
// running, asleep (the agent starts it first), waiting for its setup, or
// failed (an upgrade may be the fix).
var upgradeStates = map[string]bool{"running": true, "sleeping": true, "starting": true, "needs-setup": true, "failed": true}

// UpgradeApp queues the upgrade of app id to the revision of its recipe
// built into this gateway; see the top of this file. The record moves to
// the new revision only when the agent reports the upgrade done.
func (g *Gateway) UpgradeApp(ctx context.Context, keyName, id string, in AppUpgradeInput) (AppUpgrade, error) {
	if !appIDRe.MatchString(id) {
		return AppUpgrade{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	g.appsMu.Lock()
	defer g.appsMu.Unlock()
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return AppUpgrade{}, err
	}
	refused := func(err error) (AppUpgrade, error) {
		g.audit(ctx, keyName, "apps.upgrade", fmt.Sprintf(`{"app":%q,"name":%q,"to":%q}`, a.ID, a.Name, capText(in.To, maxUpgradeTo)), StatusRefused, err.Error())
		return AppUpgrade{}, err
	}
	if err := g.refuseHeld(); err != nil {
		return refused(err)
	}
	if a.State == "stopped" {
		// The upgrade's deploy sets the workloads' replicas and waits for
		// them: it would start the app behind the stop.
		return refused(refuseFor(ReasonAppStopped, http.StatusConflict, "%s is stopped. Start it first, then upgrade it.", a.Name))
	}
	if a.Template != "" {
		return refused(checkUpgrade(a, AppRevision{}, in))
	}
	r, ok := g.recipes[a.Recipe]
	if !ok {
		return refused(notInCatalog(a))
	}
	digest, err := recipes.Digest(g.recipeFS, r.Name)
	if err != nil {
		return AppUpgrade{}, fmt.Errorf("the recipe could not be read: %w", err)
	}
	to := AppRevision{Version: r.Version, Revision: r.Revision, SHA256: digest}
	if err := checkUpgrade(a, to, in); err != nil {
		return refused(err)
	}
	if !upgradeStates[a.State] {
		what := "is " + a.State
		switch a.State {
		case "new":
			what = "is not installed yet"
		case "installing", "removing":
			what = "has a request running; wait for it to finish"
		}
		return refused(refuse(http.StatusConflict, "app %s %s, so it cannot be upgraded now", a.Name, what))
	}
	if err := recipes.CheckInputs(r, a.Size, a.Config); err != nil {
		return refused(refuse(http.StatusBadRequest, "version %s revision %d of %s does not take app %s's settings: %s", to.Version, to.Revision, a.Recipe, a.Name, sentenceOf(err)))
	}
	from := AppRevision{Version: a.RecipeVersion, Revision: a.RecipeRevision, SHA256: a.RecipeSHA256}
	prev := a.UpgradeTo
	if err := g.setUpgradeTo(id, prev, &to); err != nil {
		if errors.Is(err, errUpgradeMoved) {
			return refused(refuse(http.StatusConflict, "app %s changed while the upgrade was being queued; try again", a.Name))
		}
		return AppUpgrade{}, err
	}
	req, err := g.queueInstall(ctx, keyName, InstallInput{Kind: "recipe", Action: "upgrade", App: id, RequestedBy: in.RequestedBy}, &to)
	if err != nil {
		// Nothing was queued: put the record back as it was.
		if cerr := g.setUpgradeTo(id, &to, prev); cerr != nil && !errors.Is(cerr, errUpgradeMoved) {
			return AppUpgrade{}, fmt.Errorf("the upgrade was not queued (%s), and the record could not be put back: %w", err.Error(), cerr)
		}
		return refused(err)
	}
	a, err = g.GetApp(ctx, id)
	if err != nil {
		return AppUpgrade{}, err
	}
	g.audit(ctx, keyName, "apps.upgrade", fmt.Sprintf(`{"app":%q,"name":%q,"request":%q,"from":"%s r%d","to":"%s r%d","to_sha256":%q}`,
		a.ID, a.Name, req.ID, from.Version, from.Revision, to.Version, to.Revision, to.SHA256), StatusOK, "")
	return AppUpgrade{App: a, Request: req, From: from, To: to, Notes: r.Upgrade.Notes, Strategy: r.Strategy(), BackupRequired: r.Upgrade.Backup}, nil
}

// setUpgradeTo replaces the app's open upgrade with to (nil: none), only
// while it is still was; otherwise it is errUpgradeMoved.
func (g *Gateway) setUpgradeTo(id string, was, to *AppRevision) error {
	_, err := g.store.UpdateApp(id, func(a *App) error {
		if !sameRevision(a.UpgradeTo, was) {
			return errUpgradeMoved
		}
		a.UpgradeTo = to
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return refuse(http.StatusNotFound, "there is no app %s", id)
	}
	return err
}

var errUpgradeMoved = errors.New("the app's open upgrade changed")

func sameRevision(a, b *AppRevision) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// applyUpgradeReport applies to a what the agent's report says about an
// open upgrade, before the report's state is recorded. It returns "moved"
// when the record moved to the new revision, "failed" when the upgrade
// failed and the record stays where it was, or "".
func applyUpgradeReport(a *App, st AppStatus) (string, error) {
	if st.State == "removed" {
		a.UpgradeTo = nil
		return "", nil
	}
	if st.RecipeSHA256 == "" || st.RecipeSHA256 == a.RecipeSHA256 {
		return "", nil
	}
	if a.UpgradeTo == nil || st.RecipeSHA256 != a.UpgradeTo.SHA256 {
		return "", refuse(http.StatusConflict, "app %s is not being upgraded to the recipe the agent reports (%s); the record stays on version %s revision %d", a.Name, st.RecipeSHA256, a.RecipeVersion, a.RecipeRevision)
	}
	switch st.State {
	case "running", "needs-setup":
		moveToUpgrade(a)
		return "moved", nil
	case "failed":
		a.UpgradeTo = nil
		return "failed", nil
	}
	return "", nil
}

// moveToUpgrade moves the record to its open upgrade.
func moveToUpgrade(a *App) {
	a.RecipeVersion, a.RecipeRevision, a.RecipeSHA256 = a.UpgradeTo.Version, a.UpgradeTo.Revision, a.UpgradeTo.SHA256
	a.UpgradeTo = nil
}

// finishUpgrade settles the open upgrade of app id when its request ends
// and the app's own report did not: the request failed before the app was
// changed (a backup that had to succeed did not, say), or it ended without
// the agent saying it runs the new revision (an agent too old to know
// upgrades, or a report that never got through). Either way the record
// stays on the old revision; only the app's report moves it.
func (g *Gateway) finishUpgrade(ctx context.Context, keyName, id, sha string, done bool, msg string) {
	var to AppRevision
	a, err := g.store.UpdateApp(id, func(a *App) error {
		if a.UpgradeTo == nil || a.UpgradeTo.SHA256 != sha {
			return errUpgradeMoved
		}
		to, a.UpgradeTo = *a.UpgradeTo, nil
		return nil
	})
	if err != nil {
		return // settled already, or the app is gone
	}
	if done {
		msg = fmt.Sprintf("the request ended, but the agent never said the app runs version %s revision %d, so the record stays on what it ran before. Upgrade it again; if this repeats, the agent may be older than the gateway: update hatchyard on the box", to.Version, to.Revision)
	}
	g.auditUpgradeEnd(ctx, keyName, a, AppRevision{}, "failed", msg)
}

// auditUpgradeEnd records how an upgrade ended.
func (g *Gateway) auditUpgradeEnd(ctx context.Context, keyName string, a App, from AppRevision, outcome, msg string) {
	switch outcome {
	case "moved":
		g.audit(ctx, keyName, "apps.upgrade.done", fmt.Sprintf(`{"app":%q,"name":%q,"from":"%s r%d","to":"%s r%d"}`,
			a.ID, a.Name, from.Version, from.Revision, a.RecipeVersion, a.RecipeRevision), StatusOK, "")
	case "failed":
		g.audit(ctx, keyName, "apps.upgrade.failed", fmt.Sprintf(`{"app":%q,"name":%q,"stays":"%s r%d"}`,
			a.ID, a.Name, a.RecipeVersion, a.RecipeRevision), StatusHandlerError, capText(msg, maxAppMessage))
	}
}
