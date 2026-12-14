package gateway

// Personal sign-in for the building blocks Gitea and Jenkins (design: app
// accounts, "Revisions after the builder check", item 1). A block is not
// an app: it has no app id, no people list and no front door, and the
// installer renders its settings. It shares everything else with the
// apps (appaccounts.go): its sign-in is an app_signin row under the id
// "bundle:<name>", the console's client is asked for with PUT
// /api/door/app-client and app "bundle:<name>", the people go to the
// console in the same list, and leavers go through the same queue.
//
//   - Who may sign in: the whole team, each with their team role or their
//     own role in the block (PATCH /api/bundles/{name} "roles", by
//     email, kept in bundle_roles). The console is sent the block as
//     {"app":"bundle:<name>","member_scope":"team","members":[]} in every
//     people push while its sign-in is on; never with a list.
//   - The client: the gateway writes the id and secret into the Secret
//     BundleSigninSecret in the block's namespace (SetSigninSecrets; the
//     block's own manifests make the empty Secret and let the gateway's
//     service account change that one Secret only). The block's values
//     point at the Secret by name, from GET
//     /api/bundles/{name}/signin-settings, which holds no secret: the value
//     never passes through the installer, a log or an answer.
//   - Turning on or off is a person's click, which is the chosen restart
//     time: the block is applied again (an upgrade request at its own
//     revision) and restarts for about a minute. Nothing here turns it on
//     or off by itself, and never while the block, or Hatchyard, is being
//     installed, upgraded or removed.
//   - Keeping accounts in line, on or off, until the block is removed:
//     Gitea switches a leaver's account off (prohibit_login) and gives the
//     others the admin flag and yard team of their role at once; Jenkins
//     drops a leaver's API tokens. See "keeping people in line" below.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/templates"
)

const (
	// bundleSigninPrefix starts a building block's sign-in id.
	bundleSigninPrefix = "bundle:"
	// BundleSigninSecret is the Secret, in a building block's namespace,
	// that holds its sign-in client: "key" is the client id and "secret"
	// the client secret.
	BundleSigninSecret = "hatchyard-signin"
	// giteaOrg is the organisation whose teams the sign-in maps roles to.
	giteaOrg = templates.DefaultOrg
)

// signinBundles are the building blocks that can sign people in.
var signinBundles = []string{"gitea", "jenkins"}

// bundleLogin is what a building block's hatchyard.yaml says about its
// sign-in: its revision, the name of its public host (under the stack's
// domain), the paths the console may send people back to, and where
// Open starts a sign-in.
type bundleLogin struct {
	Revision      int
	Host          string
	RedirectPaths []string
	StartPath     string
}

// readBundleLogins reads the login block of each of signinBundles from
// the catalog fsys. A block without one cannot sign people in.
func readBundleLogins(fsys fs.FS) map[string]bundleLogin {
	out := map[string]bundleLogin{}
	for _, name := range signinBundles {
		b, err := fs.ReadFile(fsys, name+"/hatchyard.yaml")
		if err != nil {
			continue
		}
		var m struct {
			Revision int `yaml:"revision"`
			Hosts    []struct {
				Name string `yaml:"name"`
			} `yaml:"hosts"`
			Login *struct {
				RedirectPaths []string `yaml:"redirect_paths"`
				StartPath     string   `yaml:"start_path"`
			} `yaml:"login"`
		}
		if yaml.Unmarshal(b, &m) != nil || m.Login == nil || len(m.Login.RedirectPaths) == 0 {
			continue
		}
		host := name
		if len(m.Hosts) > 0 && m.Hosts[0].Name != "" {
			host = m.Hosts[0].Name
		}
		out[name] = bundleLogin{Revision: m.Revision, Host: host, RedirectPaths: m.Login.RedirectPaths, StartPath: m.Login.StartPath}
	}
	return out
}

// signinBlocks are the building blocks that can sign people in, by name.
func (g *Gateway) signinBlocks() map[string]bundleLogin {
	g.accts.blocksOnce.Do(func() {
		if g.accts.blocks == nil {
			g.accts.blocks = readBundleLogins(bundlesfs.FS)
		}
	})
	return g.accts.blocks
}

// bundleSigninID is the sign-in id of building block name.
func bundleSigninID(name string) string { return bundleSigninPrefix + name }

// bundleOfSignin is the building block a sign-in id names, if it does.
func bundleOfSignin(id string) (string, bool) {
	return strings.CutPrefix(id, bundleSigninPrefix)
}

// blockTitle is a building block's name as people read it.
func blockTitle(name string) string {
	if name == "" {
		return name
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// registeredBundle is building block name as registered (installed).
func (g *Gateway) registeredBundle(name string) (Bundle, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	b, ok := g.bundles[name]
	return b, ok
}

// bundleHost is building block name's public host.
func (g *Gateway) bundleHost(bl bundleLogin) string {
	return bl.Host + "." + g.opts.Domain
}

// bundleAsApp is building block name as the people list sees it: the
// whole team, with the people's own roles in it.
func (g *Gateway) bundleAsApp(name string) (App, error) {
	roles, err := g.store.BundleRoles(name)
	if err != nil {
		return App{}, err
	}
	return App{ID: bundleSigninID(name), Name: name, MemberScope: MemberScopeTeam, Roles: roles}, nil
}

// --- the Secret ---

// SigninSecrets writes a building block's sign-in Secret
// (BundleSigninSecret in the block's namespace, which is its name).
type SigninSecrets interface {
	// PutSigninSecret sets the Secret's "key" to clientID and "secret" to
	// secret. It never puts either in an error.
	PutSigninSecret(ctx context.Context, namespace, clientID, secret string) error
	// ClearSigninSecret takes both out of the Secret.
	ClearSigninSecret(ctx context.Context, namespace string) error
}

type signinSecretsBox struct{ w SigninSecrets }

// SetSigninSecrets lets the gateway write the building blocks' sign-in
// Secrets. Without it (a gateway outside a cluster) a block's sign-in
// cannot be turned on.
func (g *Gateway) SetSigninSecrets(w SigninSecrets) {
	if w == nil {
		g.accts.writer.Store(nil)
		return
	}
	g.accts.writer.Store(&signinSecretsBox{w: w})
}

func (g *Gateway) signinWriter() SigninSecrets {
	if b := g.accts.writer.Load(); b != nil {
		return b.w
	}
	return nil
}

// --- reading ---

// BundleView is GET /api/bundles/{name}. withRoles is false for an
// observer key, which reads no one's email address.
func (g *Gateway) BundleView(ctx context.Context, name string, withRoles bool) (BundleView, error) {
	bl, ok := g.signinBlocks()[name]
	if !ok {
		return BundleView{}, refuse(http.StatusNotFound, "there is no building block %s that signs people in with Hatchyard", capText(name, 60))
	}
	b, installed := g.registeredBundle(name)
	if !installed {
		return BundleView{}, refuse(http.StatusNotFound, "%s is not installed on this server", blockTitle(name))
	}
	v := BundleView{Bundle: b, Roles: map[string]string{}}
	ps := &AppPersonalSignin{Available: true, State: SigninOff}
	row, err := g.store.AppSignin(bundleSigninID(name))
	switch {
	case err == nil:
		ps.State, ps.Message = row.State, row.Message
	case !errors.Is(err, store.ErrNotFound):
		return BundleView{}, err
	}
	if ps.State == SigninOff && ps.Message == "" && b.Revision < bl.Revision {
		ps.Message = fmt.Sprintf(signinUpgradeText, blockTitle(name))
	}
	if name == "gitea" && withRoles && ps.Message == "" && (ps.State == SigninOn || ps.State == SigninTurningOn) {
		// It names people by email: never for an observer key.
		if team, err := g.DoorMembers(ctx); err == nil {
			ps.Message = giteaClashNote(team)
		}
	}
	v.PersonalSignin = ps
	if ps.State == SigninOn && bl.StartPath != "" && g.opts.Domain != "" {
		v.SigninURL = "https://" + g.bundleHost(bl) + bl.StartPath
	}
	if withRoles {
		if v.Roles, err = g.store.BundleRoles(name); err != nil {
			return BundleView{}, err
		}
	}
	return v, nil
}

// BundleSigninSettings is what building block name's templates render
// its sign-in from: on while it is to have it. It holds no secret.
func (g *Gateway) BundleSigninSettings(name string) (BundleSigninSettings, error) {
	if _, ok := g.signinBlocks()[name]; !ok {
		return BundleSigninSettings{}, refuse(http.StatusNotFound, "there is no building block %s that signs people in with Hatchyard", capText(name, 60))
	}
	row, err := g.store.AppSignin(bundleSigninID(name))
	if errors.Is(err, store.ErrNotFound) {
		return BundleSigninSettings{}, nil
	}
	if err != nil {
		return BundleSigninSettings{}, err
	}
	if !signinActive(row) || row.ClientID == "" || len(row.Secret) == 0 {
		return BundleSigninSettings{}, nil
	}
	if !IssuerOK(row.Issuer) {
		return BundleSigninSettings{}, refuse(http.StatusBadGateway, "the console's address kept for %s is not a plain https address, so its sign-in is not rendered; turn personal sign-in off and on again", blockTitle(name))
	}
	sum := sha256.Sum256(row.Secret) // of the sealed secret: says nothing of it
	return BundleSigninSettings{On: true, Issuer: row.Issuer, ClientID: row.ClientID, Secret: BundleSigninSecret,
		Revision: hex.EncodeToString(sum[:8])}, nil
}

// issuerRe is an issuer the building blocks' settings may carry: a plain
// https address, which the templates put in a URL and a chart's shell
// script.
var issuerRe = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]+)?(/[A-Za-z0-9._~/-]*)?$`)

// IssuerOK says issuer is a plain https address (issuerRe).
func IssuerOK(issuer string) bool { return issuerRe.MatchString(issuer) }

// --- Gitea names ---

// giteaReserved are names Gitea 1.22 refuses for an account
// (models/user/user.go reservedUsernames) and the accounts the setup job
// makes: a person whose email starts with one gets no account.
var giteaReserved = []string{
	"admin", "api", "assets", "attachments", "avatar", "avatars", "captcha", "commits", "debug", "error",
	"explore", "favicon.ico", "ghost", "issues", "login", "manifest.json", "metrics", "milestones", "new",
	"notifications", "org", "pulls", "raw", "repo", "repo-avatars", "robots.txt", "search", "serviceworker.js",
	"ssh_info", "swagger.v1.json", "user", "v2", "gitea-actions",
	templates.GiteaAdmin, "hatchyard-ci", "hatchyard-deploy", giteaOrg,
}

// giteaNameOf is the account name Gitea 1.22 makes for email with
// [oauth2_client] USERNAME = email: the part before the @, compared
// without regard to case (NormalizeUserName; names are unique in lower
// case).
func giteaNameOf(email string) string {
	local, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	local = strings.ReplaceAll(local, "'", "")
	return strings.NewReplacer(" ", "-", "~", "-", "+", "-").Replace(local)
}

// giteaClashes are the team's members Gitea cannot make an account for
// because their name is taken: by a reserved name, or by a member listed
// earlier (by account id, the order the first sign-in has no say in;
// whoever signs in first gets the name, the other is refused). Account
// linking is off, so no one ever gets into another person's account.
func giteaClashes(team []DoorMember) []string {
	ms := slices.Clone(team)
	sort.Slice(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })
	seen := map[string]bool{}
	var out []string
	for _, m := range ms {
		n := giteaNameOf(m.Email)
		if n == "" || seen[n] || slices.Contains(giteaReserved, n) {
			out = append(out, strings.ToLower(m.Email))
			continue
		}
		seen[n] = true
	}
	return out
}

// giteaClashNote says who may not get a Gitea account, or "".
func giteaClashNote(team []DoorMember) string {
	c := giteaClashes(team)
	if len(c) == 0 {
		return ""
	}
	if len(c) > 5 {
		c = append(c[:5], fmt.Sprintf("and %d more", len(c)-5))
	}
	return "Gitea names each account after the part of the email before the @, and that name is taken for: " + strings.Join(c, ", ") +
		". Whoever signs in first gets a name; the others are refused. To let one in, rename the Gitea account that has the name (Site administration, with the emergency admin login)."
}

// --- turning on and off ---

// SetBundleSignin turns personal sign-in on or off for building block
// name. It is a person's click: the block restarts for about a minute.
func (g *Gateway) SetBundleSignin(ctx context.Context, keyName, name string, on bool) (BundleView, error) {
	bl, ok := g.signinBlocks()[name]
	if !ok {
		return BundleView{}, refuse(http.StatusNotFound, "there is no building block %s that signs people in with Hatchyard", capText(name, 60))
	}
	g.accts.mu.Lock()
	err := g.changeBundleSignin(ctx, keyName, name, bl, on)
	g.accts.mu.Unlock()
	summary := fmt.Sprintf(`{"bundle":%q,"on":%t}`, name, on)
	if err != nil {
		g.audit(ctx, keyName, "bundles.personal_signin", summary, StatusRefused, sentenceOf(err))
		return BundleView{}, err
	}
	g.audit(ctx, keyName, "bundles.personal_signin", summary, StatusOK, "")
	return g.BundleView(ctx, name, true)
}

func (g *Gateway) changeBundleSignin(ctx context.Context, keyName, name string, bl bundleLogin, on bool) error {
	title := blockTitle(name)
	b, installed := g.registeredBundle(name)
	cur, err := g.store.AppSignin(bundleSigninID(name))
	if errors.Is(err, store.ErrNotFound) {
		cur, err = store.AppSignin{AppID: bundleSigninID(name), State: SigninOff}, nil
	}
	if err != nil {
		return err
	}
	switch {
	case !installed:
		return refuse(http.StatusNotFound, "%s is not installed on this server", title)
	case cur.State == SigninTurningOn || cur.State == SigninTurningOff:
		return refuseFor(ReasonBusy, http.StatusConflict, signinBusyText, title)
	case on && cur.State == SigninOn, !on && cur.State == SigninOff:
		return nil // nothing to change, and no restart
	case g.ipMode() || g.opts.Domain == "":
		return refuse(http.StatusConflict, "%s", signinIPModeText)
	case g.doorClientNow() == nil:
		return refuseFor(ReasonNoDoor, http.StatusConflict, "%s", accessNoDoorText)
	case on && b.Revision < bl.Revision:
		return refuse(http.StatusConflict, signinUpgradeText, title)
	}
	if err := g.bundleBusy(name); err != nil {
		return err
	}
	if on {
		return g.turnBundleSigninOn(ctx, keyName, name, bl, cur)
	}
	return g.turnBundleSigninOff(ctx, keyName, name, cur)
}

// bundleBusy refuses a change while building block name, or Hatchyard,
// is being installed, upgraded, removed, backed up or put away: the
// person's click must be the only restart.
func (g *Gateway) bundleBusy(name string) error {
	reqs, err := g.store.OpenInstallRequests()
	if err != nil {
		return fmt.Errorf("the install queue could not be read: %w", err)
	}
	title := blockTitle(name)
	for _, r := range reqs {
		switch {
		case r.Kind == "bundle" && r.Bundle == name:
			return refuseFor(ReasonBusy, http.StatusConflict, "%s is being installed, upgraded or removed. Change personal sign-in once that is done.", title)
		case r.Kind == "upgrade":
			return refuseFor(ReasonBusy, http.StatusConflict, "Hatchyard is being upgraded on this server. Change personal sign-in for %s once that is done.", title)
		case r.Kind == "park":
			return refuseFor(ReasonBusy, http.StatusConflict, "This server is being put away. Change personal sign-in for %s once it is back.", title)
		case r.Kind == "backup":
			return refuseFor(ReasonBusy, http.StatusConflict, "A backup is running on this server. Change personal sign-in for %s in a few minutes, once it is done.", title)
		}
	}
	return nil
}

// redeployBundle queues building block name's apply at its own revision.
func (g *Gateway) redeployBundle(ctx context.Context, keyName, name string) error {
	_, err := g.QueueInstall(ctx, keyName, InstallInput{Kind: "bundle", Action: "upgrade", Bundle: name, RequestedBy: keyName + ", for personal sign-in"})
	return err
}

func (g *Gateway) turnBundleSigninOn(ctx context.Context, keyName, name string, bl bundleLogin, cur store.AppSignin) error {
	title := blockTitle(name)
	c := g.doorClientNow()
	if g.secrets == nil {
		return refuse(http.StatusConflict, "this server keeps no secrets (it has no master key), so it cannot keep %s's sign-in secret", title)
	}
	w := g.signinWriter()
	if w == nil {
		return refuse(http.StatusConflict, "this gateway runs outside the cluster, so it cannot hand %s its sign-in settings", title)
	}
	if name == "gitea" {
		// The teams the roles map to: made by the setup job on new
		// installs, and here for those made before it did.
		var qe *queueError
		if _, err := g.ensureGiteaTeams(ctx); errors.As(err, &qe) {
			return err // a team with other access: said plainly
		} else if err != nil {
			return refuse(http.StatusServiceUnavailable, "Gitea's teams for the roles could not be made (%s). Check that Gitea runs, then try again.", sentenceOf(err))
		}
	}
	id := bundleSigninID(name)
	req := appClientRequest{App: id, RedirectPaths: slices.Clone(bl.RedirectPaths), Hosts: []string{g.bundleHost(bl)}, NewSecret: len(cur.Secret) == 0}
	ans, sealed, abandon, err := g.takeSigninClient(ctx, c, id, title, req, cur)
	if err != nil {
		return err
	}
	if !IssuerOK(ans.Issuer) {
		return abandon(refuse(http.StatusBadGateway, "the console's address is not a plain https address, so personal sign-in was not turned on for %s", title))
	}
	secret := ans.ClientSecret
	if secret == "" {
		plain, err := g.secrets.OpenInternal(appSigninPurpose, id+"/"+ans.ClientID, sealed)
		if err != nil {
			return abandon(fmt.Errorf("the sign-in secret of %s could not be opened with this gateway's master key", title))
		}
		secret = string(plain)
		clear(plain)
	}
	if name == "gitea" && !cur.WantOn {
		// Learnt again from the first account it makes: a source deleted
		// while sign-in was off comes back under a new id.
		if err := g.store.SetBundleSource(name, 0); err != nil {
			return abandon(err)
		}
	}
	if err := w.PutSigninSecret(ctx, name, ans.ClientID, secret); err != nil {
		return abandon(refuse(http.StatusServiceUnavailable, "%s's sign-in settings could not be written into its namespace (%s). Try again in a minute.", title, sentenceOf(err)))
	}
	now := g.now().UTC()
	if _, err := g.store.UpdateAppSignin(id, func(s *store.AppSignin) error {
		if g.accts.failSave != nil {
			if err := g.accts.failSave(); err != nil {
				return err
			}
		}
		s.State, s.WantOn, s.Message = SigninTurningOn, true, refusedNote(ans.Refused)
		s.ClientID, s.Issuer, s.Secret, s.ClientLive, s.UpdatedAt = ans.ClientID, ans.Issuer, sealed, true, now
		s.Hosts = req.Hosts
		return nil
	}); err != nil {
		if !cur.WantOn {
			_ = w.ClearSigninSecret(ctx, name)
		}
		return abandon(fmt.Errorf("%s's sign-in could not be saved: %w", title, err))
	}
	if err := g.redeployBundle(ctx, keyName, name); err != nil {
		// Back as it was; the console's client and the Secret go at the
		// next tick when the block is not to have them.
		_, _ = g.store.UpdateAppSignin(id, func(s *store.AppSignin) error {
			s.State, s.WantOn, s.Message, s.UpdatedAt = cur.State, cur.WantOn, cur.Message, now
			return nil
		})
		g.kickDoor()
		return err
	}
	g.markPeopleDirty()
	return nil
}

func (g *Gateway) turnBundleSigninOff(ctx context.Context, keyName, name string, cur store.AppSignin) error {
	id := bundleSigninID(name)
	now := g.now().UTC()
	if _, err := g.store.UpdateAppSignin(id, func(s *store.AppSignin) error {
		s.State, s.WantOn, s.Message, s.UpdatedAt = SigninTurningOff, false, "", now
		return nil
	}); err != nil {
		return fmt.Errorf("%s's sign-in could not be saved: %w", blockTitle(name), err)
	}
	if err := g.redeployBundle(ctx, keyName, name); err != nil {
		_, _ = g.store.UpdateAppSignin(id, func(s *store.AppSignin) error {
			s.State, s.WantOn, s.Message, s.UpdatedAt = cur.State, cur.WantOn, cur.Message, now
			return nil
		})
		return err
	}
	g.markPeopleDirty()
	return nil
}

// bundleSigninReported moves a building block's sign-in on when the agent
// finishes a request for it: done is the block running with the settings
// it was rendered with.
func (g *Gateway) bundleSigninReported(ctx context.Context, name, state string) {
	if _, ok := g.signinBlocks()[name]; !ok {
		return
	}
	switch state {
	case "done":
		g.signinReported(ctx, bundleSigninID(name), "running")
	case "failed":
		g.signinReported(ctx, bundleSigninID(name), "failed")
	}
}

// reconcileBundleSignin is reconcileSignin for building block name: the
// console's client and the Secret go once the block runs without them, a
// change that never finished fails, and everything goes with the block.
// The row itself stays until then: the accounts its sign-in made are kept
// in line while it is off.
func (g *Gateway) reconcileBundleSignin(ctx context.Context, c *doorClient, name string, row store.AppSignin, now time.Time) {
	_, installed := g.registeredBundle(name)
	switch {
	case !installed:
		// Removed with its namespace: the Secret went with it.
		if row.ClientLive && (c == nil || !g.deleteAppClient(ctx, c, row.AppID)) {
			return
		}
		if err := g.store.ForgetBundle(name); err != nil {
			return
		}
		if err := g.store.DeleteAppSignin(row.AppID); err == nil {
			g.markPeopleDirty()
		}
	case !row.WantOn && row.ClientLive && row.State == SigninOff:
		// Only once the block runs without them (state off): a block
		// whose turn-off failed may still read the Secret.
		if w := g.signinWriter(); w != nil {
			if err := w.ClearSigninSecret(ctx, name); err != nil {
				g.doorLog().WarnContext(ctx, "app accounts: a building block's sign-in Secret could not be cleared; trying again next minute", "kind", "door", "bundle", name, "err", sentenceOf(err))
				return
			}
		}
		if c == nil || !g.deleteAppClient(ctx, c, row.AppID) {
			return
		}
		_, _ = g.store.UpdateAppSignin(row.AppID, func(s *store.AppSignin) error {
			if s.WantOn {
				return errSleepSkip // turned on again meanwhile
			}
			s.ClientLive = false
			return nil
		})
		g.markPeopleDirty()
	case (row.State == SigninTurningOn || row.State == SigninTurningOff) && now.Sub(row.UpdatedAt) > signinStuckAfter:
		_, _ = g.store.UpdateAppSignin(row.AppID, func(s *store.AppSignin) error {
			if s.State == SigninTurningOn || s.State == SigninTurningOff {
				s.State, s.Message, s.UpdatedAt = SigninFailed, signinStuckText, now
			}
			return nil
		})
		g.markPeopleDirty()
	}
}

// --- roles ---

// SetBundleRoles sets people's roles in building block name (a merge;
// "team" takes a person's own role away). Everything is checked before
// anything is saved, and nothing restarts: the console is sent the
// people again; Gitea's accounts are changed through its API (the removal
// queue), Jenkins takes the role at the person's next sign-in.
func (g *Gateway) SetBundleRoles(ctx context.Context, keyName, name string, in map[string]string) (BundleView, error) {
	if _, ok := g.signinBlocks()[name]; !ok {
		return BundleView{}, refuse(http.StatusNotFound, "there is no building block %s that signs people in with Hatchyard", capText(name, 60))
	}
	if _, installed := g.registeredBundle(name); !installed {
		return BundleView{}, refuse(http.StatusNotFound, "%s is not installed on this server", blockTitle(name))
	}
	var before, changes map[string]string
	err := func() error {
		var err error
		if changes, err = parseRoleChanges(in); err != nil {
			return err
		}
		cur, err := g.store.BundleRoles(name)
		if err != nil {
			return err
		}
		if err := g.checkRoleChanges(ctx, cur, changes); err != nil {
			return err
		}
		_, err = g.store.UpdateBundleRoles(name, func(cur map[string]string) (map[string]string, error) {
			before = cur
			next := mergeRoles(cur, changes)
			if len(next) > maxAppRoles {
				return nil, refuse(http.StatusBadRequest, "at most %d people may have their own role on an app", maxAppRoles)
			}
			return next, nil
		})
		return err
	}()
	summary := map[string]any{"bundle": name, "roles": changes, "was_roles": before}
	if changes == nil {
		summary["roles_sent"] = len(in) // not a valid change: not repeated
	}
	b, _ := json.Marshal(summary)
	if err != nil {
		g.audit(ctx, keyName, "bundles.roles", string(b), StatusRefused, sentenceOf(err))
		return BundleView{}, err
	}
	g.audit(ctx, keyName, "bundles.roles", string(b), StatusOK, "")
	g.markPeopleDirty()
	return g.BundleView(ctx, name, true)
}

// --- keeping people in line inside a building block ---
//
// The accounts a block's sign-in made stay in the block when sign-in is
// turned off, with their tokens and SSH keys, so the gateway keeps them in
// line while the block is installed, on or off. Each person in it goes
// through the removal queue (app_account_drops) whenever what the block
// should hold for them changes: they left, their role changed, or they
// came back after the gateway switched them off. The queue's run looks at
// what holds now and brings the block in line, with the queue's back-off.
//
//   - Gitea: someone who may not sign in has their account switched off
//     (prohibit_login); someone who may gets the admin flag and the yard
//     team (developers or readers) of their role, and the lock lifted if
//     the gateway set it. Only accounts of the "hatchyard" sign-in source
//     are touched, matched by its id.
//   - Jenkins: someone who may not sign in has their API tokens dropped.
//     A role change reaches Jenkins at the person's next sign-in.

// blockRole is the role member m has in a building block: their own role
// there (own, by email), else their team role (a contributor reads).
func blockRole(m DoorMember, own map[string]string) string {
	if r, ok := own[strings.ToLower(m.Email)]; ok && r != AppRoleTeam {
		return r
	}
	switch m.Role {
	case AppRoleAdmin:
		return AppRoleAdmin
	case AppRoleDeveloper:
		return AppRoleDeveloper
	}
	return AppRoleReader
}

// noteBlockRoles queues the people of block name (a, as bundleAsApp makes
// it) whose account must change though they still may sign in: their
// role is not the one the gateway last set, or the gateway switched them
// off. Someone it has never seen is recorded with their role: sign-in
// gives it to them.
func (g *Gateway) noteBlockRoles(ctx context.Context, name string, a App, now map[int64]string, team []DoorMember) {
	if name != "gitea" {
		return
	}
	accs, err := g.store.BundleAccounts(name)
	if err != nil {
		g.doorLog().ErrorContext(ctx, "app accounts: the people kept in a building block could not be read", "kind", "door", "bundle", name, "err", err.Error())
		return
	}
	for _, m := range team {
		email, ok := now[m.ID]
		if !ok {
			continue
		}
		role := blockRole(m, a.Roles)
		acc, seen := accs[m.ID]
		switch {
		case !seen:
			err = g.store.SetBundleAccount(name, m.ID, store.BundleAccount{Role: role})
		case acc.Locked || acc.Role != role:
			err = g.store.AddAccountDrop(a.ID, m.ID, email)
		}
		if err != nil {
			g.doorLog().ErrorContext(ctx, "app accounts: a person's change in a building block could not be queued", "kind", "door", "bundle", name, "account", m.ID, "err", err.Error())
			return
		}
	}
}

// switchOffInBundle brings one person's account in building block name in
// line (the removal queue's run); nil when it is, or they never signed in.
func (g *Gateway) switchOffInBundle(ctx context.Context, name string, d store.AccountDrop) error {
	if _, installed := g.registeredBundle(name); !installed {
		return nil
	}
	row, err := g.store.AppSignin(d.AppID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_, may := row.People[d.AccountID]
	switch {
	case name == "gitea" && may:
		return g.giteaKeepInLine(ctx, d.AccountID)
	case name == "gitea":
		return g.giteaSwitchOff(ctx, d.AccountID, d.Email)
	case name == "jenkins" && !may:
		return g.jenkinsSwitchOff(ctx, d.Email)
	}
	return nil
}

// blockAccess is how the gateway reaches building block name: its public
// address (from the address its registered tools call) and the
// Authorization header of its own admin access (the secret its tools
// use). Neither is ever logged.
func (g *Gateway) blockAccess(ctx context.Context, name string) (base, auth string, err error) {
	b, ok := g.registeredBundle(name)
	if !ok {
		return "", "", fmt.Errorf("%s is not installed", blockTitle(name))
	}
	for _, t := range b.Tools {
		var up struct {
			BaseURL string `json:"base_url"`
			URL     string `json:"url"`
		}
		if json.Unmarshal(t.Upstream, &up) != nil {
			continue
		}
		raw := up.BaseURL
		if raw == "" {
			raw = up.URL
		}
		u, perr := url.Parse(raw)
		if perr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			continue
		}
		base = u.Scheme + "://" + u.Host
		break
	}
	if base == "" {
		return "", "", fmt.Errorf("%s's address is not known: its tools are not registered", blockTitle(name))
	}
	if g.secrets == nil {
		return "", "", errors.New("this gateway has no secret store")
	}
	secret, prefix := "api-token", "token "
	if name == "jenkins" {
		secret, prefix = "admin-basic", "Basic "
	}
	v, err := g.secrets.Get(ctx, name, secret)
	if err != nil {
		return "", "", fmt.Errorf("%s's admin access is not kept", blockTitle(name))
	}
	return base, prefix + string(v), nil
}

// giteaTeam is one of the yard teams the roles map to.
type giteaTeam struct {
	Name, Permission, Description string
	CanCreate                     bool
}

// giteaTeams are the teams of the yard organisation the roles map to:
// developer writes, reader reads, both in every repository.
var giteaTeams = []giteaTeam{
	{"developers", "write", "Hatchyard sign-in: people with the Developer role. Write to every yard repository", true},
	{"readers", "read", "Hatchyard sign-in: people with the Reader role. Read every yard repository", false},
}

// giteaTeamUnits are the parts of a repository the two teams reach.
var giteaTeamUnits = []string{"repo.code", "repo.issues", "repo.pulls", "repo.releases", "repo.wiki", "repo.packages", "repo.projects"}

// ensureGiteaTeams makes the yard teams the roles map to and returns
// their ids by name. A team of that name with other access (another
// permission, or not every repository) is refused, never reused: people
// would get what it gives.
func (g *Gateway) ensureGiteaTeams(ctx context.Context) (map[string]int64, error) {
	base, auth, err := g.blockAccess(ctx, "gitea")
	if err != nil {
		return nil, err
	}
	var have []struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		Permission string `json:"permission"`
		All        bool   `json:"includes_all_repositories"`
	}
	if err := g.appCallAuth(ctx, http.MethodGet, base+"/api/v1/orgs/"+giteaOrg+"/teams?limit=50", auth, nil, &have); err != nil {
		return nil, fmt.Errorf("reading the yard teams: %w", err)
	}
	ids := map[string]int64{}
	for _, t := range giteaTeams {
		i := slices.IndexFunc(have, func(h struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Permission string `json:"permission"`
			All        bool   `json:"includes_all_repositories"`
		}) bool {
			return strings.EqualFold(h.Name, t.Name)
		})
		if i >= 0 {
			h := have[i]
			if h.Permission != t.Permission || !h.All {
				return nil, refuse(http.StatusConflict, "Gitea's yard team %s already exists with other access (%s, every repository: %t), and personal sign-in would put people in it. Rename it or give it %s access to every repository in Gitea, then try again.",
					t.Name, capText(h.Permission, 20), h.All, t.Permission)
			}
			ids[t.Name] = h.ID
			continue
		}
		body := map[string]any{"name": t.Name, "description": t.Description, "permission": t.Permission,
			"includes_all_repositories": true, "can_create_org_repo": t.CanCreate, "units": giteaTeamUnits}
		var made struct {
			ID int64 `json:"id"`
		}
		if err := g.appCallAuth(ctx, http.MethodPost, base+"/api/v1/orgs/"+giteaOrg+"/teams", auth, body, &made); err != nil {
			return nil, fmt.Errorf("making team %s: %w", t.Name, err)
		}
		if made.ID == 0 {
			return nil, fmt.Errorf("making team %s: Gitea did not say its id", t.Name)
		}
		ids[t.Name] = made.ID
	}
	return ids, nil
}

// giteaLoginRe is a Gitea account name the gateway sends back in a path.
var giteaLoginRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,40}$`)

// giteaUser is an account as Gitea's admin API lists it.
type giteaUser struct {
	Login         string `json:"login"`
	LoginName     string `json:"login_name"`
	SourceID      int64  `json:"source_id"`
	Email         string `json:"email"`
	ProhibitLogin bool   `json:"prohibit_login"`
	IsAdmin       bool   `json:"is_admin"`
}

// giteaAccountOf is the account sign-in made for account (Gitea keeps the
// sign-in's subject, the account id, as its login_name), of the hatchyard
// source only. The source's id is learnt once, from an account whose
// email is the person's (email, when known), and kept; without it nothing
// is changed. found is false when they never signed in.
func (g *Gateway) giteaAccountOf(ctx context.Context, base, auth string, account int64, email string) (u giteaUser, found bool, err error) {
	sub := strconv.FormatInt(account, 10)
	var users []giteaUser
	q := url.Values{"login_name": {sub}, "limit": {"50"}}
	if err := g.appCallAuth(ctx, http.MethodGet, base+"/api/v1/admin/users?"+q.Encode(), auth, nil, &users); err != nil {
		return u, false, fmt.Errorf("finding the person's Gitea account: %w", err)
	}
	users = slices.DeleteFunc(users, func(x giteaUser) bool { return x.LoginName != sub || x.SourceID == 0 }) // local accounts: never
	if len(users) == 0 {
		return u, false, nil
	}
	src, err := g.store.BundleSource("gitea")
	if err != nil {
		return u, false, err
	}
	if src == 0 {
		email = strings.ToLower(strings.TrimSpace(email))
		i := slices.IndexFunc(users, func(x giteaUser) bool { return email != "" && strings.ToLower(x.Email) == email })
		if i < 0 {
			return u, false, errors.New("which of Gitea's sign-in sources is Hatchyard's is not known yet; it is learnt from an account the source made")
		}
		src = users[i].SourceID
		if err := g.store.SetBundleSource("gitea", src); err != nil {
			return u, false, err
		}
	}
	i := slices.IndexFunc(users, func(x giteaUser) bool { return x.SourceID == src })
	if i < 0 {
		return u, false, nil
	}
	if !giteaLoginRe.MatchString(users[i].Login) {
		return u, false, errors.New("Gitea sent an account name the gateway does not send back")
	}
	return users[i], true, nil
}

// giteaEdit changes account u (Gitea's edit needs its source and login
// name again, or it would change them).
func (g *Gateway) giteaEdit(ctx context.Context, base, auth string, u giteaUser, set map[string]any) error {
	body := map[string]any{"source_id": u.SourceID, "login_name": u.LoginName}
	maps.Copy(body, set)
	return g.appCallAuth(ctx, http.MethodPatch, base+"/api/v1/admin/users/"+url.PathEscape(u.Login), auth, body, nil)
}

// giteaSwitchOff stops account's Gitea account from signing in
// (prohibit_login), and records that the gateway did, so only it lifts
// the lock. An account already switched off is left as it is.
func (g *Gateway) giteaSwitchOff(ctx context.Context, account int64, email string) error {
	base, auth, err := g.blockAccess(ctx, "gitea")
	if err != nil {
		return err
	}
	u, found, err := g.giteaAccountOf(ctx, base, auth, account, email)
	if err != nil || !found || u.ProhibitLogin {
		return err
	}
	if err := g.giteaEdit(ctx, base, auth, u, map[string]any{"prohibit_login": true}); err != nil {
		return fmt.Errorf("switching the Gitea account off: %w", err)
	}
	accs, err := g.store.BundleAccounts("gitea")
	if err != nil {
		return err
	}
	acc := accs[account]
	acc.Locked = true
	return g.store.SetBundleAccount("gitea", account, acc)
}

// giteaKeepInLine gives account's Gitea account what their role holds now
// (team and own role read again): Gitea admin for admin; developer or
// reader in the yard team of that name and out of the other (an admin is
// in neither); and the lock lifted when the gateway set it. No restart.
func (g *Gateway) giteaKeepInLine(ctx context.Context, account int64) error {
	team, err := g.DoorMembers(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(team, func(m DoorMember) bool { return m.ID == account })
	if i < 0 {
		return nil // gone again: the next push queues them
	}
	m := team[i]
	own, err := g.store.BundleRoles("gitea")
	if err != nil {
		return err
	}
	role := blockRole(m, own)
	accs, err := g.store.BundleAccounts("gitea")
	if err != nil {
		return err
	}
	acc := accs[account]
	base, auth, err := g.blockAccess(ctx, "gitea")
	if err != nil {
		return err
	}
	u, found, err := g.giteaAccountOf(ctx, base, auth, account, m.Email)
	if err != nil {
		return err
	}
	if found {
		set := map[string]any{"admin": role == AppRoleAdmin}
		if acc.Locked {
			set["prohibit_login"] = false
		}
		if err := g.giteaEdit(ctx, base, auth, u, set); err != nil {
			return fmt.Errorf("changing the Gitea account: %w", err)
		}
		ids, err := g.ensureGiteaTeams(ctx)
		if err != nil {
			return err
		}
		for _, t := range giteaTeams {
			in := (t.Name == "developers" && role == AppRoleDeveloper) || (t.Name == "readers" && role == AppRoleReader)
			method := http.MethodDelete
			if in {
				method = http.MethodPut
			}
			p := fmt.Sprintf("%s/api/v1/teams/%d/members/%s", base, ids[t.Name], url.PathEscape(u.Login))
			if err := g.appCallAuth(ctx, method, p, auth, nil, nil); err != nil {
				return fmt.Errorf("changing team %s: %w", t.Name, err)
			}
		}
	}
	// Not found: they never signed in, and sign-in gives them the role.
	return g.store.SetBundleAccount("gitea", account, store.BundleAccount{Role: role})
}

// jenkinsSwitchOff drops every API token of the person's Jenkins user
// (the user is named by their email: casc userNameField email). A user
// Jenkins does not know never signed in. The tokens go through Jenkins'
// own web method ApiTokenProperty.DescriptorImpl.doRevokeAll (core
// 2.580.3, core/src/main/java/jenkins/security/ApiTokenProperty.java:
// @RequirePOST, Overall/Administer), the one the user's settings page
// calls.
func (g *Gateway) jenkinsSwitchOff(ctx context.Context, email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return errors.New("the person's email is not known")
	}
	if len(email) > 254 || strings.ContainsAny(email, "/?#\\ \t\r\n") {
		return errors.New("the person's email is not one Jenkins names a user by")
	}
	base, auth, err := g.blockAccess(ctx, "jenkins")
	if err != nil {
		return err
	}
	user := base + "/user/" + url.PathEscape(email)
	err = g.appCallAuth(ctx, http.MethodGet, user+"/api/json?tree=id", auth, nil, nil)
	if appAnswered(err, http.StatusNotFound) {
		return nil // never signed in
	}
	if err != nil {
		return fmt.Errorf("finding the person's Jenkins user: %w", err)
	}
	err = g.appCallAuth(ctx, http.MethodPost, user+"/descriptorByName/jenkins.security.ApiTokenProperty/revokeAll", auth, nil, nil)
	if appAnswered(err, http.StatusBadRequest) {
		return nil // doRevokeAll: the user has no API token store, so no token
	}
	if err != nil {
		return fmt.Errorf("dropping the person's Jenkins API tokens: %w", err)
	}
	return nil
}

// --- the routes ---

func (g *Gateway) apiGetBundle(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	v, err := g.BundleView(r.Context(), r.PathValue("name"), key.IsOperator())
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (g *Gateway) apiPatchBundle(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in struct {
		Roles *map[string]string `json:"roles"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Roles == nil {
		writeError(w, http.StatusBadRequest, "nothing to change: only roles may be set this way")
		return
	}
	v, err := g.SetBundleRoles(r.Context(), key.Name, r.PathValue("name"), *in.Roles)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (g *Gateway) apiBundleSignin(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in struct {
		On *bool `json:"on"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.On == nil {
		writeError(w, http.StatusBadRequest, `send {"on": true} to turn personal sign-in on, or {"on": false} to turn it off`)
		return
	}
	v, err := g.SetBundleSignin(r.Context(), key.Name, r.PathValue("name"), *in.On)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, v)
}

func (g *Gateway) apiBundleSigninSettings(w http.ResponseWriter, r *http.Request) {
	s, err := g.BundleSigninSettings(r.PathValue("name"))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// signinBundleRead says r is an observer's read of a building block that
// signs people in: GET /api/bundles/gitea or /api/bundles/jenkins.
func signinBundleRead(r *http.Request) bool {
	name, ok := strings.CutPrefix(r.URL.Path, "/api/bundles/")
	return ok && r.Method == http.MethodGet && slices.Contains(signinBundles, name)
}
