package console

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	maxInstallName = 100
	maxGatewayURL  = 2048
	maxOperatorKey = 4096
	// agentRequests is how many recent install requests Workspace settings
	// reads to find the installer agent's last contact.
	agentRequests = 20
	// maxShownField is how many characters of any gateway-supplied text the
	// overview shows; longer text is cut with "…".
	maxShownField = 200
)

// shorten cuts gateway-supplied text to maxShownField characters.
func shorten(v string) string {
	if utf8.RuneCountInString(v) <= maxShownField {
		return v
	}
	return string([]rune(v)[:maxShownField]) + "…"
}

// installRow is what the pages draw for an install. It has no key field, so
// a template cannot show the stored key even by mistake.
//
// People see a stack by its name and its domain. URL and Install (the
// gateway's address, which for a server without a domain holds its IP,
// and the gateway's install id) are drawn only for site admins, under
// Technical details.
type installRow struct {
	ID    string
	Name  string
	Added string
	// Domain is the stack's own domain (the gateway is yard.<Domain>), or
	// empty when the stack has none: its address is made from its IP.
	Domain string
	// IPBased says the stack's address embeds its IP (an sslip.io name or
	// a bare address); no page then shows that address, nor URL.
	IPBased bool
	// BaseDomain is where new apps also get <app>.<base>: set only once
	// the base domain is verified.
	BaseDomain string
	URL        string // site admins only, and never one made from the IP
	Install    string // site admins only: the gateway's install id
	// Short tells it apart from another of the team's workspaces with the
	// same name; empty when no other shares it (see shortids.go).
	Short string
}

type bundleRow struct {
	Name     string
	Revision int
}

type requestRow struct {
	ID       string // set only when it is safe to link
	Action   string
	Bundle   string
	State    string
	Progress string
	Message  string
	Created  string
	Updated  string
	Hint     string // plain advice for a request nobody is working on
	// OpHint is advice about the box's agent on a workspace we host: for
	// site admins only.
	OpHint string
	// The Health page only: the stack it ran on and its trace ID.
	Stack   string
	TraceID string
}

func rowOf(in Install) installRow {
	domain, ipBased := stackDomainOf(in.URL)
	row := installRow{ID: in.ID, Name: in.Name, Added: day(in.CreatedAt), IPBased: ipBased, Install: in.InstallID}
	if in.BaseVerified {
		row.BaseDomain = in.BaseDomain
	}
	if !ipBased {
		row.Domain, row.URL = domain, in.URL
	}
	return row
}

// installHandler serves a route that takes an install id. It only ever gets
// an install that withInstall loaded for the signed-in account.
type installHandler func(w http.ResponseWriter, r *http.Request, in *Install)

type installRoute struct {
	pattern string
	h       installHandler
}

// installRoutes are every route that takes an install id. Handler registers
// them only through withInstall, and the isolation test walks this same list,
// so a new install route cannot skip the account check.
func installRoutes(s *Server) []installRoute {
	return append([]installRoute{
		{"GET /installs/{id}", s.installOverview},
		{"GET /installs/{id}/fresh", s.freshVersion},
		{"GET /installs/{id}/edit", s.installEditPage},
		{"POST /installs/{id}/edit", s.installEdit},
		{"GET /installs/{id}/remove", s.installRemovePage},
		{"POST /installs/{id}/remove", s.installRemove},
		{"GET /installs/{id}/market", s.marketPage},
		{"GET /installs/{id}/market/{recipe}", s.marketAppPage},
		{"GET /installs/{id}/market/templates/{template}", s.marketTemplatePage},
		{"GET /installs/{id}/market/templates/{template}/install", s.templateInstallPage},
		{"POST /installs/{id}/market/templates/{template}/install", s.templateCreate},
		{"POST /installs/{id}/market/templates/{template}/upload", s.templateUpload},
		{"GET /installs/{id}/uploads/{upload}", s.uploadResultPage},
		{"GET /installs/{id}/templates", s.templatesPage},
		{"GET /installs/{id}/templates/{tinst}", s.templateRunPage},
		{"GET /installs/{id}/templates/{tinst}/env", s.templateEnv},
		{"POST /installs/{id}/templates/{tinst}/retry", s.templateRetry},
		{"POST /installs/{id}/templates/{tinst}/remove", s.templateRemove},
		{"POST /installs/{id}/requests", s.queueRequest},
		{"GET /installs/{id}/requests/{rid}", s.requestPage},
		{"GET /installs/{id}/keys", s.keysPage},
		{"POST /installs/{id}/keys", s.createKey},
		{"POST /installs/{id}/keys/{name}/revoke", s.revokeKey},
		{"POST /installs/{id}/connections/{grant}/revoke", s.revokeConnection},
		{"GET /installs/{id}/calls", s.callsPage},
		{"GET /installs/{id}/scans", s.scansPage},
		{"GET /installs/{id}/apps", s.appsPage},
		{"GET /installs/{id}/map", s.mapRedirect},
		{"GET /installs/{id}/open/{bundle}", s.openTool},
		{"POST /installs/{id}/tools/{bundle}/roles", s.toolRoles},
		{"POST /installs/{id}/tools/{bundle}/personal-signin", s.toolPersonalSignIn},
		{"GET /installs/{id}/apps/new", s.appNewPage},
		{"POST /installs/{id}/apps", s.appCreate},
		{"GET /installs/{id}/apps/{app}", s.appPage},
		{"POST /installs/{id}/apps/{app}/requests", s.appRequest},
		{"POST /installs/{id}/apps/{app}/credentials", s.appCredentials},
		{"POST /installs/{id}/apps/{app}/upload", s.appUpload},
		{"POST /installs/{id}/apps/{app}/forget", s.appForget},
		{"POST /installs/{id}/apps/{app}/login", s.appLogin},
		{"POST /installs/{id}/apps/{app}/setup", s.appSetup},
		{"POST /installs/{id}/apps/{app}/restart", s.appRestart},
		{"POST /installs/{id}/apps/{app}/stop", s.appStop},
		{"POST /installs/{id}/apps/{app}/start", s.appStart},
		{"GET /installs/{id}/apps/{app}/env", s.appEnvPage},
		{"POST " + envSavePath, s.appEnvSave},
		{"POST /installs/{id}/apps/{app}/env/wire", s.appEnvWire},
		{"POST /installs/{id}/apps/{app}/env/use", s.appEnvUse},
		{"GET /installs/{id}/apps/cleanup", s.appsCleanupPage},
		{"POST /installs/{id}/apps/cleanup", s.appsCleanup},
		{"GET /installs/{id}/apps/{app}/domains", s.appDomainsPage},
		{"GET /installs/{id}/apps/{app}/open", s.appOpen},
		{"GET /installs/{id}/apps/{app}/logs.txt", s.appLogsText},
		{"GET /installs/{id}/apps/{app}/logs/stream", s.appLogStream},
		{"POST /installs/{id}/apps/{app}/domains", s.appDomains},
		{"POST /installs/{id}/apps/{app}/reach", s.appReach},
		{"POST /installs/{id}/apps/{app}/roles", s.appRoles},
		{"POST /installs/{id}/apps/{app}/personal-signin", s.appPersonalSignIn},
		{"POST /installs/{id}/domain", s.installBaseDomain},
		{"POST /installs/{id}/address", s.installMove},
		{"POST /installs/{id}/signin", s.installSignIn},
		{"POST /installs/{id}/upgrade", s.installUpgrade},
		{"GET /installs/{id}/backups", s.backupsPage},
		{"POST /installs/{id}/backups/restore", s.backupRestore},
		{"POST /installs/{id}/backups/now", s.backupNow},
		{"GET /installs/{id}/stop", s.serverStopPage},
		{"POST /installs/{id}/stop", s.serverStop},
		{"GET /installs/{id}/start", s.serverStartPage},
		{"POST /installs/{id}/start", s.serverStart},
	}, append(changeRoutes(s), networkRoutes(s)...)...)
}

// withInstall signs the request in and loads the install named by {id} for
// the signed-in account's team. Another team's install, an unknown id, a
// malformed one and an account in no team (one removed from its team) all
// get the same 404. A member whose access has ended is refused as on every
// other page.
func (s *Server) withInstall(h installHandler) http.HandlerFunc {
	session := s.requireSession(func(w http.ResponseWriter, r *http.Request) {
		in, err := s.loadInstall(r.Context(), stateOf(r).member.TeamID, r.PathValue("id"))
		if errors.Is(err, ErrNotFound) {
			s.installNotFound(w)
			return
		}
		if err != nil {
			panic(err)
		}
		if !passive(r) && stateOf(r).viewAs == nil {
			s.noteLastInstall(stateOf(r).account.ID, &in)
		}
		h(w, s.withActing(w, r, &in), &in)
	})
	return s.requireSignedIn(func(w http.ResponseWriter, r *http.Request) {
		if stateOf(r).member == nil {
			s.installNotFound(w)
			return
		}
		session(w, r)
	})
}

// loadInstall is the only way a handler gets an install: by id and team id
// together, in the query.
func (s *Server) loadInstall(_ context.Context, teamID int64, id string) (Install, error) {
	if !isInstallID(id) {
		return Install{}, ErrNotFound
	}
	return s.store.Install(teamID, id)
}

func (s *Server) installNotFound(w http.ResponseWriter) {
	s.render(w, http.StatusNotFound, "message", page{Title: "Workspace not found", ToWorkspaces: true,
		Message: "There is no workspace at this address in your team. All workspaces lists your team's workspaces."})
}

// newRowID is a console install row id: 16 random bytes as hex.
func newRowID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// The start page, home, is the team's overview (overview.go).

// --- adding ---

func (s *Server) installNewPage(w http.ResponseWriter, r *http.Request) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	s.renderInstallNew(w, r, http.StatusOK, "", "", "")
}

// renderInstallNew draws the add form. The key field always comes back empty.
func (s *Server) renderInstallNew(w http.ResponseWriter, r *http.Request, status int, errMsg, name, gwURL string) {
	st := stateOf(r)
	s.render(w, status, "install_new", page{Title: "Connect a workspace", Account: st.account, CSRF: st.session.CSRF, Error: errMsg, Name: name, GatewayURL: gwURL})
}

// cleanName checks an install name: 1 to 100 characters, no control
// characters (Cc) and no format characters (Cf, such as bidi overrides).
func cleanName(raw string) (string, bool) { return cleanText(raw, maxInstallName) }

// cleanText is cleanName with its own length limit: 1 to max characters
// once trimmed, and no control or invisible formatting characters.
func cleanText(raw string, max int) (string, bool) {
	name := strings.TrimSpace(raw)
	if name == "" || len([]rune(name)) > max {
		return "", false
	}
	for _, c := range name {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			return "", false
		}
	}
	return name, true
}

const nameRule = "Give the install a name of up to 100 characters, such as Home lab."

// gatewayURL checks the gateway address and returns it in the form it is
// stored: https only, with no user, query or fragment and no trailing slash.
// Plain http is allowed only to 127.0.0.1 and only when a test turned on
// allowLoopbackHTTP.
func (s *Server) gatewayURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxGatewayURL {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", false
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && s.allowLoopbackHTTP && u.Hostname() == "127.0.0.1":
	default:
		return "", false
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.EscapedPath(), "/"), true
}

const urlRule = "Enter the gateway's https:// address, such as https://gateway.example.com. The console only talks to gateways over https."

func operatorKeyOK(key string) bool {
	if key == "" || len(key) > maxOperatorKey {
		return false
	}
	for _, c := range key {
		if c <= ' ' || c == 0x7f {
			return false
		}
	}
	return true
}

func (s *Server) installAdd(w http.ResponseWriter, r *http.Request) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	st := stateOf(r)
	rawName := r.PostForm.Get("name")
	rawURL := r.PostForm.Get("url")
	key := strings.TrimSpace(r.PostForm.Get("key"))
	again := func(status int, msg string) {
		s.renderInstallNew(w, r, status, msg, strings.TrimSpace(rawName), strings.TrimSpace(rawURL))
	}
	if !s.installAdds.take(st.account.ID, s.now()) {
		s.audit(st.account.ID, "install_add_limited", "")
		again(http.StatusTooManyRequests, "You have tried to add installs too many times in the last hour, so this one was not checked. Please wait and try again later; the limit lifts within an hour.")
		return
	}
	name, ok := cleanName(rawName)
	if !ok {
		again(http.StatusBadRequest, nameRule)
		return
	}
	gwURL, ok := s.gatewayURL(rawURL)
	if !ok {
		again(http.StatusBadRequest, urlRule)
		return
	}
	if !operatorKeyOK(key) {
		again(http.StatusBadRequest, "Paste the gateway's operator key. It is the key printed when the gateway was set up, and has no spaces.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	gwID, problem := s.checkGateway(ctx, gwURL, key)
	if problem != nil {
		s.audit(st.account.ID, "install_check_failed", "")
		again(problem.status, problem.msg+" Nothing was saved.")
		return
	}
	taken := func() {
		msg := "Your team has already added this workspace."
		if old, err := s.store.InstallByGatewayID(st.member.TeamID, gwID); err == nil {
			msg = "Your team has already added this workspace, as " + old.Name + "."
		}
		again(http.StatusConflict, msg+" Open it from your team's workspaces; nothing was saved.")
	}
	if _, err := s.store.InstallByGatewayID(st.member.TeamID, gwID); err == nil {
		taken()
		return
	} else if !errors.Is(err, ErrNotFound) {
		panic(err)
	}
	id, err := newRowID()
	if err != nil {
		panic(err)
	}
	sealed, err := s.sealer.Seal(id, []byte(key))
	if err != nil {
		panic(err)
	}
	err = s.store.CreateInstall(Install{ID: id, TeamID: st.member.TeamID, AccountID: st.account.ID, Name: name, URL: gwURL, InstallID: gwID, SealedKey: sealed, CreatedAt: s.now()})
	if errors.Is(err, ErrInstallTaken) {
		taken()
		return
	}
	if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "install_added", "install "+id)
	// Its server checks in here from now on (checkin.go).
	if in, err := s.store.Install(st.member.TeamID, id); err == nil {
		s.pushLinkNow(r.Context(), in, false)
	}
	http.Redirect(w, r, "/installs/"+id, http.StatusSeeOther)
}

// --- the overview: workspace.go ---

// gatewayReadProblem is the plain sentence for an overview whose gateway
// could not be read. What the gateway said is never shown.
func gatewayReadProblem(errs ...error) string {
	for _, err := range errs {
		if err == nil {
			continue
		}
		switch gatewayProblem(err) {
		case problemKey:
			return keyRefused
		case problemUnreachable:
			return settingUpProblem
		}
	}
	return settingUpProblem
}

// keyRefused is what a team reads when its workspace no longer accepts the
// operator key the console keeps: only they can reconnect it.
const keyRefused = "Hatchyard can't reach this workspace with its key. A team admin can reconnect it in settings."

// reachNote is the line a page shows when the console could not read the
// workspace behind it. It is calm: a failure to reach the workspace is
// ours to fix, so the customer reads that it is setting up, never an
// error, and site admins read the real problem (Detail). NeedsInput is
// set only when the customer must act (a key to reconnect).
type reachNote struct {
	Text, Detail string
	NeedsInput   bool
}

// reachNoteOf is the reachNote for the errors of a page's reads; nil
// errors are skipped. It writes the problem to the server log.
func (s *Server) reachNoteOf(r *http.Request, in *Install, errs ...error) *reachNote {
	n := &reachNote{Text: settingUpProblem}
	var details []string
	for _, err := range errs {
		if err == nil {
			continue
		}
		// In plain words, never the raw error: it names the gateway's
		// address, which may be an IP.
		switch gatewayProblem(err) {
		case problemKey:
			// Only a team that runs its own server holds the key; on one
			// we host, the key is ours to fix.
			if !s.hosted(r.Context(), in) {
				n.Text, n.NeedsInput = keyRefused, true
			}
			details = append(details, "the gateway refused the operator key")
		case problemUnreachable:
			details = append(details, "the gateway did not answer")
		default:
			if client.StatusCode(err) == http.StatusNotFound {
				details = append(details, "nothing at this workspace's address answers as a gateway. If its server moved, record the new address under the workspace's settings, \"This workspace moved\"")
			} else {
				details = append(details, "the gateway answered with status "+strconv.Itoa(client.StatusCode(err)))
			}
		}
		s.log.WarnContext(r.Context(), "a workspace could not be read; the customer sees a calm note", "install_id", in.ID, "err", err)
	}
	if len(details) > 0 {
		if line := s.checkinNote(in.ID); line != "" {
			details = append(details, line)
		}
	}
	n.Detail = strings.Join(slices.Compact(slices.Sorted(slices.Values(details))), "; ") + "."
	// A server stopped on purpose does not answer: the customer reads
	// that, not that it is setting up.
	if t := s.parkedLine(r.Context(), in); t != "" {
		n.Text, n.NeedsInput = t, false
	}
	return n
}

// keyUnreadableNote is the reachNote when the console cannot open the
// operator key it keeps for the workspace.
func (s *Server) keyUnreadableNote(r *http.Request, in *Install) *reachNote {
	s.log.WarnContext(r.Context(), "the stored operator key could not be opened", "install_id", in.ID)
	n := &reachNote{Text: keyUnreadable, NeedsInput: true, Detail: "the console could not open the sealed operator key."}
	if s.hosted(r.Context(), in) {
		n.Text, n.NeedsInput = settingUpProblem, false
	}
	return n
}

// hosted reports whether the console ordered the workspace's server: then
// we look after it, and its keys and agent are ours to fix, not the
// customer's. When the order record cannot be read it logs and says
// hosted, so the customer gets the calm words.
func (s *Server) hosted(ctx context.Context, in *Install) bool {
	ordered, err := s.store.InstallOrdered(in.TeamID, in.ID)
	if err != nil {
		s.log.WarnContext(ctx, "could not tell whether a workspace is hosted; showing the hosted words", "install_id", in.ID, "err", err)
		return true
	}
	return ordered
}

// problemText is the sentence an action's answer gives when the workspace
// could not be reached or read: gatewayReadProblem, but on a hosted
// workspace a refused key is ours to fix, so it is hostedActionProblem.
// The problem goes to the server log.
func (s *Server) problemText(r *http.Request, in *Install, errs ...error) string {
	t := gatewayReadProblem(errs...)
	for _, err := range errs {
		if err != nil {
			s.log.WarnContext(r.Context(), "a workspace could not be reached for an action", "install_id", in.ID, "err", err)
		}
	}
	if t == keyRefused && s.hosted(r.Context(), in) {
		return hostedActionProblem
	}
	return t
}

// hostedActionProblem is what a customer reads when an action on a
// workspace we host did not go through because of its key: ours to fix.
const hostedActionProblem = "That didn't go through. We've been told and are looking at it; please try again in a few minutes."

// hostedKeyProblem is hostedActionProblem, and true, when err is the
// workspace refusing the console's key on a workspace we host. It logs
// the problem with the install id. On one the customer runs it is false:
// the caller keeps its own words.
func (s *Server) hostedKeyProblem(r *http.Request, in *Install, err error) (string, bool) {
	if err == nil || gatewayProblem(err) != problemKey || !s.hosted(r.Context(), in) {
		return "", false
	}
	s.log.WarnContext(r.Context(), "an action on a hosted workspace was refused its key", "install_id", in.ID, "err", err)
	return hostedActionProblem, true
}

// keyUnreadableText is keyUnreadable for an action's answer; on a hosted
// workspace the key is ours to fix, so it is hostedActionProblem. It logs.
func (s *Server) keyUnreadableText(r *http.Request, in *Install) string {
	s.log.WarnContext(r.Context(), "the stored operator key could not be opened", "install_id", in.ID)
	if s.hosted(r.Context(), in) {
		return hostedActionProblem
	}
	return keyUnreadable
}

// settingUpProblem is what a customer reads when the workspace does not
// answer, or answers in a way the console does not understand: both are
// ours to fix, so it says what they can expect, not what is wrong.
const settingUpProblem = "This workspace is setting up, so some of it cannot be shown yet. Reload this page in a minute."

// --- editing and removing ---

func (s *Server) installEditPage(w http.ResponseWriter, r *http.Request, in *Install) {
	q := r.URL.Query()
	s.renderSettings(w, r, http.StatusOK, in, "", toolSigninNotice(q.Get("done"), q.Get("tool")), in.Name, nil)
}

func (s *Server) renderInstallEdit(w http.ResponseWriter, r *http.Request, status int, in *Install, errMsg, name string) {
	s.renderSettings(w, r, status, in, errMsg, "", name, nil)
}

func (s *Server) renderInstallEditNotice(w http.ResponseWriter, r *http.Request, in *Install, notice string) {
	s.renderSettings(w, r, http.StatusOK, in, "", notice, in.Name, nil)
}

// renderSettings draws the stack's settings: its name, and for team admins
// its base domain with the records it needs (a wildcard CNAME record to the
// workspace's own name, and the team's TXT proof), or, on a workspace whose
// only name is made from its IP, one line saying domains come with a name.
// checked is a record just checked, with what the check found.
func (s *Server) renderSettings(w http.ResponseWriter, r *http.Request, status int, in *Install, errMsg, notice, name string, checked *dnsRecord) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Workspace settings", Account: st.account, CSRF: st.session.CSRF, Install: &row, Error: errMsg, Notice: notice, Name: name,
		TeamAdmin: s.canAdmin(r)}
	if p.TeamAdmin {
		domain, ipBased := stackDomainOf(in.URL)
		p.Domains = &domainsInfo{CanEdit: true, Host: in.BaseDomain, BaseVerified: in.BaseVerified, Record: checked, NoName: ipBased}
		if ipBased {
			p.Domains.Record = nil
		} else if in.BaseDomain != "" && checked == nil {
			ctx, cancel := context.WithTimeout(r.Context(), dnsTimeout)
			defer cancel()
			p.Domains.Record = s.recordFor(ctx, in, st.member.TeamID, in.BaseDomain, "*."+in.BaseDomain, domain)
		}
	}
	// The installer agent is the customer's to look after only on a
	// server they run; site admins see it on every workspace.
	p.Hosted = s.hosted(r.Context(), in)
	if p.Hosted {
		if o, ok := s.orderOfInstall(r.Context(), in); ok {
			p.Power = s.powerOf(r.Context(), &o, in)
			p.NoRemove = removeRefusal(&o)
		}
	}
	p.SignInSetting = s.signInSettingFor(r.Context(), in, p.Hosted)
	p.ToolSignIns = s.toolSigninsOf(r, in)
	if len(p.ToolSignIns) > 0 && r.Method == http.MethodGet {
		// Refreshes the Gitea and Jenkins cards while a change is on its
		// way, as the workspace's other pages do (fresh.go).
		p.Fresh = s.freshCached(in)
	}
	if p.TeamAdmin && !p.Hosted {
		p.Upgrade = s.serverUpgradeFor(r.Context(), in)
	}
	if !p.Hosted || (st.account != nil && st.account.Admin) {
		p.LastContact = s.agentLastContact(r.Context(), in)
		p.RequestsRead = p.LastContact != ""
	}
	s.render(w, status, "install_edit", p)
}

// agentLastContact is when the workspace's installer agent last took a
// request, in words, or "" when its requests could not be read. A request
// leaves pending only when an agent takes it, so the newest change to a
// taken request is the agent's last contact.
func (s *Server) agentLastContact(ctx context.Context, in *Install) string {
	key, err := s.sealer.Open(in.ID, in.SealedKey)
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	reqs, err := s.installGateway(in, string(key)).ListInstalls(ctx, agentRequests)
	if err != nil {
		s.log.WarnContext(ctx, "the workspace's install requests could not be read for its settings", "install_id", in.ID, "err", err)
		return ""
	}
	var last time.Time
	for _, q := range reqs[:min(len(reqs), agentRequests)] {
		if q.State != "pending" && q.UpdatedAt.After(last) {
			last = q.UpdatedAt
		}
	}
	if last.IsZero() {
		return "No agent has picked up a request yet."
	}
	return day(last)
}

func (s *Server) installEdit(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	st := stateOf(r)
	name, ok := cleanName(r.PostForm.Get("name"))
	if !ok {
		s.renderInstallEdit(w, r, http.StatusBadRequest, in, nameRule, strings.TrimSpace(r.PostForm.Get("name")))
		return
	}
	if err := s.store.RenameInstall(st.member.TeamID, in.ID, name); errors.Is(err, ErrNotFound) {
		s.installNotFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "install_renamed", "install "+in.ID)
	http.Redirect(w, r, "/installs/"+in.ID, http.StatusSeeOther)
}

func (s *Server) installRemovePage(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	if s.removeRefused(r, in) != "" {
		// The settings page says why.
		http.Redirect(w, r, "/installs/"+in.ID+"/edit", http.StatusSeeOther)
		return
	}
	st := stateOf(r)
	row := rowOf(*in)
	s.render(w, http.StatusOK, "install_remove", page{Title: "Remove " + in.Name, Account: st.account, CSRF: st.session.CSRF, Install: &row})
}

func (s *Server) installRemove(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	if why := s.removeRefused(r, in); why != "" {
		s.renderSettings(w, r, http.StatusConflict, in, why, "", in.Name, nil)
		return
	}
	st := stateOf(r)
	// Its overview key goes first, while the operator key is still here
	// to revoke it with.
	s.dropOverview(in)
	if err := s.store.DeleteInstall(st.member.TeamID, in.ID); errors.Is(err, ErrNotFound) {
		s.installNotFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	s.releaseBoughtTargets(r.Context(), st.member.TeamID, in.ID, "")
	s.freshDrop(in.ID)
	s.usageDrop(in.ID)
	s.readsDrop(in.ID)
	s.audit(st.account.ID, "install_removed", "install "+in.ID)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
