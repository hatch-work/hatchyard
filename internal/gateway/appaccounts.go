package gateway

// Per-member app accounts: "Sign in with Hatchyard" inside an app (design:
// docs, app accounts). A team admin turns personal sign-in on for one app
// (POST /api/apps/{id}/personal-signin), and that click is the chosen
// restart time; nothing here turns it on or off by itself, and never
// during an install, upgrade or remove of the app.
//
//   - On: the gateway asks the console for the app's sign-in client (PUT
//     /api/door/app-client, as the door client), seals the client secret
//     in its own store, and deploys the app again with the recipe's
//     login.env rendered from it (AppSecretsFor hands the client to the
//     agent, which puts it in the app's Secret only). The state is
//     turning_on until the agent reports the app running, then on.
//   - Off: the app is deployed again without the settings (turning_off),
//     and once it runs the console's client is turned off (DELETE
//     /api/door/app-client), then the people are sent again.
//
// Who may sign in is the console's to check, from the copy of each app's
// people the gateway sends (PUT /api/door/people): the whole list every
// time, with a version that only goes up (kept in the store, so it
// survives a restart; a 409 "stale" jumps past the console's). The copy
// holds every app whose sign-in is on or turning on, never one whose
// sign-in is off: the console refuses sign-in to an app missing from it.
// Pushes are coalesced (peopleDebounce), because the door calls share 60
// a minute; one goes at start, and after every change to who may open an
// app, its roles, or its client.
//
// Roles: a person's role on an app is their team role, unless the app's
// roles (PATCH /api/apps/{id} "roles", by email) say otherwise; only those
// overrides are sent, by account id.
//
// Leaving: at every push the gateway compares who could sign in to each
// app with who could at the last one. Anyone who could and now cannot
// (taken off the list, the list narrowed, or gone from the team, which is
// how the console's door_member_drops reach the gateway) is queued in
// app_account_drops, and the recipe's login.disable switches their
// account off inside the app with the admin login the bootstrap made: the
// same back-off and 7-day give-up as the console's queue. A role change
// needs no call: apps take the role again at the next sign-in.
//
// The client secret is never written to an answer, a log, a URL or the
// history: only to the sealed store and, through the agent, the app's
// Secret.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// An app's personal sign-in states (AppPersonalSignin.State).
const (
	SigninOff        = "off"
	SigninTurningOn  = "turning_on"
	SigninOn         = "on"
	SigninTurningOff = "turning_off"
	SigninFailed     = "failed"
)

// App roles, and "team" for a person's team role.
const (
	AppRoleAdmin     = "admin"
	AppRoleDeveloper = "developer"
	AppRoleReader    = "reader"
	AppRoleTeam      = "team"
)

const (
	// appSigninPurpose names a sealed app client secret.
	appSigninPurpose = "app-signin"
	// peopleDebounce is how long a people push waits for more changes.
	peopleDebounce = 5 * time.Second
	// maxAppRoles, maxPeopleApps and maxPeopleMembers are the console's
	// limits: 500 roles an app, 200 apps, 500 members an app.
	maxAppRoles      = 500
	maxPeopleApps    = 200
	maxPeopleMembers = 500
	// maxSigninHosts is the most hosts an app client may redirect to.
	maxSigninHosts = 16
	// signinStuckAfter is how long turning on or off may take before it
	// counts as failed.
	signinStuckAfter = 30 * time.Minute
	// Switching people off inside apps: the first wait after a failure,
	// the longest, when to give up, and how many one run tries.
	accountDropFirstWait = time.Minute
	accountDropMaxWait   = 6 * time.Hour
	accountDropGiveUp    = 7 * 24 * time.Hour
	accountDropBatch     = 20
	// appCallMax is the largest answer read from an app.
	appCallMax = 1 << 20
)

// The words people see.
const (
	signinBusyText    = "A personal sign-in change for %s is still in progress. Try again once it is done, in a minute or two."
	signinNotForText  = "%s can't sign people in with Hatchyard, so personal sign-in isn't available for it."
	signinUpgradeText = "Upgrade %s to the newest version first: personal sign-in needs it."
	signinStoppedText = "Start %s first, then change personal sign-in."
	signinNoHostsText = "%s has no address yet, so nobody could sign in to it. Try again once it is installed."
	signinIPModeText  = "Personal sign-in needs a server with a domain: on this server every visitor arrives through your own proxy."
	signinFailedOn    = "The app didn't start with personal sign-in. Try again, or turn it off."
	signinFailedOff   = "The app didn't start again after personal sign-in was turned off. Try again."
	signinStuckText   = "The app didn't finish restarting within 30 minutes. Try again."
	signinMovedText   = "The app's address changed; turn personal sign-in off and on again to use the new address."
	signinMainRefused = "%s doesn't belong to the team, so people couldn't sign in to %s there. Add the domain to the team first."
)

const (
	// teamCheckEvery is how often the team's members are read fresh, to
	// find people who left without any change on this server.
	teamCheckEvery = 10 * time.Minute
	// accountDropRunMax bounds one run of switch-offs.
	accountDropRunMax = 5 * time.Minute
)

var appAccountIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,100}$`)

// appAccountsState is the gateway's memory for app accounts.
type appAccountsState struct {
	// mu makes personal sign-in changes one at a time.
	mu sync.Mutex
	// pushMu makes people pushes one at a time.
	pushMu sync.Mutex

	dirtyMu sync.Mutex
	dirty   bool
	timer   *time.Timer
	ctx     context.Context // RunDoor's; nil until it runs
	// debounce overrides peopleDebounce (tests).
	debounce time.Duration
	// http calls into apps (nil: appCallHTTP).
	http *http.Client

	// The team check (checkTeam): when the members were last read fresh,
	// and a hash of them then.
	teamMu      sync.Mutex
	teamChecked time.Time
	teamHash    string

	// The switch-off runs: one at a time, off the tick (dropsWG lets tests
	// wait for one).
	dropsRunning atomic.Bool
	dropsWG      sync.WaitGroup

	// failSave, when set, makes the save after the console's PUT fail
	// (tests).
	failSave func() error

	// The building blocks that can sign people in (appaccounts_bundles.go):
	// what their hatchyard.yaml says, read once from the embedded catalog
	// (tests set it), and where their sign-in Secret is written
	// (SetSigninSecrets), nil outside a cluster.
	blocksOnce sync.Once
	blocks     map[string]bundleLogin
	writer     atomic.Pointer[signinSecretsBox]
}

// appClientRequest is PUT /api/door/app-client's body.
type appClientRequest struct {
	App           string   `json:"app"`
	RedirectPaths []string `json:"redirect_paths"`
	Hosts         []string `json:"hosts"`
	NewSecret     bool     `json:"new_secret"`
}

// appClientAnswer is its answer. ClientSecret is set only when the client
// was made or a new secret was asked for.
type appClientAnswer struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret,omitempty"`
	Issuer       string   `json:"issuer"`
	Hosts        []string `json:"hosts"`
	Refused      []string `json:"refused"`
}

// peopleApp is one app in PUT /api/door/people.
type peopleApp struct {
	App         string            `json:"app"`
	MemberScope string            `json:"member_scope"`
	Members     []int64           `json:"members"`
	Roles       map[string]string `json:"roles"`
}

// peopleRequest is PUT /api/door/people's body: the whole list.
type peopleRequest struct {
	Version int64       `json:"version"`
	Apps    []peopleApp `json:"apps"`
}

// peopleAnswer is its answer: the people the console dropped (not on the
// team), by app.
type peopleAnswer struct {
	Version int64              `json:"version"`
	Dropped map[string][]int64 `json:"dropped"`
}

// peopleStale is its 409 answer.
type peopleStale struct {
	Error string `json:"error"`
	Have  int64  `json:"have"`
}

func (c *doorClient) appClientURL() string {
	return c.Issuer + "/api/door/app-client?install=" + strconv.FormatInt(c.InstallID, 10)
}

func (c *doorClient) peopleURL() string {
	return c.Issuer + "/api/door/people?install=" + strconv.FormatInt(c.InstallID, 10)
}

// loginRecipe is the recipe app a runs when it can sign people in with
// Hatchyard (login method oidc), or nil.
func (g *Gateway) loginRecipe(a App) *recipes.Recipe {
	if a.Template != "" {
		return nil
	}
	r, ok := g.recipes[a.Recipe]
	if !ok || r.LoginMethod() != recipes.LoginOIDC {
		return nil
	}
	return r
}

// signinActive says the app is to have its sign-in settings: on, turning
// on, or failed on the way.
func signinActive(s store.AppSignin) bool { return s.WantOn }

// signinListed says the app goes in the people list: on or turning on.
func signinListed(s store.AppSignin) bool {
	return s.State == SigninOn || s.State == SigninTurningOn
}

// fillSignin fills a's personal sign-in from row (nil: never set).
func (g *Gateway) fillSignin(a *App, row *store.AppSignin) {
	r := g.loginRecipe(*a)
	ps := &AppPersonalSignin{Available: r != nil, State: SigninOff}
	if row != nil {
		ps.State, ps.Message = row.State, row.Message
	}
	if r != nil && ps.State == SigninOff && ps.Message == "" && (a.RecipeVersion != r.Version || a.RecipeRevision != r.Revision) {
		ps.Message = fmt.Sprintf(signinUpgradeText, a.Name)
	}
	a.PersonalSignin = ps
	a.SigninURL = ""
	if ps.State == SigninOn && r != nil && r.Login.StartPath != "" && len(a.Hosts) > 0 {
		a.SigninURL = "https://" + a.Hosts[0] + r.Login.StartPath
	}
}

// fillSigninOne fills one app's personal sign-in from the store.
func (g *Gateway) fillSigninOne(a *App) {
	row, err := g.store.AppSignin(a.ID)
	if err != nil {
		g.fillSignin(a, nil)
		return
	}
	g.fillSignin(a, &row)
}

// fillSigninAll fills every app's personal sign-in.
func (g *Gateway) fillSigninAll(apps []App) {
	rows, _ := g.store.AppSignins()
	by := map[string]*store.AppSignin{}
	for i := range rows {
		by[rows[i].AppID] = &rows[i]
	}
	for i := range apps {
		g.fillSignin(&apps[i], by[apps[i].ID])
	}
}

// SetPersonalSignin turns personal sign-in on or off for app id. It is a
// person's click: the app restarts for about a minute.
func (g *Gateway) SetPersonalSignin(ctx context.Context, keyName, id string, on bool) (App, error) {
	g.accts.mu.Lock()
	defer g.accts.mu.Unlock()
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return App{}, err
	}
	err = g.changeSignin(ctx, keyName, a, on)
	summary := fmt.Sprintf(`{"app":%q,"name":%q,"on":%t}`, a.ID, a.Name, on)
	if err != nil {
		g.audit(ctx, keyName, "apps.personal_signin", summary, StatusRefused, sentenceOf(err))
		return App{}, err
	}
	g.audit(ctx, keyName, "apps.personal_signin", summary, StatusOK, "")
	return g.GetApp(ctx, id)
}

func (g *Gateway) changeSignin(ctx context.Context, keyName string, a App, on bool) error {
	r := g.loginRecipe(a)
	cur, err := g.store.AppSignin(a.ID)
	if errors.Is(err, store.ErrNotFound) {
		cur, err = store.AppSignin{AppID: a.ID, State: SigninOff}, nil
	}
	if err != nil {
		return err
	}
	switch {
	case on && r == nil:
		return refuse(http.StatusConflict, signinNotForText, a.Name)
	case cur.State == SigninTurningOn || cur.State == SigninTurningOff:
		return refuseFor(ReasonBusy, http.StatusConflict, signinBusyText, a.Name)
	case on && cur.State == SigninOn, !on && cur.State == SigninOff:
		return nil // nothing to change, and no restart
	case g.ipMode():
		return refuse(http.StatusConflict, "%s", signinIPModeText)
	case g.doorClientNow() == nil:
		return refuseFor(ReasonNoDoor, http.StatusConflict, "%s", accessNoDoorText)
	case a.State == "stopped" || a.Stopped != nil:
		return refuseFor(ReasonAppStopped, http.StatusConflict, signinStoppedText, a.Name)
	case a.UpgradeTo != nil || a.State == "installing" || a.State == "removing" || a.State == "starting":
		return refuseFor(ReasonBusy, http.StatusConflict, "%s is being installed, upgraded, started or removed. Change personal sign-in once that is done.", a.Name)
	case a.State != "running" && a.State != "needs-setup" && a.State != "sleeping":
		return refuseFor(ReasonNotRunning, http.StatusConflict, "%s is %s, not running. Change personal sign-in once it runs.", a.Name, a.State)
	case on && (a.RecipeVersion != r.Version || a.RecipeRevision != r.Revision):
		return refuse(http.StatusConflict, signinUpgradeText, a.Name)
	case on && len(a.Hosts) == 0:
		return refuse(http.StatusConflict, signinNoHostsText, a.Name)
	}
	if err := g.appBusy(a, "Change personal sign-in for"); err != nil {
		return err
	}
	if on {
		return g.turnSigninOn(ctx, keyName, a, r, cur)
	}
	return g.turnSigninOff(ctx, keyName, a, cur)
}

// redeployForSignin queues the app's deploy at its own revision.
func (g *Gateway) redeployForSignin(ctx context.Context, keyName string, a App) error {
	_, err := g.QueueInstall(ctx, keyName, InstallInput{Kind: "recipe", Action: "upgrade", App: a.ID, RequestedBy: keyName + ", for personal sign-in"})
	return err
}

func (g *Gateway) turnSigninOn(ctx context.Context, keyName string, a App, r *recipes.Recipe, cur store.AppSignin) error {
	c := g.doorClientNow()
	if g.secrets == nil {
		return refuse(http.StatusConflict, "this server keeps no secrets (it has no master key), so it cannot keep an app's sign-in secret")
	}
	req := appClientRequestFor(a, r, len(cur.Secret) == 0)
	ans, sealed, abandon, err := g.takeSigninClient(ctx, c, a.ID, a.Name, req, cur)
	if err != nil {
		return err
	}
	msg := refusedNote(ans.Refused)
	now := g.now().UTC()
	if _, err := g.store.UpdateAppSignin(a.ID, func(s *store.AppSignin) error {
		if g.accts.failSave != nil {
			if err := g.accts.failSave(); err != nil {
				return err
			}
		}
		s.State, s.WantOn, s.Message = SigninTurningOn, true, msg
		s.ClientID, s.Issuer, s.Secret, s.ClientLive, s.UpdatedAt = ans.ClientID, ans.Issuer, sealed, true, now
		s.Hosts = req.Hosts
		return nil
	}); err != nil {
		return abandon(fmt.Errorf("the app's sign-in could not be saved: %w", err))
	}
	if err := g.redeployForSignin(ctx, keyName, a); err != nil {
		// Back as it was; the console's client goes again at the next
		// tick when the app is not to have it.
		_, _ = g.store.UpdateAppSignin(a.ID, func(s *store.AppSignin) error {
			s.State, s.WantOn, s.Message, s.UpdatedAt = cur.State, cur.WantOn, cur.Message, now
			return nil
		})
		g.kickDoor()
		return err
	}
	g.markPeopleDirty()
	return nil
}

func (g *Gateway) turnSigninOff(ctx context.Context, keyName string, a App, cur store.AppSignin) error {
	now := g.now().UTC()
	if _, err := g.store.UpdateAppSignin(a.ID, func(s *store.AppSignin) error {
		s.State, s.WantOn, s.Message, s.UpdatedAt = SigninTurningOff, false, "", now
		return nil
	}); err != nil {
		return fmt.Errorf("the app's sign-in could not be saved: %w", err)
	}
	if err := g.redeployForSignin(ctx, keyName, a); err != nil {
		_, _ = g.store.UpdateAppSignin(a.ID, func(s *store.AppSignin) error {
			s.State, s.WantOn, s.Message, s.UpdatedAt = cur.State, cur.WantOn, cur.Message, now
			return nil
		})
		return err
	}
	// The console refuses sign-in to the app from the next copy on.
	g.markPeopleDirty()
	return nil
}

// appClientRequestFor is the app client the gateway asks for: the
// recipe's redirect paths on the app's hosts (at most 16).
func appClientRequestFor(a App, r *recipes.Recipe, newSecret bool) appClientRequest {
	hosts := slices.Clone(a.Hosts)
	if len(hosts) > maxSigninHosts {
		hosts = hosts[:maxSigninHosts]
	}
	return appClientRequest{App: a.ID, RedirectPaths: slices.Clone(r.Login.RedirectPaths), Hosts: hosts, NewSecret: newSecret}
}

// takeSigninClient asks the console for the sign-in client of id (an app
// id or bundleSigninID), named name in what people read, and checks the
// answer: the console's own issuer, the main host not refused, and a
// secret it sends sealed (or the one cur holds already). abandon turns
// the console's client off again, unless cur is to have it anyway, and
// returns its error: the caller uses it for any failure before the client
// is saved.
func (g *Gateway) takeSigninClient(ctx context.Context, c *doorClient, id, name string, req appClientRequest, cur store.AppSignin) (ans appClientAnswer, sealed []byte, abandon func(error) error, err error) {
	ans, err = g.putAppClient(ctx, c, req)
	if err == nil && ans.ClientSecret == "" && (len(cur.Secret) == 0 || ans.ClientID != cur.ClientID) && !req.NewSecret {
		// A client this gateway holds no secret for: ask for a new one.
		req.NewSecret = true
		ans, err = g.putAppClient(ctx, c, req)
	}
	if err != nil {
		return ans, nil, nil, err
	}
	// From here the console's client is on.
	abandon = func(err error) error {
		if !cur.WantOn {
			g.deleteAppClient(ctx, c, id)
		}
		return err
	}
	if ans.Issuer != c.Issuer {
		return ans, nil, nil, abandon(refuse(http.StatusBadGateway, "the console answered for another address than its own, so personal sign-in was not turned on"))
	}
	if slices.Contains(ans.Refused, req.Hosts[0]) {
		return ans, nil, nil, abandon(refuse(http.StatusConflict, signinMainRefused, req.Hosts[0], name))
	}
	sealed = cur.Secret
	if ans.ClientSecret != "" {
		if sealed, err = g.secrets.SealInternal(appSigninPurpose, id+"/"+ans.ClientID, []byte(ans.ClientSecret)); err != nil {
			return ans, nil, nil, abandon(fmt.Errorf("the sign-in secret could not be sealed: %w", err))
		}
	} else if len(sealed) == 0 || ans.ClientID != cur.ClientID {
		return ans, nil, nil, abandon(refuse(http.StatusBadGateway, "the console sent no sign-in secret for %s, so personal sign-in was not turned on; try again", name))
	}
	return ans, sealed, abandon, nil
}

// refusedNote is the note about addresses the console refused, or "".
func refusedNote(refused []string) string {
	if len(refused) == 0 {
		return ""
	}
	return "These addresses can't use personal sign-in because they don't belong to the team: " + strings.Join(refused, ", ") + "."
}

// signinReported moves an app's personal sign-in on when the agent
// reports the app after its deploy.
func (g *Gateway) signinReported(ctx context.Context, id, state string) {
	if state != "running" && state != "needs-setup" && state != "failed" {
		return
	}
	changed := false
	_, err := g.store.UpdateAppSignin(id, func(s *store.AppSignin) error {
		ok := state != "failed"
		switch {
		case s.State == SigninTurningOn && ok:
			s.State, s.Message = SigninOn, keepRefusedNote(s.Message)
		case s.State == SigninTurningOn:
			s.State, s.Message = SigninFailed, signinFailedOn
		case s.State == SigninTurningOff && ok:
			s.State, s.Message = SigninOff, ""
		case s.State == SigninTurningOff:
			s.State, s.Message = SigninFailed, signinFailedOff
		case s.State == SigninFailed && ok && s.Message != signinMovedText:
			// The app runs again (a later deploy, a restart): it runs
			// with the settings it is to have. An address change stays
			// failed until a person turns sign-in off and on.
			s.State, s.Message = SigninOff, ""
			if s.WantOn {
				s.State = SigninOn
			}
		default:
			return errSleepSkip
		}
		s.UpdatedAt = g.now().UTC()
		changed = true
		return nil
	})
	if err != nil && !errors.Is(err, errSleepSkip) {
		g.doorLog().WarnContext(ctx, "app accounts: an app's personal sign-in could not be moved on", "kind", "door", "app", id, "err", err.Error())
	}
	if changed {
		g.markPeopleDirty()
		g.kickDoor() // the console's client goes once sign-in is off
	}
}

// keepRefusedNote keeps a note about refused addresses.
func keepRefusedNote(msg string) string {
	if strings.HasPrefix(msg, "These addresses") {
		return msg
	}
	return ""
}

// appSigninLogin is the sign-in client to render into app a's settings,
// or nil when it is not to have them.
func (g *Gateway) appSigninLogin(a App) (map[string]string, error) {
	if g.loginRecipe(a) == nil {
		return nil, nil
	}
	s, err := g.store.AppSignin(a.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !signinActive(s) || len(s.Secret) == 0 || s.ClientID == "" {
		return nil, nil
	}
	secret, err := g.secrets.OpenInternal(appSigninPurpose, a.ID+"/"+s.ClientID, s.Secret)
	if err != nil {
		return nil, fmt.Errorf("the sign-in secret of app %s could not be opened with this gateway's master key", a.ID)
	}
	return map[string]string{recipes.LoginClientID: s.ClientID, recipes.LoginClientSecret: string(secret), recipes.LoginIssuer: s.Issuer}, nil
}

// --- the console calls ---

// doorConsoleRaw sends in to a console address with the door client's
// credentials: the status and the answer, never logged. err is set only
// when the console could not be reached or read.
func (g *Gateway) doorConsoleRaw(ctx context.Context, c *doorClient, method, u string, in any) (int, []byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, method, u, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(c.Secret))
	resp, err := g.doorHTTP().Do(req)
	if err != nil {
		return 0, nil, errors.New("the console could not be reached")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, doorAnswerMax))
	if err != nil {
		return resp.StatusCode, nil, errors.New("the console's answer could not be read")
	}
	return resp.StatusCode, b, nil
}

// consoleSaid is the console's own reason in an error answer, cut short.
func consoleSaid(b []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) != nil || e.Error == "" {
		return ""
	}
	return capText(e.Error, 300)
}

// putAppClient asks the console for the app's sign-in client.
func (g *Gateway) putAppClient(ctx context.Context, c *doorClient, req appClientRequest) (appClientAnswer, error) {
	status, b, err := g.doorConsoleRaw(ctx, c, http.MethodPut, c.appClientURL(), req)
	if err != nil {
		return appClientAnswer{}, refuse(http.StatusServiceUnavailable, "The console could not be reached to set up personal sign-in. Try again in a minute.")
	}
	if status != http.StatusOK {
		if why := consoleSaid(b); why != "" && status/100 == 4 && status != http.StatusUnauthorized && status != http.StatusTooManyRequests {
			return appClientAnswer{}, refuse(http.StatusConflict, "The console refused personal sign-in for this app: %s", why)
		}
		return appClientAnswer{}, refuse(http.StatusServiceUnavailable, "The console could not set up personal sign-in right now (it answered %d). Try again in a minute.", status)
	}
	ans, err := parseAppClientAnswer(b)
	if err != nil {
		return appClientAnswer{}, refuse(http.StatusBadGateway, "The console's answer could not be understood, so personal sign-in was not turned on.")
	}
	return ans, nil
}

var appClientIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// parseAppClientAnswer reads PUT /api/door/app-client's answer, strictly.
func parseAppClientAnswer(b []byte) (appClientAnswer, error) {
	var ans appClientAnswer
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ans); err != nil {
		return ans, err
	}
	u, err := url.Parse(ans.Issuer)
	switch {
	case !appClientIDRe.MatchString(ans.ClientID):
		return ans, errors.New("no client id")
	case err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "":
		return ans, errors.New("no issuer")
	case len(ans.ClientSecret) > 512:
		return ans, errors.New("the secret is too long")
	}
	return ans, nil
}

// deleteAppClient turns the app's client off at the console; true when it
// is off (also when the console had none).
func (g *Gateway) deleteAppClient(ctx context.Context, c *doorClient, appID string) bool {
	status, _, err := g.doorConsoleRaw(ctx, c, http.MethodDelete, c.appClientURL()+"&app="+url.QueryEscape(appID), nil)
	if err != nil || (status/100 != 2 && status != http.StatusNotFound) {
		g.doorLog().WarnContext(ctx, "app accounts: the console could not turn an app's sign-in client off; trying again next minute", "kind", "door", "app", appID, "status", status)
		return false
	}
	return true
}

// --- the people list ---

// markPeopleDirty asks for a people push, coalesced with others for a
// few seconds.
func (g *Gateway) markPeopleDirty() {
	s := &g.accts
	s.dirtyMu.Lock()
	defer s.dirtyMu.Unlock()
	s.dirty = true
	if s.timer != nil || s.ctx == nil {
		return // one is coming, or RunDoor sends it at its next tick
	}
	d := s.debounce
	if d <= 0 {
		d = peopleDebounce
	}
	ctx := s.ctx
	// The push counts as background work (WaitBackground) from now:
	// stopPeoplePush gives the count back when it stops the timer first.
	g.bg.Add(1)
	s.timer = time.AfterFunc(d, func() {
		defer g.bg.Done()
		s.dirtyMu.Lock()
		s.timer = nil
		s.dirtyMu.Unlock()
		if ctx.Err() != nil {
			return // the door stopped; the list goes at its next start
		}
		g.flushPeople(ctx)
	})
}

// stopPeoplePush ends the coalesced people push when the door stops: no
// push is started after, and one waiting is not sent.
func (g *Gateway) stopPeoplePush() {
	s := &g.accts
	s.dirtyMu.Lock()
	defer s.dirtyMu.Unlock()
	s.ctx = nil
	if s.timer != nil && s.timer.Stop() {
		s.timer = nil
		g.bg.Done()
	}
}

// flushPeople sends the people list when it changed; a failure is tried
// again at the next tick.
func (g *Gateway) flushPeople(ctx context.Context) {
	s := &g.accts
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	s.dirtyMu.Lock()
	if !s.dirty {
		s.dirtyMu.Unlock()
		return
	}
	s.dirty = false
	s.dirtyMu.Unlock()
	if err := g.pushPeople(ctx); err != nil {
		s.dirtyMu.Lock()
		s.dirty = true
		s.dirtyMu.Unlock()
		g.doorLog().WarnContext(ctx, "app accounts: the console could not be sent who may sign in to the apps; trying again next minute", "kind", "door", "err", err.Error())
	}
}

// An app lists at most model.MaxMembers people, which must fit the
// console's maxPeopleMembers (this fails to compile when it does not).
const _ = uint(maxPeopleMembers - model.MaxMembers)

// sentMembers are an app's listed members as the console is sent them:
// at most maxPeopleMembers. eligibleOn uses the same list, so no one is
// counted as able to sign in who the console was never told of.
func sentMembers(a App) []int64 {
	members := slices.Clone(a.Members)
	if members == nil {
		members = []int64{}
	}
	if len(members) > maxPeopleMembers {
		members = members[:maxPeopleMembers]
	}
	return members
}

// peopleOf is the people list of apps (with their rows), roles mapped to
// account ids through team.
func peopleOf(apps []App, team []DoorMember) []peopleApp {
	byEmail := map[string]DoorMember{}
	for _, m := range team {
		byEmail[strings.ToLower(m.Email)] = m
	}
	out := []peopleApp{}
	for _, a := range apps {
		members, scope := sentMembers(a), curScope(a)
		if _, ok := bundleOfSignin(a.ID); ok {
			// A building block lets the whole team in: the console refuses
			// one sent with a list.
			members, scope = []int64{}, MemberScopeTeam
		}
		roles := map[string]string{}
		for email, role := range a.Roles {
			if m, ok := byEmail[strings.ToLower(email)]; ok && len(roles) < maxAppRoles {
				roles[strconv.FormatInt(m.ID, 10)] = role
			}
		}
		out = append(out, peopleApp{App: a.ID, MemberScope: scope, Members: members, Roles: roles})
	}
	return out
}

// pushPeople sends the console who may sign in to each app whose
// personal sign-in is on or turning on, then queues anyone who no longer
// may to be switched off inside the app.
func (g *Gateway) pushPeople(ctx context.Context) error {
	c := g.doorClientNow()
	if c == nil {
		return nil
	}
	rows, err := g.store.AppSignins()
	if err != nil {
		return err
	}
	var apps, blocks []App
	byApp := map[string]store.AppSignin{}
	roles := false
	for _, row := range rows {
		if name, ok := bundleOfSignin(row.AppID); ok {
			// A building block: kept in line while it is installed, on or
			// off (the accounts its sign-in made stay in it); listed for
			// the console only while sign-in is on, as the whole team with
			// the people's own roles in it.
			if _, installed := g.registeredBundle(name); !installed {
				continue
			}
			a, err := g.bundleAsApp(name)
			if err != nil {
				return err
			}
			blocks = append(blocks, a)
			byApp[a.ID] = row
			roles = true // a block's accounts follow each person's role
			if signinListed(row) {
				apps = append(apps, a)
			}
			continue
		}
		if !signinListed(row) {
			continue
		}
		a, _, err := g.store.GetApp(row.AppID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if a.State == "removed" || a.State == "removing" {
			continue
		}
		apps = append(apps, a)
		byApp[a.ID] = row
		roles = roles || len(a.Roles) > 0
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].ID < apps[j].ID })
	if len(apps) > maxPeopleApps {
		g.doorLog().WarnContext(ctx, "app accounts: more apps have personal sign-in than the console takes; the rest refuse sign-in", "kind", "door", "apps", len(apps))
		apps = apps[:maxPeopleApps]
	}
	team, terr := g.DoorMembers(ctx)
	if terr != nil && roles {
		// Without the team a role could not be sent, and a person lowered
		// on an app would have their team role: wait.
		return fmt.Errorf("the team's members could not be read for the apps' roles: %w", terr)
	}
	req := peopleRequest{Apps: peopleOf(apps, team)}
	v, err := g.store.NextPeopleVersion(0)
	if err != nil {
		return err
	}
	for range 3 {
		req.Version = v
		status, b, err := g.doorConsoleRaw(ctx, c, http.MethodPut, c.peopleURL(), req)
		if err != nil {
			return err
		}
		switch {
		case status == http.StatusConflict:
			var st peopleStale
			if json.Unmarshal(b, &st) != nil || st.Error != "stale" || st.Have <= 0 {
				return fmt.Errorf("the console refused the people list (409)")
			}
			if v, err = g.store.NextPeopleVersion(st.Have + 1); err != nil {
				return err
			}
			continue
		case status == http.StatusNotFound:
			g.doorLog().WarnContext(ctx, "app accounts: the console takes no people list yet", "kind", "door")
			return nil
		case status/100 != 2:
			return fmt.Errorf("the console answered %d to the people list", status)
		}
		var ans peopleAnswer
		if err := json.Unmarshal(b, &ans); err != nil {
			return errors.New("the console's answer to the people list was not understood")
		}
		for app, ids := range ans.Dropped {
			g.doorLog().InfoContext(ctx, "app accounts: the console left out people who are not on the team", "kind", "door", "app", app, "people", len(ids))
		}
		if terr == nil {
			g.notePeople(ctx, append(slices.DeleteFunc(slices.Clone(apps), func(a App) bool {
				_, block := bundleOfSignin(a.ID)
				return block
			}), blocks...), byApp, team)
		}
		return nil
	}
	return errors.New("the console kept calling the people list stale")
}

// eligibleOn is who may sign in to app a, by account id, with their
// email: the whole team, or the people listed who are on the team and
// the team's admins.
func eligibleOn(a App, team []DoorMember) map[int64]string {
	out := map[int64]string{}
	listed := sentMembers(a)
	_, block := bundleOfSignin(a.ID)
	for _, m := range team {
		if block || curScope(a) == MemberScopeTeam || m.Role == AppRoleAdmin || slices.Contains(listed, m.ID) {
			out[m.ID] = strings.ToLower(m.Email)
		}
	}
	return out
}

// notePeople compares who may sign in to each app with who could at the
// last push: those who could and cannot now are queued to be switched
// off inside the app; those who may again are taken off the queue.
func (g *Gateway) notePeople(ctx context.Context, apps []App, rows map[string]store.AppSignin, team []DoorMember) {
	for _, a := range apps {
		now := eligibleOn(a, team)
		old := rows[a.ID].People
		for id, email := range old {
			if _, ok := now[id]; !ok {
				if err := g.store.AddAccountDrop(a.ID, id, email); err != nil {
					g.doorLog().ErrorContext(ctx, "app accounts: a person to switch off could not be queued", "kind", "door", "app", a.ID, "account", id, "err", err.Error())
					return // the next push finds them again
				}
			}
		}
		for id := range now {
			if _, ok := old[id]; !ok {
				_ = g.store.DeleteAccountDrop(a.ID, id)
			}
		}
		if name, ok := bundleOfSignin(a.ID); ok {
			g.noteBlockRoles(ctx, name, a, now, team)
		}
		if _, err := g.store.UpdateAppSignin(a.ID, func(s *store.AppSignin) error {
			s.People = now
			return nil
		}); err != nil {
			g.doorLog().ErrorContext(ctx, "app accounts: who may sign in to an app could not be kept", "kind", "door", "app", a.ID, "err", err.Error())
		}
	}
}

// --- the tick ---

// appAccountsTick brings the app clients in line with what each app is to
// have, finds people who left the team, sends the people when they
// changed, and starts the switch-offs due (off the tick: a hung app never
// holds up the door). DoorTick calls it every minute and after a kick.
func (g *Gateway) appAccountsTick(ctx context.Context) {
	g.reconcileSignins(ctx)
	g.checkTeam(ctx)
	g.accts.dirtyMu.Lock()
	waiting := g.accts.timer != nil // the coalesced push is on its way
	g.accts.dirtyMu.Unlock()
	if !waiting {
		g.flushPeople(ctx)
	}
	g.startAccountDrops(ctx)
}

// reconcileSignins turns off the console's client of every app that is
// gone or is not to have it, gives the console an app's new hosts, and
// fails a change that never finished.
func (g *Gateway) reconcileSignins(ctx context.Context) {
	rows, err := g.store.AppSignins()
	if err != nil {
		return
	}
	for _, row := range rows {
		g.reconcileSignin(ctx, row)
	}
}

// reconcileSignin is reconcileSignins for the app of seen, a row read
// earlier. It holds the change lock and reads the row again, so a person's
// turn-on in between is never undone.
func (g *Gateway) reconcileSignin(ctx context.Context, seen store.AppSignin) {
	g.accts.mu.Lock()
	defer g.accts.mu.Unlock()
	row, err := g.store.AppSignin(seen.AppID)
	if err != nil {
		return
	}
	c := g.doorClientNow()
	now := g.now().UTC()
	if name, ok := bundleOfSignin(row.AppID); ok {
		g.reconcileBundleSignin(ctx, c, name, row, now)
		return
	}
	a, _, err := g.store.GetApp(row.AppID)
	gone := errors.Is(err, store.ErrNotFound) || (err == nil && a.State == "removed")
	if err != nil && !gone {
		return
	}
	switch {
	case gone:
		if row.ClientLive && (c == nil || !g.deleteAppClient(ctx, c, row.AppID)) {
			return
		}
		if err := g.store.DeleteAppSignin(row.AppID); err == nil {
			g.markPeopleDirty()
		}
	case !row.WantOn && row.ClientLive && row.State != SigninTurningOff:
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
	case row.WantOn && row.ClientLive && (row.State == SigninOn || row.State == SigninFailed) && c != nil:
		g.syncSigninHosts(ctx, c, a, row)
	}
}

// syncSigninHosts gives the console the app's hosts when they changed
// since it was last told. A new main host (the one the app's settings
// name) fails the app's sign-in until a person turns it off and on: the
// gateway never restarts the app by itself.
func (g *Gateway) syncSigninHosts(ctx context.Context, c *doorClient, a App, row store.AppSignin) {
	r := g.loginRecipe(a)
	if r == nil || len(a.Hosts) == 0 {
		return
	}
	req := appClientRequestFor(a, r, false)
	if slices.Equal(req.Hosts, row.Hosts) {
		return
	}
	if _, err := g.putAppClient(ctx, c, req); err != nil {
		g.doorLog().WarnContext(ctx, "app accounts: the console could not be given an app's new addresses; trying again next minute", "kind", "door", "app", a.ID, "err", sentenceOf(err))
		return
	}
	moved := len(row.Hosts) > 0 && row.Hosts[0] != req.Hosts[0]
	_, _ = g.store.UpdateAppSignin(a.ID, func(s *store.AppSignin) error {
		s.Hosts = req.Hosts
		if moved && s.WantOn {
			s.State, s.Message, s.UpdatedAt = SigninFailed, signinMovedText, g.now().UTC()
		}
		return nil
	})
	if moved {
		g.markPeopleDirty()
	}
}

// checkTeam reads the team's members (fresh every teamCheckEvery) while
// any app has personal sign-in, and asks for a people push when they
// changed: that is how someone who left the team, with no change on this
// server, comes off the apps they could sign in to.
func (g *Gateway) checkTeam(ctx context.Context) {
	if g.doorClientNow() == nil {
		return
	}
	rows, err := g.store.AppSignins()
	if err != nil || !slices.ContainsFunc(rows, func(r store.AppSignin) bool {
		_, block := bundleOfSignin(r.AppID) // kept in line while off too
		return block || signinListed(r)
	}) {
		return
	}
	s := &g.accts
	s.teamMu.Lock()
	defer s.teamMu.Unlock()
	if now := g.now(); s.teamChecked.IsZero() || now.Sub(s.teamChecked) >= teamCheckEvery {
		g.door.members.reset()
		s.teamChecked = now
	}
	team, err := g.DoorMembers(ctx)
	if err != nil {
		return
	}
	if h := teamHash(team); h != s.teamHash {
		s.teamHash = h
		g.markPeopleDirty()
	}
}

// teamHash is a digest of the team's members: id, email and role.
func teamHash(team []DoorMember) string {
	ms := slices.Clone(team)
	sort.Slice(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })
	var b strings.Builder
	for _, m := range ms {
		fmt.Fprintf(&b, "%d\x00%s\x00%s\n", m.ID, strings.ToLower(m.Email), m.Role)
	}
	return b.String()
}

// startAccountDrops runs the switch-offs due in their own goroutine, one
// run at a time, each run at most accountDropRunMax.
func (g *Gateway) startAccountDrops(ctx context.Context) {
	s := &g.accts
	if !s.dropsRunning.CompareAndSwap(false, true) {
		return
	}
	s.dropsWG.Add(1)
	g.goBackground(func() {
		defer s.dropsWG.Done()
		defer s.dropsRunning.Store(false)
		cctx, cancel := context.WithTimeout(ctx, accountDropRunMax)
		defer cancel()
		obs.Safely(cctx, "switching people off inside apps", func() { g.runAccountDrops(cctx) })
	})
}

// --- switching people off inside apps ---

// accountDropWait is how long a drop waits after its tries-th failure.
func accountDropWait(tries int) time.Duration {
	w := accountDropFirstWait
	for i := 1; i < tries && w < accountDropMaxWait; i++ {
		w *= 2
	}
	return min(w, accountDropMaxWait)
}

// runAccountDrops switches off the people due, inside their apps.
func (g *Gateway) runAccountDrops(ctx context.Context) {
	ds, err := g.store.AccountDrops(g.now().UTC(), accountDropBatch)
	if err != nil {
		g.doorLog().ErrorContext(ctx, "app accounts: the people to switch off could not be read", "kind", "door", "err", err.Error())
		return
	}
	for _, d := range ds {
		if ctx.Err() != nil {
			return
		}
		now := g.now().UTC()
		if err := g.switchOff(ctx, d); err != nil {
			if !d.SeenAt.IsZero() && now.Sub(d.SeenAt) >= accountDropGiveUp {
				g.doorLog().WarnContext(ctx, "app accounts: a person could not be switched off inside an app for 7 days; giving up (the console refuses their sign-in)",
					"kind", "door", "app", d.AppID, "account", d.AccountID, "err", err.Error())
			} else {
				if ferr := g.store.AccountDropFailed(d, now, now.Add(accountDropWait(d.Tries+1))); ferr != nil {
					g.doorLog().ErrorContext(ctx, "app accounts: a failed switch-off could not be recorded", "kind", "door", "err", ferr.Error())
				}
				continue
			}
		}
		if err := g.store.DeleteAccountDrop(d.AppID, d.AccountID); err != nil {
			g.doorLog().ErrorContext(ctx, "app accounts: a switched-off person could not be marked done", "kind", "door", "err", err.Error())
		}
	}
}

// switchOff runs the app's disable call for one person; nil when they
// are off (or there is nothing to switch off).
func (g *Gateway) switchOff(ctx context.Context, d store.AccountDrop) error {
	if name, ok := bundleOfSignin(d.AppID); ok {
		return g.switchOffInBundle(ctx, name, d)
	}
	a, _, err := g.store.GetApp(d.AppID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if a.State == "removed" {
		return nil
	}
	if row, err := g.store.AppSignin(d.AppID); err == nil {
		if _, back := row.People[d.AccountID]; back {
			return nil // they may sign in again
		}
	}
	r, ok := g.recipes[a.Recipe]
	if !ok || r.Login == nil {
		return nil
	}
	dis, err := r.Login.DisableCalls()
	if err != nil || dis == nil {
		return nil // the app needs no call
	}
	email := d.Email
	if email == "" {
		return errors.New("the person's email is not known")
	}
	if a.State != "running" && a.State != "needs-setup" {
		return fmt.Errorf("the app is %s", a.State)
	}
	return g.callDisable(ctx, a, r, dis, email)
}

// appCallHTTP is the client the gateway calls apps with: 15 s, no
// redirects.
func (g *Gateway) appCallHTTP() *http.Client {
	if g.accts.http != nil {
		return g.accts.http
	}
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// appCall sends one JSON call to the app and decodes its JSON answer into
// out (when not nil). Neither is ever logged.
func (g *Gateway) appCall(ctx context.Context, method, u, token string, in any, out any) error {
	auth := ""
	if token != "" {
		auth = "Bearer " + token
	}
	return g.appCallAuth(ctx, method, u, auth, in, out)
}

// appStatusError is an app's answer other than 2xx.
type appStatusError struct{ status int }

func (e *appStatusError) Error() string { return fmt.Sprintf("the app answered %d", e.status) }

// appAnswered says err is an app's answer with status.
func appAnswered(err error, status int) bool {
	var se *appStatusError
	return errors.As(err, &se) && se.status == status
}

// appCallAuth is appCall with the whole Authorization header (none when
// auth is empty).
func (g *Gateway) appCallAuth(ctx context.Context, method, u, auth string, in any, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := g.appCallHTTP().Do(req)
	if err != nil {
		return errors.New("the app could not be reached")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, appCallMax))
	if err != nil {
		return errors.New("the app's answer could not be read")
	}
	if resp.StatusCode/100 != 2 {
		return &appStatusError{status: resp.StatusCode}
	}
	if out != nil {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if err := dec.Decode(out); err != nil {
			return errors.New("the app's answer was not understood")
		}
	}
	return nil
}

// callDisable signs in to the app as its admin, finds the person's
// account by email and switches it off. No account (they never signed
// in) is nothing to do.
func (g *Gateway) callDisable(ctx context.Context, a App, r *recipes.Recipe, dis *recipes.LoginDisable, email string) error {
	if g.secrets == nil {
		return errors.New("this gateway has no secret store")
	}
	port := 0
	for _, p := range r.Run.Ports {
		if p.Name == dis.Port {
			port = p.Port
		}
	}
	if port == 0 {
		return errors.New("the recipe names no such port")
	}
	user, err := g.secrets.Get(ctx, store.AppSecretScope(a.ID), store.AppOutputPrefix+a.Name+"."+recipes.OutputAdminUsername)
	if err != nil {
		return errors.New("the app's admin login is not kept")
	}
	pass, err := g.secrets.Get(ctx, store.AppSecretScope(a.ID), store.AppOutputPrefix+a.Name+"."+recipes.OutputAdminPassword)
	if err != nil {
		return errors.New("the app's admin login is not kept")
	}
	base := "http://" + g.setupTarget(a, port)
	var signed map[string]any
	err = g.appCall(ctx, http.MethodPost, base+dis.SignIn.Path, "", map[string]string{dis.SignIn.UserField: string(user), dis.SignIn.PasswordField: string(pass)}, &signed)
	clear(pass)
	if err != nil {
		return fmt.Errorf("signing in as the app's admin: %w", err)
	}
	token, _ := signed[dis.SignIn.Token].(string)
	if token == "" {
		return errors.New("the app sent no admin token")
	}
	var found map[string]any
	q := url.Values{dis.Find.Query: {email}}
	if err := g.appCall(ctx, http.MethodGet, base+dis.Find.Path+"?"+q.Encode(), token, nil, &found); err != nil {
		return fmt.Errorf("finding the person's account: %w", err)
	}
	list, _ := found[dis.Find.List].([]any)
	id, matched := "", false
	for _, it := range list {
		m, _ := it.(map[string]any)
		if e, _ := m[dis.Find.Email].(string); !strings.EqualFold(strings.TrimSpace(e), email) {
			continue
		}
		matched = true
		switch v := m[dis.Find.ID].(type) {
		case string:
			id = v
		case json.Number:
			id = v.String()
		}
		break
	}
	if !matched {
		return nil // no account: they never signed in
	}
	if id == "" {
		// The account is there but its id is not one we can read: try
		// again rather than leave it on.
		return errors.New("the app sent the person's account without an id the gateway can read")
	}
	if !appAccountIDRe.MatchString(id) {
		return errors.New("the app's account id is not one the gateway sends back")
	}
	for _, c := range dis.Calls {
		var in any
		if c.JSON != nil {
			in = c.JSON
		}
		path := strings.ReplaceAll(c.Path, "{id}", url.PathEscape(id))
		if err := g.appCall(ctx, c.Method, base+path, token, in, nil); err != nil {
			return fmt.Errorf("switching the account off (%s %s): %w", c.Method, c.Path, err)
		}
	}
	return nil
}

// --- roles ---

// rolesPlan is a checked change to an app's roles.
type rolesPlan struct {
	id      string
	changes map[string]string // email -> role, or team to remove
}

// planRoles checks a change to app id's roles: emails of the team's
// members, each admin, developer, reader or team (which removes it).
func (g *Gateway) planRoles(ctx context.Context, id string, in map[string]string) (rolesPlan, error) {
	if !appIDRe.MatchString(id) {
		return rolesPlan{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	changes, err := parseRoleChanges(in)
	if err != nil {
		return rolesPlan{}, err
	}
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return rolesPlan{}, err
	}
	if a.State == "removing" {
		return rolesPlan{}, refuse(http.StatusConflict, "app %s is being removed", a.Name)
	}
	if err := g.checkRoleChanges(ctx, a.Roles, changes); err != nil {
		return rolesPlan{}, err
	}
	return rolesPlan{id: id, changes: changes}, nil
}

// parseRoleChanges checks the form of a change to roles: at most
// maxAppRoles, each an email address with admin, developer, reader or
// team (which removes it). The emails come back in lower case.
func parseRoleChanges(in map[string]string) (map[string]string, error) {
	if len(in) > maxAppRoles {
		return nil, refuse(http.StatusBadRequest, "at most %d people may have their own role on an app", maxAppRoles)
	}
	changes := map[string]string{}
	for k, v := range in {
		e := strings.ToLower(strings.TrimSpace(k))
		if e == "" || len(e) > 254 || !strings.Contains(e, "@") || strings.ContainsAny(e, " \t\r\n") {
			return nil, refuse(http.StatusBadRequest, "%q is not an email address", capText(k, 100))
		}
		switch v {
		case AppRoleAdmin, AppRoleDeveloper, AppRoleReader, AppRoleTeam:
		default:
			return nil, refuse(http.StatusBadRequest, "a role on an app is admin, developer, reader or team, not %q", capText(v, 40))
		}
		changes[e] = v
	}
	return changes, nil
}

// checkRoleChanges checks changes against the roles they change (cur):
// the limit as they will be once saved, and everyone given a role on the
// team.
func (g *Gateway) checkRoleChanges(ctx context.Context, cur, changes map[string]string) error {
	if n := len(mergeRoles(cur, changes)); n > maxAppRoles {
		return refuse(http.StatusBadRequest, "at most %d people may have their own role on an app; this change would make %d", maxAppRoles, n)
	}
	team, err := g.DoorMembers(ctx)
	if err != nil {
		return err
	}
	onTeam := map[string]bool{}
	for _, m := range team {
		onTeam[strings.ToLower(m.Email)] = true
	}
	var notOn []string
	for e, v := range changes {
		if v != AppRoleTeam && !onTeam[e] {
			notOn = append(notOn, e)
		}
	}
	if len(notOn) > 0 {
		sort.Strings(notOn)
		return refuse(http.StatusBadRequest, "%s is not on the team, so they can't have a role on this app. Invite them to the team first.", notOn[0])
	}
	return nil
}

// mergeRoles is roles with changes made (team takes a person's own role
// away).
func mergeRoles(roles, changes map[string]string) map[string]string {
	next := map[string]string{}
	for e, r := range roles {
		next[e] = r
	}
	for e, r := range changes {
		if r == AppRoleTeam {
			delete(next, e)
		} else {
			next[e] = r
		}
	}
	return next
}

// applyRoles saves a checked change to an app's roles (a merge) and sends
// the people again. Nothing restarts.
func (g *Gateway) applyRoles(ctx context.Context, keyName string, p rolesPlan) (App, error) {
	var before map[string]string
	_, err := g.store.UpdateApp(p.id, func(a *App) error {
		if a.State == "removing" {
			return refuse(http.StatusConflict, "app %s is being removed", a.Name)
		}
		before = a.Roles
		next := mergeRoles(a.Roles, p.changes)
		if len(next) > maxAppRoles {
			return refuse(http.StatusBadRequest, "at most %d people may have their own role on an app", maxAppRoles)
		}
		a.Roles, a.UpdatedAt = next, g.now().UTC()
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return App{}, refuse(http.StatusNotFound, "there is no app %s", p.id)
	}
	b, _ := json.Marshal(map[string]any{"app": p.id, "roles": p.changes, "was_roles": before})
	if err != nil {
		g.audit(ctx, keyName, "apps.roles", string(b), StatusRefused, sentenceOf(err))
		return App{}, err
	}
	g.audit(ctx, keyName, "apps.roles", string(b), StatusOK, "")
	g.markPeopleDirty()
	return g.GetApp(ctx, p.id)
}

// SetAppRoles sets people's roles on app id (see planRoles).
func (g *Gateway) SetAppRoles(ctx context.Context, keyName, id string, roles map[string]string) (App, error) {
	p, err := g.planRoles(ctx, id, roles)
	if err != nil {
		return App{}, err
	}
	return g.applyRoles(ctx, keyName, p)
}

// --- the route ---

func (g *Gateway) apiPersonalSignin(w http.ResponseWriter, r *http.Request) {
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
	a, err := g.SetPersonalSignin(r.Context(), key.Name, r.PathValue("id"), *in.On)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, a)
}
