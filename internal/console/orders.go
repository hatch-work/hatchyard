package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// ProvisionConfig turns on ordering servers (spec §2.5). Without it, the
// order pages say ordering is not set up.
type ProvisionConfig struct {
	// DO is the DigitalOcean API client; NewDigitalOcean in production.
	DO DOClient
	// Region, Size and Image choose the droplet
	// (HATCHYARD_CONSOLE_DO_REGION, _SIZE, _IMAGE).
	Region string
	Size   string
	Image  string
	// Version is the console's own version. A release version is pinned on
	// the server, so its agent's catalog matches the console's.
	Version string
	// MaxServers caps servers that are not deleted across all accounts
	// (HATCHYARD_CONSOLE_DO_MAX_SERVERS); 0 means defaultMaxServers.
	MaxServers int
	// MaxOrdersPerHour caps orders across all accounts in any hour
	// (HATCHYARD_CONSOLE_DO_MAX_ORDERS_PER_HOUR); 0 means defaultMaxOrdersPerHour.
	MaxOrdersPerHour int
	// FailedRetention is how long a failed or orphaned droplet is kept for
	// reading its log before the sweeper deletes it
	// (HATCHYARD_CONSOLE_DO_FAILED_RETENTION_HOURS); 0 means defaultFailedRetention.
	FailedRetention time.Duration
	// Names gives each ordered workspace its own DNS name under a domain in
	// DigitalOcean (HATCHYARD_WORKSPACE_DOMAIN). nil means off.
	Names *WorkspaceNames
}

const (
	defaultMaxServers       = 10
	defaultMaxOrdersPerHour = 10
	defaultFailedRetention  = 24 * time.Hour

	// orderTokenTTL is how long a server has to register with the console.
	orderTokenTTL = 2 * time.Hour
	// maxLiveOrders is how many servers that are not deleted one account may
	// have, and ordersPerHour how many orders it may make in any hour. Each
	// one costs money.
	maxLiveOrders = 3
	ordersPerHour = 5
	// apiPerWindow is how many /api/register calls one address may make in
	// apiWindow. A server makes about ten.
	apiPerWindow = 60
	apiWindow    = 10 * time.Minute
	// maxAPIBody bounds an /api/register body.
	maxAPIBody = 16 << 10
	// orderTagPrefix starts every ordered droplet's tag. The console only
	// ever deletes droplets by their order's own tag.
	orderTagPrefix = "hatchyard-order-"
	// SweepEvery is how often the console runs SweepOrders.
	SweepEvery = 5 * time.Minute
)

func orderTag(id string) string { return orderTagPrefix + id }

// sslipGatewayURL is the gateway address of a server at ip set up with
// hatchyard up --domain <ip>.sslip.io. The console no longer orders such
// servers; only orders made before every ordered server got its own name
// still register at it.
func sslipGatewayURL(ip string) string { return "https://yard." + ip + ".sslip.io" }

// orderGatewayURL is the only gateway address the ordered server o at ip may
// register: yard.<slug>.<domain>. An order with no address is one made
// before ordering needed workspace names; its server registers at the sslip
// name of its IP, which its first-boot script already used.
func orderGatewayURL(o *Order, ip, domain string) string {
	if o.Slug == "" {
		return sslipGatewayURL(ip)
	}
	return workspaceGatewayURL(o.Slug, domain)
}

// rateLimit is a sliding-window count per key.
type rateLimit struct {
	mu sync.Mutex
	w  *window
}

func newRateLimit(n int, span time.Duration) *rateLimit {
	return &rateLimit{w: newWindow(n, span)}
}

// take counts one event for key and reports whether it may go ahead. A
// refused event is not counted.
func (l *rateLimit) take(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w.full(key, now) {
		return false
	}
	l.w.add(key, now)
	return true
}

func (s *Server) orderLimits() orderLimits {
	return orderLimits{perAccountLive: maxLiveOrders, perAccountPerHour: ordersPerHour,
		globalLive: s.provision.MaxServers, globalPerHour: s.provision.MaxOrdersPerHour}
}

// orderRow is what the pages draw for an order. It has no token field.
type orderRow struct {
	ID        string
	Name      string
	State     string
	Status    string
	Reason    string
	Created   string
	Install   string // the console install id, once ready
	Waiting   bool
	Deleted   bool
	Region    string
	Size      string
	DropletID int64
	Email     string // admin page only
	Team      string // the team whose workspace it is
	Elsewhere bool   // the workspace is in a team the viewer is not in
	Address   string // <slug>.<domain>, when the workspace has one
	Suspended bool
	Named     bool // the workspace has its own address (a slug)
	// Short tells it apart from another listed order with the same name.
	Short string
	// SuspendReason is shown to site admins only.
	SuspendReason string
	// Stopping offers site admins the ways out of a stop that is stuck:
	// Mark as running and Finish the stop.
	Stopping bool
	// Disk and Snapshot are, for site admins, a stopped server's data
	// disk: kept, or archived with the snapshot that holds it
	// (disksnapshot.go); "" otherwise.
	Disk, Snapshot string
}

func orderRowOf(o Order) orderRow {
	r := orderRow{ID: o.ID, Name: o.Name, State: o.State, Reason: o.Reason, Created: day(o.CreatedAt), Install: o.InstallRow,
		Waiting: o.waiting() || o.State == orderDeleting, Deleted: o.State == orderDeleted || o.State == orderDeleting,
		Region: o.Region, Size: o.Size, DropletID: o.DropletID, Suspended: o.SuspendedAt != nil, Named: o.Slug != "", SuspendReason: o.SuspendReason,
		Stopping: o.State == orderStopping}
	r.Disk, r.Snapshot = diskWords(o)
	switch o.State {
	case orderCreating:
		r.Status = "Creating the server at DigitalOcean"
	case orderBooting:
		r.Status = "The server is starting"
	case orderInstalling:
		r.Status = "Installing"
		if l, ok := stepLabel(o.Step); ok {
			r.Status += ": " + l
		}
	case orderReady:
		r.Status = "Ready"
		if o.InstallRow == "" {
			r.Reason = "Its install was removed from your console. The server still runs; delete it below if you no longer need it."
		}
	case orderFailed:
		r.Status = "Failed"
	case orderDeleting:
		r.Status = "Deleting: the server is removed as soon as DigitalOcean has finished making it"
	case orderDeleted:
		r.Status = "Deleted " + day(o.DeletedAt)
	case orderStopping:
		// Hosting and All servers are for site admins only, so they read
		// how (stopstart.go).
		r.Status = "Stopping: a park is queued and the server is removed once it reports"
	case orderStopped:
		r.Status = "Stopped: the server is removed; its data disk and address are kept"
		if o.StoppedAt != nil {
			r.Status = "Stopped " + day(*o.StoppedAt) + ": the server is removed; its data disk and address are kept"
		}
	default:
		r.Status = o.State
	}
	if o.Restarting {
		r.Status = "Starting again from its kept data disk: " + r.Status
	}
	return r
}

// --- pages ---

type orderHandler func(w http.ResponseWriter, r *http.Request, o *Order)

type orderRoute struct {
	pattern string
	h       orderHandler
}

// orderRoutes are every route that takes an order id. Handler registers them
// only through withOrder, and the isolation sweep walks them too.
func orderRoutes(s *Server) []orderRoute {
	return []orderRoute{
		{"GET /servers/{id}", s.orderPage},
		{"GET /servers/{id}/delete", s.orderDeletePage},
		{"POST /servers/{id}/delete", s.orderDelete},
	}
}

// withOrder signs the request in and loads the order named by {id} for the
// signed-in account. Another account's order, an unknown id and a malformed
// one all get the same 404.
func (s *Server) withOrder(h orderHandler) http.HandlerFunc {
	return s.requireHosting(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !isInstallID(id) {
			s.orderNotFound(w)
			return
		}
		o, err := s.store.Order(stateOf(r).account.ID, id)
		if errors.Is(err, ErrNotFound) {
			s.orderNotFound(w)
			return
		}
		if err != nil {
			panic(err)
		}
		h(w, r, &o)
	})
}

// requireHosting lets only site admins reach Hosting: ordering servers and
// the servers' pages. To anyone else they are not there at all.
func (s *Server) requireHosting(h http.HandlerFunc) http.HandlerFunc {
	return s.requireSession(func(w http.ResponseWriter, r *http.Request) {
		if !stateOf(r).account.Admin {
			s.message(w, http.StatusNotFound, "Page not found", "There is no page at this address. Go to the start page.")
			return
		}
		h(w, r)
	})
}

func (s *Server) orderNotFound(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "Server not found",
		"There is no server at this address in your account. Go to your servers to see the ones you ordered.")
}

const orderingOff = "Ordering servers is not set up on this console yet."

// namesUnsetOrdering is the order form's sentence when ordering is set up
// but workspace names are not: every ordered server gets its own address,
// so none is ordered without one.
const namesUnsetOrdering = "New servers can't be ordered yet: every server gets its own web address, and this console has no address set up for them. An admin sets that up (see the console docs)."

// orderingUnavailable says ordering is off: not set up, or set up without
// workspace names.
func (s *Server) orderingUnavailable() bool {
	return s.provision == nil || s.provision.Names == nil
}

func (s *Server) ordersPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	list, err := s.store.ListOrders(st.account.ID)
	if err != nil {
		panic(err)
	}
	p := page{Title: "Hosting", Account: st.account, CSRF: st.session.CSRF, OrderingOff: s.orderingUnavailable(), TeamAdmin: s.canAdmin(r)}
	var slugs []string
	for _, o := range list {
		s.expireOrder(r.Context(), &o)
		p.Orders = append(p.Orders, orderRowOf(o))
		slugs = append(slugs, o.Slug)
	}
	orderShortIDs(p.Orders, slugs)
	s.render(w, http.StatusOK, "servers", p)
}

func (s *Server) orderNewPage(w http.ResponseWriter, r *http.Request) {
	s.renderOrderNew(w, r, http.StatusOK, "", "", ownTeamID(stateOf(r)))
}

// ownTeamID is the signed-in account's team, or 0 when it is in no team
// (a site admin can be).
func ownTeamID(st *reqState) int64 {
	if st.member == nil {
		return 0
	}
	return st.member.TeamID
}

func (s *Server) renderOrderNew(w http.ResponseWriter, r *http.Request, status int, errMsg, name string, teamID int64) {
	st := stateOf(r)
	teams, err := s.store.AllTeams()
	if err != nil {
		panic(err)
	}
	p := page{Teams: teams, TeamID: teamID, Title: "Order a server", Account: st.account, CSRF: st.session.CSRF, Error: errMsg, Name: name, Domain: s.workspaceDomain(), OrderingOff: s.orderingUnavailable(), TeamAdmin: s.canAdmin(r)}
	if s.provision != nil {
		p.Order = &orderRow{Region: s.provision.Region, Size: s.provision.Size}
	}
	switch {
	case p.Error != "":
	case s.provision != nil && s.provision.Names == nil:
		p.Error = namesUnsetOrdering
	case s.namesConfiguredButOff():
		p.Error = namesDownOrdering
	}
	s.render(w, status, "server_new", p)
}

// orderTeam is the id of the team the form chose, or 0 when the value is
// not the id of a team that exists.
func (s *Server) orderTeam(raw string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, nil
	}
	if _, err := s.store.Team(id); err != nil {
		if errors.Is(err, ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	return id, nil
}

// namesDownOrdering is the order form's sentence while workspace names are
// configured but off.
const namesDownOrdering = "New workspaces can't be ordered right now because their address can't be set up. The console checks again every few minutes; see Health."

// The reasons placeOrder orders nothing before it stores an order. The order
// form shows each as its own sentence.
var (
	errOrderingOff   = errors.New("ordering servers is not set up")
	errNamesUnset    = errors.New("workspace names are not set up")
	errNamesDown     = errors.New("workspace names are set up but off")
	errNoFreeAddress = errors.New("no free workspace address was found")
)

// orderRequest is what placeOrder orders: a server for the team's new
// workspace, ordered by the account. TeamID is real (a team that exists),
// and Name and SentryDSN are already checked. PaidRef, when set, is the
// Checkout session the server was paid with (orders_paid.go).
type orderRequest struct {
	TeamID, AccountID               int64
	Email, Name, SentryDSN, PaidRef string
}

// orderingReady is the domain new workspaces are named under, or why no
// server can be ordered now: errOrderingOff, errNamesUnset or errNamesDown.
func (s *Server) orderingReady() (string, error) {
	if s.provision == nil {
		return "", errOrderingOff
	}
	// A server is never ordered without its own address: with no workspace
	// domain it would be reachable only at a name made from its IP. Names
	// are either not set up (an admin must set them up) or set up but their
	// check failed (the sweep turns them on again). The caller uses the one
	// domain read here, so the sweep turning names on in between can't let
	// an order through with no name.
	domain := s.workspaceDomain()
	if domain == "" {
		if s.provision.Names == nil {
			return "", errNamesUnset
		}
		return "", errNamesDown
	}
	return domain, nil
}

func (s *Server) orderCreate(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	rawName := strings.TrimSpace(r.PostForm.Get("name"))
	// The team comes first: nothing is created for one that does not exist.
	// Every later refusal draws the form with the team that was chosen.
	teamID, err := s.orderTeam(r.PostForm.Get("team"))
	if err != nil {
		panic(err)
	}
	shown := teamID
	if shown == 0 {
		shown = ownTeamID(st)
	}
	again := func(status int, msg string) { s.renderOrderNew(w, r, status, msg, rawName, shown) }
	// Every ordered server gets its own address; with none, nothing is
	// ordered. placeOrder checks this again; checking it here first keeps
	// the form's refusals in their order.
	if _, err := s.orderingReady(); err != nil {
		again(orderRefusal(err))
		return
	}
	if teamID == 0 {
		again(http.StatusBadRequest, "Choose a team for this workspace")
		return
	}
	name, ok := cleanName(rawName)
	if !ok {
		again(http.StatusBadRequest, "Give the server a name of up to 100 characters, such as Team server.")
		return
	}
	// The customer's own Sentry DSN, if they gave one. It goes only into
	// this server's user data: never stored, shown again, or logged. The
	// console's own DSN is never given to a server.
	dsn := strings.TrimSpace(r.PostForm.Get("sentry_dsn"))
	if obs.CheckDSN(dsn) != nil {
		again(http.StatusBadRequest, "That Sentry DSN can't be used, so nothing was ordered. Copy it from your Sentry project's settings (Client Keys): it starts with https:// and has no spaces or quotes. Or leave the field empty.")
		return
	}
	o, err := s.placeOrder(r.Context(), orderRequest{TeamID: teamID, AccountID: st.account.ID, Email: st.account.Email, Name: name, SentryDSN: dsn})
	if err != nil {
		again(orderRefusal(err))
		return
	}
	http.Redirect(w, r, "/servers/"+o.ID, http.StatusSeeOther)
}

// orderRefusal is the order form's status and sentence for an error from
// orderingReady or placeOrder. Any other error panics.
func orderRefusal(err error) (int, string) {
	var limit *errOrderLimit
	switch {
	case errors.Is(err, errOrderingOff):
		return http.StatusServiceUnavailable, orderingOff
	case errors.Is(err, errNamesUnset):
		return http.StatusServiceUnavailable, namesUnsetOrdering
	case errors.Is(err, errNamesDown):
		return http.StatusServiceUnavailable, namesDownOrdering
	case errors.Is(err, errNoFreeAddress):
		return http.StatusServiceUnavailable, "We couldn't make a free address for this workspace, so nothing was ordered. Please try again."
	case errors.Is(err, errUnsafeEmail):
		return http.StatusBadRequest, "Your account's email has characters the server setup cannot use for its certificates, so nothing was ordered. Ask an admin for help."
	case errors.As(err, &limit):
		switch limit.which {
		case limitAccountLive:
			return http.StatusConflict, fmt.Sprintf("Your account already has %d servers, the most it can have. Delete one you no longer need, then order again.", maxLiveOrders)
		case limitAccountPerHour:
			return http.StatusTooManyRequests, "You have ordered servers too many times in the last hour, so nothing was ordered. Please wait and try again later."
		default:
			return http.StatusServiceUnavailable, "We cannot take more server orders right now, so nothing was ordered. Please try again later."
		}
	}
	panic(err)
}

// placeOrder stores an order for req and has DigitalOcean create its server.
// It returns orderingReady's errors, errNoFreeAddress, errUnsafeEmail or an
// *errOrderLimit when nothing was ordered. DigitalOcean failing to create the
// server is not an error: the order comes back failed, with its reason. A
// paid order (PaidRef set) goes through placePaidOrder instead.
func (s *Server) placeOrder(ctx context.Context, req orderRequest) (Order, error) {
	if req.PaidRef != "" {
		return s.placePaidOrder(ctx, req)
	}
	domain, err := s.orderingReady()
	if err != nil {
		return Order{}, err
	}
	// The team's plan sets how long the new server keeps MCP tool call
	// records and the largest app size it allows. Only a new server: one
	// already running keeps its own.
	plan, err := s.store.TeamPlan(req.TeamID)
	if err != nil {
		return Order{}, err
	}
	id, err := newRowID()
	if err != nil {
		return Order{}, err
	}
	tok, err := randomToken()
	if err != nil {
		return Order{}, err
	}
	// The address is made at random, never from the name: names may repeat
	// and stay out of DNS. A made address that is taken or held is simply
	// made again.
	var o Order
	var userData string
	var limit *errOrderLimit
	version := pinnedVersion(s.provision.Version)
	// Whether the server gets a data disk is decided once: the same answer
	// gives the volume and the --data-disk flag. When it is not known, the
	// order fails below like a data disk that could not be made.
	disk, diskErr := s.orderDataDisk(ctx, version)
	for try := 0; ; try++ {
		if try == slugTries {
			s.log.ErrorContext(ctx, "order: no free workspace address was found", "tries", slugTries)
			return Order{}, errNoFreeAddress
		}
		slug, err := s.newSlug()
		if err != nil {
			return Order{}, err
		}
		if slug, err = checkSlug(slug); err != nil {
			continue
		}
		retain, visible := callDaysFor(plan, version)
		userData, err = renderUserData(userDataInput{OrderID: id, ConsoleURL: s.publicURL, Token: tok, Email: req.Email, Version: version, SentryDSN: req.SentryDSN, Domain: slug + "." + domain, RetainDays: retain, VisibleDays: visible, MaxSize: maxSizeFor(plan), DataDisk: disk})
		if err != nil {
			return Order{}, err
		}
		now := s.now()
		o = Order{ID: id, TeamID: req.TeamID, AccountID: req.AccountID, Name: req.Name, State: orderCreating, TokenHash: hashToken(tok), TokenExpiresAt: now.Add(orderTokenTTL),
			Region: s.provision.Region, Size: s.provision.Size, Image: s.provision.Image, CreatedAt: now, Slug: slug}
		err = s.store.CreateOrder(o, s.orderLimits())
		if errors.Is(err, errSlugTaken) || errors.Is(err, errSlugHeld) {
			continue
		}
		if errors.As(err, &limit) {
			s.audit(req.AccountID, "order_limited", limit.which)
			s.log.WarnContext(ctx, "an order was refused: the limit on "+limit.which+" is reached")
			return Order{}, limit
		}
		if err != nil {
			return Order{}, err
		}
		break
	}
	s.audit(req.AccountID, "order_created", "order "+id)
	// The data disk comes first. If it fails, the order fails like any
	// other create; the disk is deleted only when the order is.
	var volumes []string
	err = diskErr
	// A server with a data disk gets its recovery key before anything is
	// made; without it, the order fails like any other create.
	if err == nil && recoveryKeyOn(disk, version) {
		if err = s.keepRecoveryKey(id); err != nil {
			s.log.ErrorContext(ctx, "order: the server's recovery key could not be stored", "order_id", id, "err", err)
		}
	}
	if err == nil {
		volumes, err = s.orderVolumes(ctx, &o, plan, disk)
	}
	var dropletID int64
	if err == nil {
		doCtx, cancel := context.WithTimeout(ctx, doTimeout)
		dropletID, err = s.provision.DO.CreateDroplet(doCtx, DropletRequest{
			Name: "hatchyard-" + id[:12], Region: o.Region, Size: o.Size, Image: o.Image, UserData: userData, Tags: []string{orderTag(id)},
			Volumes: volumes,
		})
		cancel()
		s.noteCreateDiskErr(ctx, err, volumes)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "order: DigitalOcean did not create the server", "order_id", id, "err", err)
		reason := "DigitalOcean did not create the server. Delete this order to make sure nothing was left running, then order again. If it keeps failing, tell the console's admin."
		if err := s.store.FailOrder(req.AccountID, id, reason, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
			return Order{}, err
		}
		s.audit(req.AccountID, "order_create_failed", "order "+id)
		// A form order is never tried again: with no server for it, its
		// data disk is kept on its own. A lost answer's server keeps it
		// until the sweep removes that server.
		if failedOrder := s.orderNow(o); failedOrder.State == orderFailed {
			s.keepVolumeIfNoServer(context.WithoutCancel(ctx), &failedOrder)
		}
		return s.orderNow(o), nil
	}
	// The droplet id is recorded first, whatever happened to the order
	// meanwhile, so it is never unaccounted for.
	if err := s.store.RecordDroplet(req.AccountID, id, dropletID, s.now()); err != nil {
		return Order{}, err
	}
	if err := s.store.StartBooting(req.AccountID, id, s.now()); errors.Is(err, ErrNotFound) {
		// Deleted while DigitalOcean was creating it: delete it now. If this
		// fails, the sweeper does it.
		if cur, err := s.store.Order(req.AccountID, id); err == nil && cur.State == orderDeleting {
			s.finishDeleting(context.WithoutCancel(ctx), &cur)
		}
	} else if err != nil {
		return Order{}, err
	}
	return s.orderNow(o), nil
}

// orderNow is o as stored now, or o itself when it can't be read.
func (s *Server) orderNow(o Order) Order {
	if cur, err := s.store.Order(o.AccountID, o.ID); err == nil {
		return cur
	}
	return o
}

// expireOrder fails a waiting order whose server did not register in time.
// It logs an Error only when it is the one that fails the order.
// A paid order never expires: SweepBilling reports a slow one instead.
func (s *Server) expireOrder(ctx context.Context, o *Order) {
	// A start of a stopped server expires like a form order, paid or not.
	if (o.PaidRef != "" && !o.Restarting) || !o.waiting() || !s.now().After(o.TokenExpiresAt) {
		return
	}
	reason := "The server did not finish setting up within 2 hours. It is still running: delete it below, then order a new one."
	if o.Restarting {
		reason = "The started server did not finish setting up within 2 hours."
	}
	switch err := s.store.FailOrder(o.AccountID, o.ID, reason, s.now()); {
	case err == nil:
		s.log.ErrorContext(ctx, "order: the server did not finish setting up within 2 hours", "order_id", o.ID)
	case !errors.Is(err, ErrNotFound):
		panic(err)
	}
	if fresh, err := s.store.Order(o.AccountID, o.ID); err == nil {
		*o = fresh
	}
}

func (s *Server) orderPage(w http.ResponseWriter, r *http.Request, o *Order) {
	st := stateOf(r)
	s.expireOrder(r.Context(), o)
	row := orderRowOf(*o)
	if s.paidOrderSlow(*o) {
		row.Reason = lineTakingLonger
	}
	if d := s.workspaceDomain(); d != "" && o.Slug != "" {
		row.Address = o.Slug + "." + d
	}
	if t, err := s.store.Team(o.TeamID); err == nil {
		row.Team = t.Name
	}
	// The install belongs to the order's team: only a member of that team
	// can open it.
	if o.TeamID != ownTeamID(st) {
		row.Elsewhere = true
	}
	s.render(w, http.StatusOK, "server", page{Title: o.Name, Account: st.account, CSRF: st.session.CSRF, Order: &row, Refresh: row.Waiting})
}

func (s *Server) orderDeletePage(w http.ResponseWriter, r *http.Request, o *Order) {
	s.renderOrderDelete(w, r, http.StatusOK, o, "", "/servers/"+o.ID, "/servers/"+o.ID)
}

// renderOrderDelete draws the typed-name form, which posts to base/delete;
// "keep it" goes back to back.
func (s *Server) renderOrderDelete(w http.ResponseWriter, r *http.Request, status int, o *Order, errMsg, base, back string) {
	st := stateOf(r)
	row := orderRowOf(*o)
	if t, err := s.store.Team(o.TeamID); err == nil {
		row.Team = t.Name
	}
	s.render(w, status, "server_delete", page{Title: "Delete " + o.Name, Account: st.account, CSRF: st.session.CSRF, Order: &row, Error: errMsg,
		FormAction: base + "/delete", Back: back})
}

func (s *Server) orderDelete(w http.ResponseWriter, r *http.Request, o *Order) {
	s.deleteOrderForm(w, r, o, "/servers/"+o.ID, "/servers")
}

// deleteOrderForm checks the typed name and destroys the order's server. The
// owner's page and the admin page both use it; base is the order's address
// on that page (the form posts to base/delete) and done where to go after.
func (s *Server) deleteOrderForm(w http.ResponseWriter, r *http.Request, o *Order, base, done string) {
	st := stateOf(r)
	if o.State == orderDeleted || o.State == orderDeleting {
		http.Redirect(w, r, done, http.StatusSeeOther)
		return
	}
	if strings.TrimSpace(r.PostForm.Get("confirm")) != o.Name {
		s.renderOrderDelete(w, r, http.StatusBadRequest, o, "Type the server's name exactly as shown to delete it. Nothing was deleted.", base, done)
		return
	}
	if s.provision == nil {
		s.renderOrderDelete(w, r, http.StatusServiceUnavailable, o, "Servers cannot be deleted from this console right now, because ordering is not set up. Nothing was deleted; tell the console's admin.", base, done)
		return
	}
	if o.State == orderCreating {
		// DigitalOcean may still be making the droplet, so a delete by tag now
		// could find nothing. Mark it; the order's own request or the sweeper
		// deletes the droplet once it exists.
		if err := s.store.MarkOrderDeleting(o.AccountID, o.ID, s.now()); err == nil {
			s.audit(st.account.ID, "order_deleting", "order "+o.ID)
			http.Redirect(w, r, done, http.StatusSeeOther)
			return
		} else if !errors.Is(err, ErrNotFound) {
			panic(err)
		}
		// It left creating meanwhile: delete it the usual way.
	}
	ctx, cancel := context.WithTimeout(r.Context(), doTimeout)
	defer cancel()
	// The records go first, so they never point at an address DigitalOcean
	// may give someone else.
	if err := s.dropRecords(ctx, o.ID); errors.Is(err, errNamesOff) {
		s.log.WarnContext(r.Context(), "order: the server is kept, because its DNS records cannot be deleted while workspace names are off", "order_id", o.ID)
		s.renderOrderDelete(w, r, http.StatusServiceUnavailable, o, "This workspace's address can't be removed while workspace names are off, so the server is kept until it can be. Try again later. If it keeps happening, tell the console's admin.", base, done)
		return
	} else if errors.Is(err, errDomainChanged) {
		s.logRecordsKept(r.Context(), o.ID, err)
		s.renderOrderDelete(w, r, http.StatusConflict, o, domainChangedMsg, base, done)
		return
	} else if err != nil {
		s.log.ErrorContext(r.Context(), "order: the workspace's DNS records were not deleted", "order_id", o.ID, "err", err)
		s.renderOrderDelete(w, r, http.StatusBadGateway, o, "DigitalOcean did not delete the workspace's address just now, so the server was not deleted. Try again in a moment.", base, done)
		return
	}
	if err := s.provision.DO.DeleteDropletsByTag(ctx, orderTag(o.ID)); err != nil {
		s.log.ErrorContext(r.Context(), "order: DigitalOcean did not delete the server", "order_id", o.ID, "err", err)
		s.renderOrderDelete(w, r, http.StatusBadGateway, o, "DigitalOcean did not delete the server just now, so nothing was changed. Try again in a moment.", base, done)
		return
	}
	if err := s.store.DeleteOrder(o.AccountID, o.ID, "", s.now()); errors.Is(err, ErrNotFound) {
		s.orderNotFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	// The order was not deleting while its records were dropped, so a
	// naming call may have made them again since; the orphan sweep is the
	// backstop if this fails.
	if err := s.dropRecords(ctx, o.ID); err != nil {
		s.log.WarnContext(r.Context(), "order: DNS records made during the delete are left for the sweep", "order_id", o.ID, "err", err)
	}
	s.releaseSlug(r.Context(), o.ID)
	s.audit(st.account.ID, "order_deleted", "order "+o.ID)
	s.keepVolume(ctx, o)
	http.Redirect(w, r, done, http.StatusSeeOther)
}

// finishDeleting deletes a deleting order's DNS records by their stored ids,
// then its droplet by tag, and marks the order deleted. On failure it leaves
// the order deleting for the sweeper.
func (s *Server) finishDeleting(ctx context.Context, o *Order) bool {
	ctx, cancel := context.WithTimeout(ctx, doTimeout)
	defer cancel()
	if err := s.dropRecords(ctx, o.ID); err != nil {
		s.logRecordsKept(ctx, o.ID, err)
		return false
	}
	if err := s.provision.DO.DeleteDropletsByTag(ctx, orderTag(o.ID)); err != nil {
		s.log.ErrorContext(ctx, "order: DigitalOcean did not delete the server", "order_id", o.ID, "err", err)
		return false
	}
	if err := s.store.DeleteOrder(o.AccountID, o.ID, "", s.now()); err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "order could not be marked deleted", "order_id", o.ID, "err", err)
		return false
	}
	s.releaseSlug(ctx, o.ID)
	s.audit(o.AccountID, "order_deleted", "order "+o.ID)
	s.keepVolume(ctx, o)
	return true
}

// domainChangedMsg is why a workspace whose records are under another
// domain keeps its server.
const domainChangedMsg = "This workspace's address is under a different domain than the one set now, so it can't be removed. Set HATCHYARD_WORKSPACE_DOMAIN back, or remove the records by hand."

// logRecordsKept logs why a server is kept: its DNS records were not
// deleted. While names are off that is a Warn; the server waits for them.
// Records under another domain need a person, so that is an Error.
func (s *Server) logRecordsKept(ctx context.Context, orderID string, err error) {
	if errors.Is(err, errNamesOff) {
		s.log.WarnContext(ctx, "order: the server is kept, because its DNS records cannot be deleted while workspace names are off", "order_id", orderID)
		return
	}
	if errors.Is(err, errDomainChanged) {
		s.log.ErrorContext(ctx, "order: the server is kept, because its DNS records are under a different domain than HATCHYARD_WORKSPACE_DOMAIN; set it back, or remove the records by hand", "order_id", orderID, "err", err)
		return
	}
	s.log.ErrorContext(ctx, "order: the workspace's DNS records were not deleted", "order_id", orderID, "err", err)
}

// releaseSlug gives up a deleted order's address, which then stays unused
// for 30 days.
func (s *Server) releaseSlug(ctx context.Context, orderID string) {
	if err := s.store.ReleaseSlug(orderID, s.now()); err != nil {
		s.log.ErrorContext(ctx, "order: its address could not be released", "order_id", orderID, "err", err)
	}
}

// --- the API the ordered server calls ---

// apiError answers an /api call with a status and a plain sentence.
func apiError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// apiBody checks the rate limit and content type and decodes a JSON body
// into v. It answers and returns false when the request cannot go on.
func (s *Server) apiBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if !s.apiCalls.take(clientIP(r, s.proxyHops), s.now()) {
		w.Header().Set("Retry-After", "60")
		apiError(w, http.StatusTooManyRequests, "too many requests from this address; try again later")
		return false
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		apiError(w, http.StatusUnsupportedMediaType, "send JSON with Content-Type: application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAPIBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		apiError(w, http.StatusBadRequest, "the body is not the JSON this call takes")
		return false
	}
	return true
}

// orderForToken finds the waiting order a registration token belongs to, by
// the token's SHA-256 (a 256-bit random token's hash is safe to look up
// directly). It answers and returns false when there is none: an unknown,
// used and voided token look the same.
func (s *Server) orderForToken(w http.ResponseWriter, tok string) (Order, bool) {
	refuse := func() { apiError(w, http.StatusForbidden, "that registration token is not valid") }
	if !safeToken.MatchString(tok) {
		refuse()
		return Order{}, false
	}
	o, err := s.store.OrderByTokenHash(hashToken(tok))
	if errors.Is(err, ErrNotFound) {
		refuse()
		return Order{}, false
	}
	if err != nil {
		panic(err)
	}
	if s.now().After(o.TokenExpiresAt) {
		s.expireOrder(logCtx(w), &o)
		apiError(w, http.StatusForbidden, "that registration token has expired")
		return Order{}, false
	}
	if o.State != orderBooting && o.State != orderInstalling {
		apiError(w, http.StatusConflict, "that order is not waiting for a server")
		return Order{}, false
	}
	return o, true
}

type registerBody struct {
	Token       string `json:"token"`
	GatewayURL  string `json:"gateway_url"`
	OperatorKey string `json:"operator_key"`
}

// apiRegister is the ordered server's one call with its operator key. The
// gateway address must be the one that belongs to the droplet DigitalOcean
// made for the order, the console connects to that droplet's IP (never to
// what DNS says), and the gateway must accept the key, before anything is
// stored.
func (s *Server) apiRegister(w http.ResponseWriter, r *http.Request) {
	var body registerBody
	if !s.apiBody(w, r, &body) {
		return
	}
	if run, ok := s.testRunForToken(body.Token); ok {
		s.testRunRegister(w, r, &run, body) // a test run's server (testrun.go)
		return
	}
	o, ok := s.orderForToken(w, body.Token)
	if !ok {
		return
	}
	if s.provision == nil {
		apiError(w, http.StatusServiceUnavailable, "ordering is not set up on this console")
		return
	}
	gwURL, ok := s.gatewayURL(body.GatewayURL)
	key := strings.TrimSpace(body.OperatorKey)
	if !ok || !operatorKeyOK(key) {
		apiError(w, http.StatusBadRequest, "send the gateway's https address and its operator key")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), doTimeout+3*gatewayTimeout)
	defer cancel()
	d, err := s.provision.DO.Droplet(ctx, o.DropletID)
	if err != nil {
		s.log.ErrorContext(r.Context(), "order: DigitalOcean could not look up the server", "order_id", o.ID, "err", err)
		apiError(w, http.StatusBadGateway, "the console could not look up this server at DigitalOcean; try again")
		return
	}
	ip, err := netip.ParseAddr(d.PublicIPv4)
	// A workspace's gateway is at its name. An order with no name is a
	// legacy one, made before every ordered server needed a name (no order
	// is made without one now): its server, still setting up, registers at
	// the sslip name of its IP, as its first-boot script was written.
	domain := s.workspaceDomain()
	if o.Slug != "" && domain == "" {
		apiError(w, http.StatusServiceUnavailable, "workspace names are off on this console")
		return
	}
	want := ""
	if err == nil {
		want = s.orderGatewayURL(&o, ip.String(), domain)
	}
	if o.DropletID == 0 || !d.HasTag(orderTag(o.ID)) || err != nil || !ip.Is4() || gwURL != want {
		s.audit(o.AccountID, "order_register_refused", "order "+o.ID)
		apiError(w, http.StatusForbidden, "that gateway address is not this order's server")
		return
	}
	gwID, problem := s.checkOrderGateway(ctx, gwURL, key, ip)
	if problem != nil {
		apiError(w, http.StatusBadGateway, problem.msg)
		return
	}
	// A stopped server started again on the same order brings the
	// workspace it kept up to date instead of adding one (stopstart.go).
	if o.Restarting {
		s.restoreRegister(w, r, &o, gwURL, gwID, ip, key)
		return
	}
	rowID, err := newRowID()
	if err != nil {
		panic(err)
	}
	sealed, err := s.sealer.Seal(rowID, []byte(key))
	if err != nil {
		panic(err)
	}
	in := Install{ID: rowID, TeamID: o.TeamID, AccountID: o.AccountID, Name: o.Name, URL: gwURL, InstallID: gwID, SealedKey: sealed, CreatedAt: s.now(), PinIP: ip.String()}
	switch err := s.store.CompleteOrder(o.AccountID, o.ID, o.TokenHash, in, s.now()); {
	case errors.Is(err, ErrOrderNotWaiting):
		apiError(w, http.StatusConflict, "that order is not waiting for a server")
		return
	case errors.Is(err, ErrInstallTaken):
		apiError(w, http.StatusConflict, "this gateway is already a workspace of that team")
		return
	case err != nil:
		panic(err)
	}
	s.audit(o.AccountID, "order_registered", "order "+o.ID+" install "+rowID)
	// MCP clients may sign in to it from now on (mcp_gateways.go).
	s.pushIssuerAfterRegister(r.Context(), in)
	// Its agent checks in here from now on (checkin.go).
	s.pushLinkNow(r.Context(), in, true)
	if o.Slug != "" {
		// Its apps get names under <slug>.<domain>, the workspace's own
		// domain, from the gateway itself. That is no base domain: one
		// would give every app a second name under the own domain, which
		// recipes.CheckExtraHost refuses, and no public app would install.
		s.audit(o.AccountID, "workspace_named", "order "+o.ID+" as "+o.Slug)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "registered"})
}

type progressBody struct {
	Token  string `json:"token"`
	Step   string `json:"step"`
	Failed bool   `json:"failed"`
}

// apiProgress records the step the ordered server is on, or that it failed.
func (s *Server) apiProgress(w http.ResponseWriter, r *http.Request) {
	var body progressBody
	if !s.apiBody(w, r, &body) {
		return
	}
	if run, ok := s.testRunForToken(body.Token); ok {
		s.testRunProgress(w, r, &run, body) // a test run's server (testrun.go)
		return
	}
	o, ok := s.orderForToken(w, body.Token)
	if !ok {
		return
	}
	label, ok := stepLabel(body.Step)
	if !ok {
		apiError(w, http.StatusBadRequest, "that is not a step this console knows")
		return
	}
	if body.Step == "naming" && !body.Failed {
		s.nameOrder(w, r, &o)
		return
	}
	var err error
	if body.Failed {
		reason := "Setting up the server stopped at this step: " + label + ". It is still running: delete it below, then order a new one. If it keeps failing, tell the console's admin."
		if body.Step == "naming" {
			reason = "The console could not create this workspace's address. It is still running: delete it below, then order again. If it keeps failing, tell the console's admin."
		}
		if o.Restarting && body.Step != "booting" && body.Step != "naming" {
			// A start that failed while installing may have mounted the
			// kept disk; the step it reached keeps its server from being
			// removed automatically (sweepRestart).
			if err := s.store.OrderProgress(o.AccountID, o.ID, body.Step, orderInstalling, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
				s.log.ErrorContext(r.Context(), "order: the step a failed start reached could not be kept", "order_id", o.ID, "err", err)
			}
		}
		err = s.store.FailOrder(o.AccountID, o.ID, reason, s.now())
		s.audit(o.AccountID, "order_failed", "order "+o.ID+" step "+body.Step)
		if err == nil {
			s.log.ErrorContext(r.Context(), "order: the server stopped setting up", "order_id", o.ID, "step", body.Step)
		}
	} else {
		state := orderInstalling
		if body.Step == "booting" {
			state = o.State // a server that says it is starting is not installing yet
		}
		err = s.store.OrderProgress(o.AccountID, o.ID, body.Step, state, s.now())
	}
	if errors.Is(err, ErrNotFound) {
		apiError(w, http.StatusConflict, "that order is not waiting for a server")
		return
	}
	if err != nil {
		panic(err)
	}
	w.WriteHeader(http.StatusNoContent)
}
