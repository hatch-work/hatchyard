package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDO is the DigitalOcean API as the tests see it. Nothing in the tests
// ever reaches the real one.
type fakeDO struct {
	mu          sync.Mutex
	next        int64
	ip          string // the public IP each new droplet gets
	created     []DropletRequest
	droplets    map[int64]*Droplet
	deletedTags []string
	createErr   error
	// lostAnswer makes CreateDroplet create the droplet and then return
	// this error, like an answer lost on the way back.
	lostAnswer error
	getErr     error
	deleteErr  error
	listErr    error
	// hideTagged makes this many DropletsByTag calls answer with nothing,
	// like a listing that lags behind a create; byTagCalls counts them.
	hideTagged int
	byTagCalls int
	// When set, CreateDroplet signals started and waits for release before
	// it creates anything, like a slow DigitalOcean.
	started chan struct{}
	release chan struct{}
	// volumes are the block storage volumes by id, and createdVolumes every
	// CreateVolume request. Only a stopped server's disk whose snapshot is
	// finished is ever deleted (DeleteArchivedVolume, disksnapshot.go).
	// createVolumeErr fails CreateVolume; lostVolumeAnswer makes it create
	// the volume, then return this error.
	volumes          map[string]*Volume
	createdVolumes   []VolumeRequest
	createVolumeErr  error
	lostVolumeAnswer error
	nextVolume       int
	// accessErr is CheckVolumeAccess's answer; accessChecks counts the
	// calls.
	accessErr    error
	accessChecks int
	// bandwidth is DropletBandwidth's answer by direction, and bandwidthErr
	// its error; bandwidthCalls counts the calls.
	bandwidth      map[string]float64
	bandwidthErr   error
	bandwidthCalls int
	// snapshots are the volume snapshots by id (disksnapshot.go) and
	// createdSnapshots the id of each one made. A new snapshot is finished
	// at once unless snapshotsPending is set; then it stays unfinished
	// (size 0) until finishSnapshots. snapshotErr fails every snapshot
	// call; lostSnapshotAnswer makes a create make the snapshot, then
	// return this error. restores are the volumes asked for from a
	// snapshot; restoreErr fails one, and lostRestoreAnswer makes it, then
	// returns this error. deletedVolumes and deletedSnapshots are the ids
	// deleted.
	snapshots          map[string]*VolumeSnapshot
	createdSnapshots   []string
	snapshotsPending   bool
	snapshotErr        error
	lostSnapshotAnswer error
	nextSnapshot       int
	restores           []VolumeRequest
	restoreErr         error
	lostRestoreAnswer  error
	deletedVolumes     []string
	deletedSnapshots   []string
	// deleteVolumeErr fails DeleteArchivedVolume; readSnapshotErr fails
	// VolumeSnapshot only.
	deleteVolumeErr error
	readSnapshotErr error
}

func newFakeDO() *fakeDO {
	return &fakeDO{next: 1000, ip: "203.0.113.10", droplets: map[int64]*Droplet{}, volumes: map[string]*Volume{}, snapshots: map[string]*VolumeSnapshot{}}
}

func (f *fakeDO) CreateDroplet(_ context.Context, r DropletRequest) (int64, error) {
	if f.release != nil {
		f.started <- struct{}{}
		<-f.release
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return 0, f.createErr
	}
	for _, v := range r.Volumes {
		vol, ok := f.volumes[v]
		if !ok {
			return 0, &doError{op: "create droplet", status: 422, msg: "no such volume"}
		}
		if len(vol.DropletIDs) > 0 {
			return 0, &doError{op: "create droplet", status: 422, msg: "the volume is attached elsewhere"}
		}
	}
	f.next++
	f.created = append(f.created, r)
	f.droplets[f.next] = &Droplet{ID: f.next, Status: "new", PublicIPv4: f.ip, Tags: append([]string(nil), r.Tags...)}
	for _, v := range r.Volumes {
		f.volumes[v].DropletIDs = []int64{f.next}
	}
	if f.lostAnswer != nil {
		return 0, f.lostAnswer
	}
	return f.next, nil
}

func (f *fakeDO) Droplet(_ context.Context, id int64) (Droplet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return Droplet{}, f.getErr
	}
	d, ok := f.droplets[id]
	if !ok {
		return Droplet{}, errDropletGone
	}
	return *d, nil
}

func (f *fakeDO) DeleteDropletsByTag(_ context.Context, tag string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deletedTags = append(f.deletedTags, tag)
	for id, d := range f.droplets {
		if d.HasTag(tag) {
			delete(f.droplets, id)
			// DigitalOcean detaches a deleted droplet's volumes.
			for _, v := range f.volumes {
				v.DropletIDs = slices.DeleteFunc(v.DropletIDs, func(x int64) bool { return x == id })
			}
		}
	}
	return nil
}

func (f *fakeDO) VolumesByName(_ context.Context, name, region string) ([]Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []Volume
	for _, v := range f.volumes {
		if v.Name == name && (region == "" || v.Region == region) {
			c := *v
			c.DropletIDs = slices.Clone(v.DropletIDs)
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeDO) CreateVolume(_ context.Context, r VolumeRequest) (Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createVolumeErr != nil {
		return Volume{}, f.createVolumeErr
	}
	for _, v := range f.volumes {
		if v.Name == r.Name && v.Region == r.Region {
			return Volume{}, &doError{op: "create volume", status: 409, msg: "a volume with that name already exists"}
		}
	}
	f.nextVolume++
	f.createdVolumes = append(f.createdVolumes, r)
	v := &Volume{ID: fmt.Sprintf("0000000%d-0000-4000-8000-000000000000", f.nextVolume), Name: r.Name, Region: r.Region, SizeGB: r.SizeGB}
	f.volumes[v.ID] = v
	if f.lostVolumeAnswer != nil {
		return Volume{}, f.lostVolumeAnswer
	}
	return *v, nil
}

func (f *fakeDO) CheckVolumeAccess(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accessChecks++
	return f.accessErr
}

func (f *fakeDO) DropletBandwidth(_ context.Context, _ int64, direction string, _, _ time.Time) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bandwidthCalls++
	if f.bandwidthErr != nil {
		return 0, f.bandwidthErr
	}
	return f.bandwidth[direction], nil
}

func (f *fakeDO) bandwidthCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bandwidthCalls
}

// volumeList is every volume the fake holds.
func (f *fakeDO) volumeList() []Volume {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Volume
	for _, v := range f.volumes {
		out = append(out, *v)
	}
	return out
}

func (f *fakeDO) OrderDroplets(context.Context) ([]Droplet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []Droplet
	for _, d := range f.droplets {
		if _, ok := d.orderTag(); ok {
			out = append(out, *d)
		}
	}
	return out, nil
}

func (f *fakeDO) DropletsByTag(_ context.Context, tag string) ([]Droplet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byTagCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	if f.hideTagged > 0 {
		f.hideTagged--
		return nil, nil
	}
	var out []Droplet
	for _, d := range f.droplets {
		if d.HasTag(tag) {
			out = append(out, *d)
		}
	}
	return out, nil
}

// addDroplet puts a droplet in the account that the console did not create.
func (f *fakeDO) addDroplet(tags ...string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	f.droplets[f.next] = &Droplet{ID: f.next, Status: "active", PublicIPv4: "203.0.113.50", Tags: tags}
	return f.next
}

func (f *fakeDO) dropletCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.droplets)
}

func (f *fakeDO) createdCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.created)
}

// orderEnv is a console with ordering on, workspace names on under
// example.com, a fake DigitalOcean and a fake gateway that stands in for
// every ordered server.
type orderEnv struct {
	*testEnv
	do *fakeDO
	gw *fakeGateway
}

func newOrderEnv(t *testing.T) *orderEnv {
	return orderEnvOn(newInstallEnv(t))
}

// newOrderEnvWithDSN is newOrderEnv for a console that has its own Sentry
// DSN.
func newOrderEnvWithDSN(t *testing.T, dsn string) *orderEnv {
	e := newEnvWith(t, "", func(c *Config) { c.SentryDSN = dsn })
	e.srv.allowLoopbackHTTP = true
	return orderEnvOn(e)
}

func orderEnvOn(e *testEnv) *orderEnv {
	t := e.t
	do := newFakeDO()
	// The droplets "are" on 127.0.0.1, where the fake gateway listens: the
	// console connects to the droplet IP DigitalOcean reports.
	do.ip = "127.0.0.1"
	gw := newFakeGateway(t, gwKeyA, gwInstallID)
	e.srv.provision = &ProvisionConfig{DO: do, Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", Version: "v1.2.3",
		MaxServers: defaultMaxServers, MaxOrdersPerHour: defaultMaxOrdersPerHour, FailedRetention: defaultFailedRetention}
	// Every ordered server gets its own name, so ordering needs names on.
	e.srv.useNames(&WorkspaceNames{DNS: newRecordingDNS(), Domain: "example.com"})
	e.srv.orderGatewayURL = func(o *Order, ip, domain string) string {
		if ip == do.ip {
			return gw.URL()
		}
		return orderGatewayURL(o, ip, domain)
	}
	return &orderEnv{testEnv: e, do: do, gw: gw}
}

// namesUnset leaves workspace names not set up at all, as on a console
// whose admin never set HATCHYARD_WORKSPACE_DOMAIN.
func (e *orderEnv) namesUnset() {
	e.srv.provision.Names = nil
	e.srv.names.Store(nil)
}

var orderLink = regexp.MustCompile(`^/servers/([0-9a-f]{32})$`)

// mustOrder orders a server through the form and returns the order id.
func (b *browser) mustOrder(name string) string {
	b.e.t.Helper()
	tok := b.csrf("/servers/new")
	rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {b.ownTeamOption()}, "name": {name}})
	m := orderLink.FindStringSubmatch(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || m == nil {
		b.e.t.Fatalf("order: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	return m[1]
}

var userDataToken = regexp.MustCompile(`(?m)^TOKEN='([A-Za-z0-9_-]{43})'$`)

// tokenOf is the registration token in the user data of the n-th droplet.
func (f *fakeDO) tokenOf(t *testing.T, n int) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	m := userDataToken.FindStringSubmatch(f.created[n].UserData)
	if m == nil {
		t.Fatal("no token in the user data")
	}
	return m[1]
}

// api posts a JSON body to an /api route from ip, as an ordered server would.
func (e *testEnv) api(ip, path, contentType string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	var raw []byte
	switch v := body.(type) {
	case string:
		raw = []byte(v)
	default:
		var err error
		if raw, err = json.Marshal(v); err != nil {
			e.t.Fatal(err)
		}
	}
	req := httptest.NewRequest("POST", testPublicURL+path, strings.NewReader(string(raw)))
	req.RemoteAddr = ip + ":50000"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *orderEnv) register(tok, gwURL, key string) *httptest.ResponseRecorder {
	return e.api("198.51.100.7", "/api/register", "application/json", registerBody{Token: tok, GatewayURL: gwURL, OperatorKey: key})
}

func (e *orderEnv) progress(tok, step string, failed bool) *httptest.ResponseRecorder {
	return e.api("198.51.100.7", "/api/register/progress", "application/json", progressBody{Token: tok, Step: step, Failed: failed})
}

func (e *orderEnv) order(acct int64, id string) Order {
	e.t.Helper()
	o, err := e.store.Order(acct, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

func TestOrderFlowFromFormToReadyInstall(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.70")
	if rec := b.do("GET", "/workspaces", nil); !strings.Contains(rec.Body.String(), `href="/servers"`) {
		t.Fatal("the start page does not link to ordering a server")
	}
	if rec := b.do("GET", "/servers/new", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "about 15 minutes") {
		t.Fatalf("order form: %d %s", rec.Code, rec.Body.String())
	}
	id := b.mustOrder("Team server")

	if e.do.createdCount() != 1 {
		t.Fatalf("%d droplets created", e.do.createdCount())
	}
	req := e.do.created[0]
	if req.Region != "nyc3" || req.Size != "s-2vcpu-8gb" || req.Image != "ubuntu-24-04-x64" {
		t.Fatalf("droplet request: %+v", req)
	}
	if len(req.Tags) != 1 || req.Tags[0] != "hatchyard-order-"+id {
		t.Fatalf("droplet tags: %v", req.Tags)
	}
	for _, want := range []string{"EMAIL='buyer@example.test'", "CONSOLE='" + testPublicURL + "'", "HATCHYARD_VERSION='v1.2.3'"} {
		if !strings.Contains(req.UserData, want) {
			t.Errorf("user data lacks %s", want)
		}
	}
	tok := e.do.tokenOf(t, 0)
	o := e.order(acct, id)
	if o.State != orderBooting || o.DropletID != e.do.next || o.TokenHash != hashToken(tok) || o.Region != "nyc3" {
		t.Fatalf("order after create: %+v", o)
	}
	if strings.Contains(dbSnapshot(t, e.store.db), tok) {
		t.Fatal("the registration token itself is stored")
	}

	rec := b.do("GET", "/servers/"+id, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "The server is starting") || !strings.Contains(rec.Body.String(), `http-equiv="refresh"`) {
		t.Fatalf("status page: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.progress(tok, "booting", false); rec.Code != http.StatusNoContent {
		t.Fatalf("progress booting: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.progress(tok, "adding_jenkins", false); rec.Code != http.StatusNoContent {
		t.Fatalf("progress: %d %s", rec.Code, rec.Body.String())
	}
	if rec := b.do("GET", "/servers/"+id, nil); !strings.Contains(rec.Body.String(), "Installing: Installing Jenkins") {
		t.Fatalf("status page after progress: %s", rec.Body.String())
	}

	rec = e.register(tok, e.gw.URL(), gwKeyA)
	if rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), gwKeyA) {
		t.Fatal("the register answer echoes the key")
	}
	o = e.order(acct, id)
	if o.State != orderReady || o.TokenHash != "" || o.InstallRow == "" {
		t.Fatalf("order after register: %+v", o)
	}
	in, err := e.store.Install(teamOf(t, e.testEnv, acct), o.InstallRow)
	if err != nil || in.Name != "Team server" || in.URL != e.gw.URL() || in.InstallID != gwInstallID {
		t.Fatalf("install: %+v %v", in, err)
	}
	if key, err := e.srv.sealer.Open(in.ID, in.SealedKey); err != nil || string(key) != gwKeyA {
		t.Fatal("the stored key does not open to the server's operator key")
	}
	rec = b.do("GET", "/servers/"+id, nil)
	if !strings.Contains(rec.Body.String(), "/installs/"+in.ID) || strings.Contains(rec.Body.String(), `http-equiv="refresh"`) {
		t.Fatalf("ready page: %s", rec.Body.String())
	}
	if rec := b.do("GET", "/installs/"+in.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("the registered install: %d", rec.Code)
	}

	// The token works once.
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusForbidden {
		t.Fatalf("reused token: %d", rec.Code)
	}
	if rec := e.progress(tok, "registering", false); rec.Code != http.StatusForbidden {
		t.Fatalf("progress with a used token: %d", rec.Code)
	}
	if ins, _ := e.store.ListInstalls(teamOf(t, e.testEnv, acct)); len(ins) != 1 {
		t.Fatalf("%d installs after a reused token", len(ins))
	}
}

func TestRegisterRefusesWhatIsNotTheOrdersServer(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.71")
	id := b.mustOrder("Team server")
	tok := e.do.tokenOf(t, 0)
	noInstall := func(what string) {
		t.Helper()
		if ins, _ := e.store.ListInstalls(teamOf(t, e.testEnv, acct)); len(ins) != 0 {
			t.Fatalf("%s stored an install", what)
		}
		if o := e.order(acct, id); o.State != orderBooting || o.TokenHash == "" {
			t.Fatalf("%s changed the order: %+v", what, o)
		}
	}

	wrong, _ := randomToken()
	cases := []struct {
		name        string
		contentType string
		body        any
		want        int
	}{
		{"wrong token", "application/json", registerBody{wrong, e.gw.URL(), gwKeyA}, http.StatusForbidden},
		{"malformed token", "application/json", registerBody{"short", e.gw.URL(), gwKeyA}, http.StatusForbidden},
		{"form, not JSON", "application/x-www-form-urlencoded", "token=" + tok, http.StatusUnsupportedMediaType},
		{"no content type", "", registerBody{tok, e.gw.URL(), gwKeyA}, http.StatusUnsupportedMediaType},
		{"unknown field", "application/json", `{"token":"` + tok + `","account_id":1}`, http.StatusBadRequest},
		{"not https", "application/json", registerBody{tok, "http://yard.203.0.113.10.sslip.io", gwKeyA}, http.StatusBadRequest},
		{"no key", "application/json", registerBody{tok, e.gw.URL(), ""}, http.StatusBadRequest},
		{"another address", "application/json", registerBody{tok, "https://gateway.example.test", gwKeyA}, http.StatusForbidden},
		{"another droplet's address", "application/json", registerBody{tok, "https://yard.203.0.113.99.sslip.io", gwKeyA}, http.StatusForbidden},
	}
	for _, tc := range cases {
		rec := e.api("198.51.100.8", "/api/register", tc.contentType, tc.body)
		if rec.Code != tc.want {
			t.Errorf("%s: %d, want %d (%s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
		noInstall(tc.name)
	}

	// The gateway check fails: nothing stored, and the token still works
	// for the retry.
	e.gw.key = gwKeyB
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusBadGateway {
		t.Fatalf("gateway refusing the key: %d %s", rec.Code, rec.Body.String())
	}
	noInstall("a failed gateway check")
	e.gw.key = gwKeyA

	// A droplet that lost the order's tag is not the order's server.
	e.do.mu.Lock()
	d := e.do.droplets[e.do.next]
	d.Tags = []string{"something-else"}
	e.do.mu.Unlock()
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusForbidden {
		t.Fatalf("untagged droplet: %d", rec.Code)
	}
	noInstall("an untagged droplet")
	e.do.mu.Lock()
	d.Tags = []string{orderTag(id)}
	e.do.mu.Unlock()

	// DigitalOcean cannot be asked.
	e.do.getErr = errors.New("DigitalOcean read droplet: status 500")
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusBadGateway {
		t.Fatalf("DigitalOcean down: %d", rec.Code)
	}
	noInstall("DigitalOcean being down")
	e.do.getErr = nil

	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register after the refusals: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRegisterTokenExpiresAfterTwoHours(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.72")
	id := b.mustOrder("Slow server")
	tok := e.do.tokenOf(t, 0)
	e.clock.Advance(2*time.Hour + time.Minute)
	rec := e.register(tok, e.gw.URL(), gwKeyA)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "expired") {
		t.Fatalf("expired token: %d %s", rec.Code, rec.Body.String())
	}
	o := e.order(acct, id)
	if o.State != orderFailed || o.TokenHash != "" || !strings.Contains(o.Reason, "2 hours") {
		t.Fatalf("order after expiry: %+v", o)
	}
	if ins, _ := e.store.ListInstalls(teamOf(t, e.testEnv, acct)); len(ins) != 0 {
		t.Fatal("an expired token stored an install")
	}
	// The page says so too, and stops refreshing.
	rec = b.do("GET", "/servers/"+id, nil)
	if !strings.Contains(rec.Body.String(), "Failed") || strings.Contains(rec.Body.String(), `http-equiv="refresh"`) {
		t.Fatalf("failed page: %s", rec.Body.String())
	}
}

func TestOrderPageExpiresAnOrderThatNeverRegistered(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.73")
	id := b.mustOrder("Quiet server")
	e.clock.Advance(3 * time.Hour)
	if rec := b.do("GET", "/servers/"+id, nil); !strings.Contains(rec.Body.String(), "within 2 hours") {
		t.Fatalf("page: %s", rec.Body.String())
	}
	if o := e.order(acct, id); o.State != orderFailed {
		t.Fatalf("state %s", o.State)
	}
}

func TestProgressReportsAFailedStep(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.74")
	id := b.mustOrder("Team server")
	tok := e.do.tokenOf(t, 0)
	if rec := e.progress(tok, "no_such_step", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown step: %d", rec.Code)
	}
	if rec := e.progress(tok, "adding_argocd", true); rec.Code != http.StatusNoContent {
		t.Fatalf("failed step: %d", rec.Code)
	}
	o := e.order(acct, id)
	if o.State != orderFailed || !strings.Contains(o.Reason, "Installing Argo CD") || o.TokenHash != "" {
		t.Fatalf("order: %+v", o)
	}
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusForbidden {
		t.Fatalf("register after failure: %d", rec.Code)
	}
	if rec := b.do("GET", "/servers/"+id, nil); !strings.Contains(rec.Body.String(), "Installing Argo CD") {
		t.Fatalf("page: %s", rec.Body.String())
	}
}

func TestOrderingOffExplainsAndOrdersNothing(t *testing.T) {
	e := newOrderEnv(t)
	e.srv.provision = nil
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.75")
	for _, p := range []string{"/servers", "/servers/new"} {
		if rec := b.do("GET", p, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "not set up on this console yet") {
			t.Fatalf("%s: %d %s", p, rec.Code, rec.Body.String())
		}
	}
	tok := b.csrf("/account")
	if rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {"1"}, "name": {"x"}}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("order with ordering off: %d", rec.Code)
	}
	if n, _ := e.store.CountLiveOrders(acct); n != 0 || e.do.createdCount() != 0 {
		t.Fatal("an order was made with ordering off")
	}
}

func TestOrderCreateFailureIsAFailedOrder(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.76")
	e.do.createErr = errors.New("DigitalOcean create droplet: status 422 (unprocessable_entity): region unavailable")
	id := b.mustOrder("Unlucky")
	o := e.order(acct, id)
	if o.State != orderFailed || o.TokenHash != "" || o.FailedAt.IsZero() || !strings.Contains(o.Reason, "DigitalOcean did not create the server") {
		t.Fatalf("order after a failed create: %+v", o)
	}
	if !strings.Contains(e.log.String(), "region unavailable") {
		t.Fatal("the DigitalOcean error was not logged")
	}
}

func TestOrderLimitsPerAccount(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.76")
	tok := b.csrf("/servers/new")
	// A bad name is refused before any limit counts it.
	for i := 0; i < 8; i++ {
		if rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {b.ownTeamOption()}, "name": {""}}); rec.Code != http.StatusBadRequest {
			t.Fatalf("empty name: %d", rec.Code)
		}
	}
	ids := []string{b.mustOrder("One"), b.mustOrder("Two"), b.mustOrder("Three")}
	if rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {b.ownTeamOption()}, "name": {"Four"}}); rec.Code != http.StatusConflict {
		t.Fatalf("a fourth live server: %d", rec.Code)
	}
	// Deleting makes room, but only 5 orders an hour.
	for _, id := range ids[:3] {
		csrf := b.csrf("/servers/" + id + "/delete")
		name := e.order(acct, id).Name
		if rec := b.do("POST", "/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {name}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("delete: %d", rec.Code)
		}
	}
	b.mustOrder("Four")
	b.mustOrder("Five")
	if rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {b.ownTeamOption()}, "name": {"Six"}}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("sixth order in an hour: %d", rec.Code)
	}
	// The hourly count lives in the database: a restarted console (a new
	// server on the same store) still refuses.
	srv2, err := New(Config{Store: e.store, Sealer: e.srv.sealer, PublicURL: testPublicURL, Now: e.clock.Now, Provision: e.srv.provision})
	if err != nil {
		t.Fatal(err)
	}
	srv2.params = cheapParams
	e.h = srv2.Handler()
	if rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {b.ownTeamOption()}, "name": {"Six"}}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("sixth order after a restart: %d", rec.Code)
	}
	e.clock.Advance(time.Hour + time.Minute)
	b.mustOrder("Six")
	if e.do.createdCount() != 6 {
		t.Fatalf("%d droplets created", e.do.createdCount())
	}
	if !strings.Contains(e.log.String(), "limit on account orders per hour") {
		t.Fatal("the refused order was not logged")
	}
}

func TestOrderLimitsAcrossAccounts(t *testing.T) {
	e := newOrderEnv(t)
	e.srv.provision.MaxServers = 2
	a, _ := e.signedInSiteAdmin("first@example.test", "192.0.2.81")
	b, _ := e.signedInSiteAdmin("second@example.test", "192.0.2.82")
	a.mustOrder("A one")
	b.mustOrder("B one")
	tok := b.csrf("/servers/new")
	rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {b.ownTeamOption()}, "name": {"B two"}})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "cannot take more server orders") {
		t.Fatalf("over the global server cap: %d", rec.Code)
	}
	e.srv.provision.MaxServers = 100
	e.srv.provision.MaxOrdersPerHour = 3
	b.mustOrder("B two")
	if rec := a.do("POST", "/servers", url.Values{"csrf": {a.csrf("/servers/new")}, "team": {"1"}, "name": {"A two"}}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("over the global hourly cap: %d", rec.Code)
	}
	if e.do.createdCount() != 3 {
		t.Fatalf("%d droplets created", e.do.createdCount())
	}
}

// Parallel orders cannot get past the caps: the count and the insert are one
// statement.
func TestParallelOrdersStayWithinTheCaps(t *testing.T) {
	for _, tc := range []struct {
		name       string
		maxServers int
		want       int
	}{{"account cap", 100, maxLiveOrders}, {"global cap", 2, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newOrderEnv(t)
			e.srv.provision.MaxServers = tc.maxServers
			b, _ := e.signedInSiteAdmin("buyer@example.test", "192.0.2.83")
			tok := b.csrf("/servers/new")
			team := b.ownTeamOption()
			session := b.cookies[sessionCookie].Value
			var wg sync.WaitGroup
			codes := make([]int, 5)
			for i := range codes {
				wg.Add(1)
				go func() {
					defer wg.Done()
					form := url.Values{"csrf": {tok}, "team": {team}, "name": {"Parallel " + strconv.Itoa(i)}}
					req := httptest.NewRequest("POST", testPublicURL+"/servers", strings.NewReader(form.Encode()))
					req.RemoteAddr = "192.0.2.83:40000"
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
					rec := httptest.NewRecorder()
					e.h.ServeHTTP(rec, req)
					codes[i] = rec.Code
				}()
			}
			wg.Wait()
			if n := e.do.createdCount(); n != tc.want {
				t.Fatalf("%d droplets created from 5 parallel orders (codes %v), want %d", n, codes, tc.want)
			}
		})
	}
}

func TestOrderDeleteNeedsTheNameAndDeletesByTag(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.77")
	id := b.mustOrder("Team server")
	tok := e.do.tokenOf(t, 0)
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d", rec.Code)
	}
	installRow := e.order(acct, id).InstallRow

	if rec := b.do("GET", "/servers/"+id+"/delete", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `name="confirm"`) {
		t.Fatalf("delete page: %d", rec.Code)
	}
	csrf := b.csrf("/servers/" + id + "/delete")
	if rec := b.do("POST", "/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"team server"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong name: %d", rec.Code)
	}
	e.do.deleteErr = errors.New("DigitalOcean delete droplets: status 500")
	if rec := b.do("POST", "/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"Team server"}}); rec.Code != http.StatusBadGateway {
		t.Fatalf("DigitalOcean failing: %d", rec.Code)
	}
	if o := e.order(acct, id); o.State != orderReady {
		t.Fatalf("a failed delete changed the order: %s", o.State)
	}
	if len(e.do.deletedTags) != 0 {
		t.Fatal("a delete went through on a wrong name or an error")
	}
	e.do.deleteErr = nil

	rec := b.do("POST", "/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"Team server"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/servers" {
		t.Fatalf("delete: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if len(e.do.deletedTags) != 1 || e.do.deletedTags[0] != "hatchyard-order-"+id || len(e.do.droplets) != 0 {
		t.Fatalf("deleted tags %v, droplets left %d", e.do.deletedTags, len(e.do.droplets))
	}
	o := e.order(acct, id)
	if o.State != orderDeleted || o.DeletedAt.IsZero() || o.InstallRow != "" {
		t.Fatalf("order after delete: %+v", o)
	}
	if _, err := e.store.Install(teamOf(t, e.testEnv, acct), installRow); !errors.Is(err, ErrNotFound) {
		t.Fatal("the server's install is still there")
	}
	if rec := b.do("GET", "/servers", nil); !strings.Contains(rec.Body.String(), "Deleted") {
		t.Fatal("the list does not show the server as deleted")
	}
	// A deleted order no longer counts against the limit.
	if n, _ := e.store.CountLiveOrders(acct); n != 0 {
		t.Fatalf("%d live orders", n)
	}
}

func TestOrdersAreIsolatedBetweenAccounts(t *testing.T) {
	e := newOrderEnv(t)
	spareTeam(t, e.testEnv) // team ids differ from account ids
	a, acctA := e.signedInSiteAdmin("first@example.test", "192.0.2.78")
	b, acctB := e.signedInSiteAdmin("second@example.test", "192.0.2.79")
	idA := a.mustOrder("First's server")
	tokA := e.do.tokenOf(t, 0)

	for _, p := range []string{"/servers/" + idA, "/servers/" + idA + "/delete"} {
		if rec := b.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("second account GET %s: %d", p, rec.Code)
		}
	}
	csrf := b.csrf("/account")
	if rec := b.do("POST", "/servers/"+idA+"/delete", url.Values{"csrf": {csrf}, "confirm": {"First's server"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("second account deleting: %d", rec.Code)
	}
	if len(e.do.deletedTags) != 0 {
		t.Fatal("the second account deleted the first account's droplet")
	}
	if rec := b.do("GET", "/servers", nil); strings.Contains(rec.Body.String(), "First's server") {
		t.Fatal("the second account's list shows the first account's server")
	}

	// The server registers into the account that ordered it, not anyone else's.
	if rec := e.register(tokA, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d", rec.Code)
	}
	if ins, _ := e.store.ListInstalls(teamOf(t, e.testEnv, acctB)); len(ins) != 0 {
		t.Fatal("the install landed in the second account")
	}
	if ins, _ := e.store.ListInstalls(teamOf(t, e.testEnv, acctA)); len(ins) != 1 {
		t.Fatal("the install is not in the first account")
	}
}

func TestRegisterIsRateLimitedPerAddress(t *testing.T) {
	e := newOrderEnv(t)
	wrong, _ := randomToken()
	for i := 0; i < apiPerWindow; i++ {
		if rec := e.api("198.51.100.9", "/api/register/progress", "application/json", progressBody{Token: wrong, Step: "booting"}); rec.Code != http.StatusForbidden {
			t.Fatalf("call %d: %d", i, rec.Code)
		}
	}
	if rec := e.api("198.51.100.9", "/api/register/progress", "application/json", progressBody{Token: wrong, Step: "booting"}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over the limit: %d", rec.Code)
	}
	if rec := e.api("198.51.100.10", "/api/register/progress", "application/json", progressBody{Token: wrong, Step: "booting"}); rec.Code != http.StatusForbidden {
		t.Fatalf("another address: %d", rec.Code)
	}
}

func TestAPIRoutesIgnoreSessionsAndCSRF(t *testing.T) {
	e := newOrderEnv(t)
	b, _ := e.signedInSiteAdmin("buyer@example.test", "192.0.2.80")
	// A signed-in browser posting a form to the API gets nothing from its
	// cookie: the API wants JSON and a token.
	csrf := b.csrf("/account")
	rec := b.do("POST", "/api/register", url.Values{"csrf": {csrf}, "token": {"x"}})
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("form post to the API: %d", rec.Code)
	}
	// GET is not a route.
	if rec := b.do("GET", "/api/register", nil); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/register: %d", rec.Code)
	}
}
