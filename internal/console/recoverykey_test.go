package console

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/deploy"
	"github.com/hatch-work/hatchyard/internal/setuprecord"
)

// keyText finds a whole recovery key in some text.
var keyText = regexp.MustCompile(`hyrk_[A-Za-z0-9_-]{43}`)

func (e *orderEnv) recoveryKey(tok string) *httptest.ResponseRecorder {
	return e.api("198.51.100.7", "/api/orders/recovery-key", "application/json", recoveryKeyBody{Token: tok})
}

// storedKey opens order id's sealed recovery key; ok is false when it has
// none.
func (e *orderEnv) storedKey(id string) (string, bool) {
	e.t.Helper()
	sealed, err := e.store.OrderRecoveryKey(id)
	if err != nil {
		return "", false
	}
	plain, err := e.srv.sealer.Open(recoveryKeyAAD(id), sealed)
	if err != nil {
		e.t.Fatalf("the sealed key does not open: %v", err)
	}
	if _, err := setuprecord.ParseKey(string(plain)); err != nil {
		e.t.Fatalf("the stored key is not a recovery key: %v", err)
	}
	return string(plain), true
}

// noKeyLeaks fails when a recovery key shows anywhere but where it is
// sealed: in the user data, the audit log or the database in plain text.
func (e *orderEnv) noKeyLeaks(userData, key string) {
	e.t.Helper()
	if keyText.MatchString(userData) || key != "" && strings.Contains(userData, key) {
		e.t.Fatal("the user data holds a recovery key")
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE detail LIKE '%hyrk%' OR action LIKE '%hyrk%'`).Scan(&n); err != nil || n != 0 {
		e.t.Fatalf("the audit log holds a recovery key (%d, %v)", n, err)
	}
	if strings.Contains(dbSnapshot(e.t, e.store.db), "hyrk_") {
		e.t.Fatal("the database holds a recovery key in plain text")
	}
}

// A server with a data disk at a release that takes --recovery-key-file
// gets a key, made by the console and kept sealed; an older release or a
// server without a disk gets none, and its script asks for none.
func TestRecoveryKeyMadeForDataDiskServers(t *testing.T) {
	cases := []struct {
		name, version string
		noDisk        bool
		want          bool
	}{
		{"v0.3.22", "v0.3.22", false, true},
		{"later", "v1.2.3", false, true},
		{"v0.3.21, before the metadata block", "v0.3.21", false, false},
		{"pre-release before", "v0.3.22-rc.1", false, false},
		{"no disk", "v0.3.22", true, false},
		{"before data disks", "v0.3.18", false, false},
	}
	for _, c := range cases {
		for _, paid := range []bool{true, false} {
			e := newOrderEnv(t)
			e.srv.provision.Version = c.version
			if c.noDisk {
				e.setAccess(forbiddenVolumes())
			}
			var id string
			if paid {
				acct, team := e.paidBuyer("buyer@example.test")
				id = e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_key")).ID
			} else {
				b, _ := e.signedInSiteAdmin("buyer@example.test", "192.0.2.90")
				id = b.mustOrder("Team server")
			}
			ud := e.lastCreated().UserData
			key, ok := e.storedKey(id)
			if ok != c.want {
				t.Errorf("%s (paid %t): key %t, want %t", c.name, paid, ok, c.want)
			}
			if got := strings.Contains(ud, "--recovery-key-file -"); got != c.want {
				t.Errorf("%s (paid %t): --recovery-key-file %t, want %t", c.name, paid, got, c.want)
			}
			if got := strings.Contains(ud, "/api/orders/recovery-key"); got != c.want {
				t.Errorf("%s (paid %t): the script asks for a key: %t, want %t", c.name, paid, got, c.want)
			}
			e.noKeyLeaks(ud, key)
		}
	}
}

// An order keeps its first key: a second try hands over the same one.
func TestRecoveryKeyIsKeptOnce(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_once"))
	first, ok := e.storedKey(o.ID)
	if !ok {
		t.Fatal("no key")
	}
	if err := e.srv.keepRecoveryKey(o.ID); err != nil {
		t.Fatal(err)
	}
	if again, _ := e.storedKey(o.ID); again != first {
		t.Fatal("the order's key changed")
	}
	// A sealed key opens only for its own order.
	sealed, _ := e.store.OrderRecoveryKey(o.ID)
	if _, err := e.srv.sealer.Open(recoveryKeyAAD("0123456789abcdef0123456789abcdef"), sealed); err == nil {
		t.Fatal("the sealed key opens for another order")
	}
}

func TestRecoveryKeyEndpoint(t *testing.T) {
	e := newOrderEnv(t)
	logs := e.captureLogs()
	defer noKeyInLogs(t, logs)
	e.srv.provision.Version = "v0.3.22"
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.91")
	id := b.mustOrder("Team server")
	tok := e.do.tokenOf(t, 0)
	want, ok := e.storedKey(id)
	if !ok {
		t.Fatal("no key")
	}

	// Junk and unknown tokens are refused alike, and nothing is given away.
	for _, bad := range []string{"", "x", strings.Repeat("A", 43)} {
		rec := e.recoveryKey(bad)
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "hyrk_") {
			t.Fatalf("token %q: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	if rec := e.api("198.51.100.7", "/api/orders/recovery-key", "text/plain", recoveryKeyBody{Token: tok}); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("not JSON: %d", rec.Code)
	}
	if rec := e.api("198.51.100.7", "/api/orders/recovery-key", "application/json", `{"token":"`+tok+`","extra":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", rec.Code)
	}

	// The server's token gets its key, more than once (a re-run of the
	// first-boot script), and nothing caches it.
	for i := 0; i < 2; i++ {
		rec := e.recoveryKey(tok)
		if rec.Code != http.StatusOK {
			t.Fatalf("fetch %d: %d %s", i, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control %q", rec.Header().Get("Cache-Control"))
		}
		var got struct {
			Key string `json:"recovery_key"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Key != want {
			t.Fatalf("fetch %d: the answer is not the order's key (%v)", i, err)
		}
	}
	var fetched *string
	if err := e.store.db.QueryRow(`SELECT recovery_key_fetched_at FROM orders WHERE id = ?`, id).Scan(&fetched); err != nil || fetched == nil {
		t.Fatalf("fetched_at not recorded: %v", err)
	}
	// fetched_at is the last fetch; only the first is audited.
	e.clock.Advance(time.Minute)
	if rec := e.recoveryKey(tok); rec.Code != http.StatusOK {
		t.Fatalf("third fetch: %d", rec.Code)
	}
	if err := e.store.db.QueryRow(`SELECT recovery_key_fetched_at FROM orders WHERE id = ?`, id).Scan(&fetched); err != nil || fetched == nil || *fetched != ts(e.clock.Now()) {
		t.Fatalf("fetched_at is not the last fetch: %v %v", fetched, err)
	}
	if rows := e.auditRows("order_recovery_key_fetched"); len(rows) != 1 || rows[0] != "order "+id {
		t.Fatalf("audit %q", rows)
	}
	e.noKeyLeaks(e.lastCreated().UserData, want)

	// Once the server has registered, the key is not handed out again.
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.recoveryKey(tok); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "hyrk_") {
		t.Fatalf("after register: %d %s", rec.Code, rec.Body.String())
	}
	// The console still keeps it, to bring the server back later.
	if again, ok := e.storedKey(e.order(acct, id).ID); !ok || again != want {
		t.Fatal("the key was not kept after register")
	}
	e.noKeyLeaks("", want)
}

// An order that has registered, or no longer waits, is refused with 409
// even while its token is still on it; one without a key gets 404.
func TestRecoveryKeyEndpointRefusals(t *testing.T) {
	e := newOrderEnv(t)
	e.srv.provision.Version = "v0.3.22"
	b, _ := e.signedInSiteAdmin("buyer@example.test", "192.0.2.92")
	id := b.mustOrder("Team server")
	tok := e.do.tokenOf(t, 0)
	// A second server registers; the first is made to look registered
	// with that install while its token is still on it.
	other := b.mustOrder("Other server")
	if rec := e.register(e.do.tokenOf(t, 1), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.store.db.Exec(`UPDATE orders SET install_row = (SELECT install_row FROM orders WHERE id = ?) WHERE id = ?`, other, id); err != nil {
		t.Fatal(err)
	}
	if rec := e.recoveryKey(tok); rec.Code != http.StatusConflict {
		t.Fatalf("registered: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.store.db.Exec(`UPDATE orders SET install_row = NULL, state = ? WHERE id = ?`, orderReady, id); err != nil {
		t.Fatal(err)
	}
	if rec := e.recoveryKey(tok); rec.Code != http.StatusConflict {
		t.Fatalf("not waiting: %d %s", rec.Code, rec.Body.String())
	}

	e2 := newOrderEnv(t)
	e2.srv.provision.Version = "v0.3.21"
	b2, _ := e2.signedInSiteAdmin("buyer@example.test", "192.0.2.93")
	b2.mustOrder("Team server")
	if rec := e2.recoveryKey(e2.do.tokenOf(t, 0)); rec.Code != http.StatusNotFound {
		t.Fatalf("no key: %d %s", rec.Code, rec.Body.String())
	}
	if n := len(e2.auditRows("order_recovery_key_fetched")); n != 0 {
		t.Fatalf("%d fetches audited", n)
	}
}

// The script asks for the key only with a data disk at a release that
// takes it, sends the token in a body read from stdin, and pipes the key
// into the install, never onto a command line.
func TestUserDataRecoveryKeyFlag(t *testing.T) {
	for _, c := range []struct {
		version string
		disk    bool
		want    bool
	}{
		{"v0.3.22", true, true},
		{"v1.2.3", true, true},
		{"v0.3.22-rc.2", true, false},
		{"v0.3.21", true, false},
		{"v0.3.22", false, false},
		{"", true, false},
	} {
		in := goldenInput
		in.Version, in.DataDisk = c.version, c.disk
		got, err := renderUserData(in)
		if err != nil {
			t.Fatal(err)
		}
		own := strings.Replace(got, deploy.InstallScript, "", 1)
		if has := strings.Contains(own, "--recovery-key-file -"); has != c.want {
			t.Errorf("%s disk %t: flag %t, want %t", c.version, c.disk, has, c.want)
		}
		if keyText.MatchString(own) {
			t.Errorf("%s: the script holds a key", c.version)
		}
		if !c.want {
			if strings.Contains(own, "RKEY") || strings.Contains(own, "recovery-key") {
				t.Errorf("%s disk %t: the script mentions a recovery key", c.version, c.disk)
			}
			continue
		}
		for _, want := range []string{
			`ans=$(printf '{"token":"%s"}' "$TOKEN" | ask /api/orders/recovery-key) || ans=""`,
			`good_key "$RKEY" || fail`,
			`printf '%s\n' "$RKEY" | HATCHYARD_VERSION='` + c.version + `' sh /root/hatchyard-install.sh --domain "$DOMAIN" --email "$EMAIL" --data-disk auto --recovery-key-file - || fail`,
		} {
			if !strings.Contains(own, want) {
				t.Errorf("%s: the script lacks %q", c.version, want)
			}
		}
		if strings.Count(own, "--data-binary @-") != 2 || strings.Contains(own, "set -x") || strings.Contains(own, `echo "$RKEY"`) {
			t.Errorf("%s: the key's fetch or hand-over is not private", c.version)
		}
		if i, j := strings.Index(own, "good_key \"$RKEY\" || fail"), strings.Index(own, "--recovery-key-file -"); i < 0 || i > j {
			t.Errorf("%s: the key is not checked before the install", c.version)
		}
	}
}

// goodKeyFunc is the good_key function of the rendered script.
var goodKeyFunc = regexp.MustCompile(`(?s)\ngood_key\(\) \{\n.*?\n\}\n`)

// The script's key check takes a recovery key and nothing else, run in a
// real shell where one is at hand.
func TestUserDataGoodKeyRejectsJunk(t *testing.T) {
	in := goldenInput
	in.Version, in.DataDisk = "v0.3.22", true
	got, err := renderUserData(in)
	if err != nil {
		t.Fatal(err)
	}
	fn := goodKeyFunc.FindString(got)
	if fn == "" {
		t.Fatal("no good_key in the script")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	k, err := setuprecord.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	good := k.String()
	for _, c := range []struct {
		in string
		ok bool
	}{
		{good, true},
		{"hyrk_" + strings.Repeat("A", 43), true},
		{"hyrk_" + strings.Repeat("-_", 21) + "z", true},
		{"", false},
		{"hyrk_", false},
		{"hyrk_" + strings.Repeat("A", 42), false},
		{"hyrk_" + strings.Repeat("A", 44), false},
		{"hyrk_" + strings.Repeat("A", 42) + "!", false},
		{"hyrk_" + strings.Repeat("A", 42) + " ", false},
		{"hyrk_" + strings.Repeat("A", 21) + "\n" + strings.Repeat("A", 21), false},
		{good + "\n" + good, false},
		{"HYRK_" + strings.Repeat("A", 43), false},
		{"xhyrk" + strings.Repeat("A", 43), false},
		{"hyrk_" + strings.Repeat("A", 40) + "$(x", false},
		{`{"error":"that registration token is not valid"}`, false},
	} {
		// The value goes in the environment: a Windows command line
		// cannot carry a line break.
		cmd := exec.Command(sh, "-c", fn+`good_key "$HY_TEST_KEY"`)
		cmd.Env = append(os.Environ(), "HY_TEST_KEY="+c.in)
		err := cmd.Run()
		if (err == nil) != c.ok {
			t.Errorf("good_key(%q) = %v, want ok %t", c.in, err, c.ok)
		}
	}
}

// The script with the key's fetch parses as a POSIX shell script.
func TestUserDataWithRecoveryKeyIsValidShell(t *testing.T) {
	in := goldenInput
	in.Version, in.DataDisk = "v0.3.22", true
	got, err := renderUserData(in)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	if out, err := exec.Command(sh, "-n", "-c", got).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
}

// keptFirstServer places a paid order with slug "acme" at release
// version, removes its server and keeps its disk. It returns the account,
// the team, the first order and its disk.
func (e *orderEnv) keptFirstServer(version string) (int64, int64, Order, Volume) {
	e.t.Helper()
	e.srv.provision.Version = version
	e.srv.slugGen = slugSequence("acme", "bcde2345")
	acct, team := e.paidBuyer("buyer@example.test")
	first := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_first"))
	v, ok := e.volumeOf(first.ID)
	if !ok {
		e.t.Fatal("no disk")
	}
	if _, err := e.store.db.Exec(`UPDATE orders SET state = 'deleting' WHERE id = ?`, first.ID); err != nil {
		e.t.Fatal(err)
	}
	cur := e.anyOrder(first.ID)
	if !e.srv.finishDeleting(context.Background(), &cur) {
		e.t.Fatal("the server was not removed")
	}
	e.keptDisk(acct, first.ID)
	return acct, team, e.anyOrder(first.ID), v
}

// sameAddress gives the kept order the address the next order gets
// ("bcde2345"), as when a workspace comes back under its own name.
func (e *orderEnv) sameAddress(id string) {
	e.t.Helper()
	if _, err := e.store.db.Exec(`UPDATE orders SET slug = 'bcde2345' WHERE id = ?`, id); err != nil {
		e.t.Fatal(err)
	}
}

// A server with a recovery key takes a kept disk of the same address whose
// order has a key, and takes that key with it: hatchyard up's restore path
// opens the disk's setup record with it.
func TestReusedDiskCarriesItsRecoveryKey(t *testing.T) {
	e := newOrderEnv(t)
	acct, team, first, v := e.keptFirstServer("v0.3.22")
	firstKey, ok := e.storedKey(first.ID)
	if !ok {
		t.Fatal("the first order has no key")
	}
	e.sameAddress(first.ID)
	second := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_second"))
	got := e.anyOrder(second.ID)
	if got.Slug != "bcde2345" || got.VolumeID != v.ID || len(e.do.volumeList()) != 1 {
		t.Fatalf("the disk was not reused: %+v", got)
	}
	if !slices.Equal(e.lastCreated().Volumes, []string{v.ID}) {
		t.Fatal("the kept disk is not attached")
	}
	if key, ok := e.storedKey(second.ID); !ok || key != firstKey {
		t.Fatal("the new order does not hold the kept disk's key")
	}
	// The key is sealed for the new order, and the kept order keeps its own.
	if again, ok := e.storedKey(first.ID); !ok || again != firstKey {
		t.Fatal("the kept order lost its key")
	}
	e.noKeyLeaks(e.lastCreated().UserData, firstKey)
	tok := e.do.tokenOf(t, len(e.do.created)-1)
	rec := e.recoveryKey(tok)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), firstKey) {
		t.Fatalf("the server is not handed the disk's key: %d", rec.Code)
	}
}

// A kept disk whose order has no recovery key, or that belongs to another
// address, is not taken by a server with a key: it gets a new blank disk.
func TestKeptDiskNotReusedWithoutMatchingKey(t *testing.T) {
	for _, c := range []string{"no key", "other address"} {
		e := newOrderEnv(t)
		var acct, team int64
		var first Order
		var v Volume
		if c == "no key" {
			// Made at a release before keys (no metadata block yet); the next
			// one is pinned after.
			acct, team, first, v = e.keptFirstServer("v0.3.21")
			e.srv.provision.Version = "v0.3.22"
			if _, ok := e.storedKey(first.ID); ok {
				t.Fatal("an order before keys has one")
			}
			e.sameAddress(first.ID)
		} else {
			acct, team, first, v = e.keptFirstServer("v0.3.22")
		}
		second := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_second"))
		got := e.anyOrder(second.ID)
		nv, ok := e.volumeOf(second.ID)
		if got.VolumeID == v.ID || !ok || got.VolumeID != nv.ID || len(e.do.volumeList()) != 2 {
			t.Fatalf("%s: the kept disk was reused or no new one made: %+v", c, got)
		}
		if old := e.anyOrder(first.ID); old.VolumeState != volumeKept {
			t.Fatalf("%s: the kept disk is %q", c, old.VolumeState)
		}
		if _, ok := e.storedKey(second.ID); !ok {
			t.Fatalf("%s: the new order has no key", c)
		}
	}
}

// lockedBuffer is a log sink safe for the console's goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureLogs sends the console's log to a buffer, at every level.
func (e *orderEnv) captureLogs() *lockedBuffer {
	buf := &lockedBuffer{}
	e.srv.log = slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return buf
}

// noKeyInLogs fails when the log holds any part of a recovery key.
func noKeyInLogs(t *testing.T, logs *lockedBuffer) {
	t.Helper()
	if strings.Contains(logs.String(), "hyrk") {
		t.Fatal("the log holds a recovery key")
	}
}

// An expired token gets no key, and the route shares the API's limit per
// address.
func TestRecoveryKeyEndpointExpiredAndLimited(t *testing.T) {
	e := newOrderEnv(t)
	e.srv.provision.Version = "v0.3.22"
	b, _ := e.signedInSiteAdmin("buyer@example.test", "192.0.2.94")
	b.mustOrder("Team server")
	tok := e.do.tokenOf(t, 0)
	e.clock.Advance(orderTokenTTL + time.Minute)
	if rec := e.recoveryKey(tok); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "hyrk") {
		t.Fatalf("expired: %d %s", rec.Code, rec.Body.String())
	}
	wrong, _ := randomToken()
	for i := 0; i < apiPerWindow; i++ {
		if rec := e.api("198.51.100.11", "/api/orders/recovery-key", "application/json", recoveryKeyBody{Token: wrong}); rec.Code != http.StatusForbidden {
			t.Fatalf("call %d: %d", i, rec.Code)
		}
	}
	if rec := e.api("198.51.100.11", "/api/orders/recovery-key", "application/json", recoveryKeyBody{Token: wrong}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over the limit: %d", rec.Code)
	}
}

// A key that does not open gives a 500 that says nothing of it, and the
// log holds the order id only.
func TestRecoveryKeyEndpointUnopenableKey(t *testing.T) {
	e := newOrderEnv(t)
	logs := e.captureLogs()
	e.srv.provision.Version = "v0.3.22"
	b, _ := e.signedInSiteAdmin("buyer@example.test", "192.0.2.95")
	id := b.mustOrder("Team server")
	tok := e.do.tokenOf(t, 0)
	// Sealed for another order: it does not open for this one.
	wrong, err := e.srv.sealer.Seal(recoveryKeyAAD("0123456789abcdef0123456789abcdef"), []byte("hyrk_"+strings.Repeat("A", 43)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE orders SET recovery_key = ? WHERE id = ?`, wrong, id); err != nil {
		t.Fatal(err)
	}
	rec := e.recoveryKey(tok)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "hyrk") {
		t.Fatalf("unopenable: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), "recovery key could not be opened") || !strings.Contains(logs.String(), id) {
		t.Fatalf("not logged: %s", logs.String())
	}
	noKeyInLogs(t, logs)
	if n := len(e.auditRows("order_recovery_key_fetched")); n != 0 {
		t.Fatalf("%d fetches audited", n)
	}
}

// A kept disk whose key cannot be opened is not taken: the new server gets
// a new blank disk, the error is logged without key text.
func TestKeptDiskWithUnopenableKeyNotReused(t *testing.T) {
	e := newOrderEnv(t)
	logs := e.captureLogs()
	acct, team, first, v := e.keptFirstServer("v0.3.22")
	e.sameAddress(first.ID)
	wrong, err := e.srv.sealer.Seal(recoveryKeyAAD("0123456789abcdef0123456789abcdef"), []byte("hyrk_"+strings.Repeat("A", 43)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE orders SET recovery_key = ? WHERE id = ?`, wrong, first.ID); err != nil {
		t.Fatal(err)
	}
	second := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_second"))
	got := e.anyOrder(second.ID)
	if got.VolumeID == v.ID || len(e.do.volumeList()) != 2 || e.anyOrder(first.ID).VolumeState != volumeKept {
		t.Fatalf("the kept disk was taken: %+v", got)
	}
	if !strings.Contains(logs.String(), "recovery key could not be read") {
		t.Fatalf("not logged: %s", logs.String())
	}
	noKeyInLogs(t, logs)
}

// Of a team's kept disks, a server with a key takes the one of its own
// address, even when a newer one of another address is kept too.
func TestKeptDiskOfOwnAddressFoundAmongOthers(t *testing.T) {
	e := newOrderEnv(t)
	logs := e.captureLogs()
	acct, team, first, v := e.keptFirstServer("v0.3.22")
	firstKey, _ := e.storedKey(first.ID)
	// A newer kept disk of another address.
	newer := e.anyOrder(first.ID)
	newer.ID = "fedcba9876543210fedcba9876543210"
	if _, err := e.store.db.Exec(`INSERT INTO orders (id, team_id, account_id, name, state, token_expires_at, region, size, image, created_at, updated_at, slug,
			volume_id, volume_name, volume_gb, volume_state, volume_detached_at)
		VALUES (?, ?, ?, 'Other', 'deleted', ?, 'nyc3', 's', 'i', ?, ?, 'other1', 'vol-other', 'other-disk', 20, ?, ?)`,
		newer.ID, team, acct, ts(e.clock.Now()), ts(e.clock.Now()), ts(e.clock.Now()), volumeKept, ts(e.clock.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	e.sameAddress(first.ID)
	second := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_second"))
	if got := e.anyOrder(second.ID); got.VolumeID != v.ID {
		t.Fatalf("the disk of its own address was not taken: %+v", got)
	}
	if key, _ := e.storedKey(second.ID); key != firstKey {
		t.Fatal("the key was not carried")
	}
	noKeyInLogs(t, logs)
}

// fetchBlock is the rendered script's key fetch, from the loop to the check.
var fetchBlock = regexp.MustCompile(`(?s)\nRKEY=""\ntries=0\n.*?\ngood_key "\$RKEY" \|\| fail\n`)

// The script's fetch, run in a real shell against a stand-in console: a
// good answer gives the key at once; 403, 404 and 409 fail at once; other
// answers are tried 5 times, then fail.
func TestUserDataFetchesTheKey(t *testing.T) {
	in := goldenInput
	in.Version, in.DataDisk = "v0.3.22", true
	got, err := renderUserData(in)
	if err != nil {
		t.Fatal(err)
	}
	fn, block := goodKeyFunc.FindString(got), fetchBlock.FindString(got)
	if fn == "" || block == "" {
		t.Fatal("no key fetch in the script")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	k, _ := setuprecord.NewKey()
	good := k.String()
	for _, c := range []struct {
		name, answer, want string
	}{
		{"key", `{"recovery_key":"` + good + `"}` + "\n200", "OK 1"},
		{"refused", `{"error":"that registration token is not valid"}` + "\n403", "FAIL 1"},
		{"no key", `{"error":"that order has no recovery key"}` + "\n404", "FAIL 1"},
		{"registered", `{"error":"that server has already registered"}` + "\n409", "FAIL 1"},
		{"busy", `{"error":"too many requests"}` + "\n429", "FAIL 5"},
		{"no answer", "\n000", "FAIL 5"},
		{"junk key", `{"recovery_key":"hyrk_short"}` + "\n200", "FAIL 1"},
	} {
		script := fn + `
TOKEN=t
sleep() { :; }
fail() { echo "FAIL $tries"; exit 1; }
ask() { cat >/dev/null; printf '%s' "$HY_ANSWER"; }
` + block + `[ "$RKEY" = "$HY_WANT_KEY" ] && echo "OK $tries"
`
		cmd := exec.Command(sh, "-c", script)
		cmd.Env = append(os.Environ(), "HY_ANSWER="+c.answer, "HY_WANT_KEY="+good)
		out, _ := cmd.Output()
		if got := strings.TrimSpace(string(out)); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
