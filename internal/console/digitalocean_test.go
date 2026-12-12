package console

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testDOToken = "dop_v1_generated_test_token_0123456789abcdef"

// doServer is an httptest TLS stand-in for the DigitalOcean API.
type doServer struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []*http.Request
	body []map[string]any
	h    http.HandlerFunc
}

func newDOServer(t *testing.T, h http.HandlerFunc) (*doServer, *doAPI) {
	d := &doServer{h: h}
	d.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		d.mu.Lock()
		d.reqs = append(d.reqs, r)
		d.body = append(d.body, b)
		d.mu.Unlock()
		d.h(w, r)
	}))
	t.Cleanup(d.srv.Close)
	return d, newDOAPI(d.srv.URL, testDOToken, d.srv.Client())
}

func TestDOClientCreatesReadsAndDeletes(t *testing.T) {
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testDOToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/v2/droplets":
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"droplet":{"id":4242,"status":"new"}}`))
		case r.Method == "GET" && r.URL.Path == "/v2/droplets/4242":
			w.Write([]byte(`{"droplet":{"id":4242,"status":"active","tags":["hatchyard-order-x"],"networks":{"v4":[
				{"ip_address":"10.10.0.5","type":"private"},{"ip_address":"203.0.113.10","type":"public"}]}}}`))
		case r.Method == "DELETE" && r.URL.Path == "/v2/droplets":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"id":"not_found","message":"The resource you were accessing could not be found."}`))
		}
	})
	ctx := context.Background()
	id, err := c.CreateDroplet(ctx, DropletRequest{Name: "hatchyard-0123", Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64",
		UserData: "#!/bin/sh\n", Tags: []string{"hatchyard-order-x"}})
	if err != nil || id != 4242 {
		t.Fatalf("create: %d %v", id, err)
	}
	b := d.body[0]
	if b["region"] != "nyc3" || b["size"] != "s-2vcpu-8gb" || b["image"] != "ubuntu-24-04-x64" || b["user_data"] != "#!/bin/sh\n" {
		t.Fatalf("create body: %v", b)
	}
	if tags, _ := b["tags"].([]any); len(tags) != 1 || tags[0] != "hatchyard-order-x" {
		t.Fatalf("create tags: %v", b["tags"])
	}
	drop, err := c.Droplet(ctx, 4242)
	if err != nil || drop.PublicIPv4 != "203.0.113.10" || !drop.HasTag("hatchyard-order-x") {
		t.Fatalf("read: %+v %v", drop, err)
	}
	if err := c.DeleteDropletsByTag(ctx, "hatchyard-order-x"); err != nil {
		t.Fatal(err)
	}
	if q := d.reqs[2].URL.Query().Get("tag_name"); q != "hatchyard-order-x" {
		t.Fatalf("delete by tag: %q", q)
	}
	if _, err := c.Droplet(ctx, 7); !errors.Is(err, errDropletGone) {
		t.Fatalf("missing droplet: %v", err)
	}
}

func TestDOClientNeverDeletesWithoutAnOrderTag(t *testing.T) {
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, tag := range []string{"", "production", "hatchyard-orde"} {
		if err := c.DeleteDropletsByTag(context.Background(), tag); err == nil {
			t.Errorf("deleted by tag %q", tag)
		}
	}
	if len(d.reqs) != 0 {
		t.Fatal("a delete reached DigitalOcean")
	}
}

func TestDOClientKeepsTheTokenOutOfErrors(t *testing.T) {
	_, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		w.Write([]byte(`{"id":"unprocessable_entity","message":"bad token ` + testDOToken + ` here"}`))
	})
	_, err := c.CreateDroplet(context.Background(), DropletRequest{Tags: []string{"hatchyard-order-x"}})
	if err == nil || strings.Contains(err.Error(), testDOToken) || !strings.Contains(err.Error(), "422") {
		t.Fatalf("error: %v", err)
	}
}

func TestDOClientRefusesPlainHTTPAndRedirects(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the client sent a request over plain http")
	}))
	defer plain.Close()
	c := newDOAPI(plain.URL, testDOToken, nil)
	if _, err := c.Droplet(context.Background(), 1); err == nil {
		t.Fatal("plain http was used")
	}

	var other *doServer
	other, _ = newDOServer(t, func(w http.ResponseWriter, r *http.Request) {})
	_, c = newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.srv.URL+"/v2/droplets/1", http.StatusFound)
	})
	if _, err := c.Droplet(context.Background(), 1); err == nil || strings.Contains(err.Error(), testDOToken) {
		t.Fatalf("redirect: %v", err)
	}
	if len(other.reqs) != 0 {
		t.Fatal("the client followed a redirect")
	}
	if c.http.Timeout != doTimeout {
		t.Fatalf("timeout %v", c.http.Timeout)
	}
}

func TestLoadDOToken(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "token")
	os.WriteFile(good, []byte(testDOToken+"\n"), 0o600)
	if tok, err := LoadDOToken(good); err != nil || tok != testDOToken {
		t.Fatalf("good file: %v", err)
	}
	for name, content := range map[string]string{"empty": "\n", "two": "a b\n"} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(content), 0o600)
		if _, err := LoadDOToken(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	bad := filepath.Join(dir, "bad")
	os.WriteFile(bad, []byte("x y "+testDOToken), 0o600)
	if _, err := LoadDOToken(bad); err == nil || strings.Contains(err.Error(), testDOToken) {
		t.Fatalf("bad file error: %v", err)
	}
	if _, err := LoadDOToken(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestNewRefusesABadProvisionConfig(t *testing.T) {
	e := newEnv(t, "")
	for _, p := range []*ProvisionConfig{
		{Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64"},
		{DO: newFakeDO(), Region: "NYC 3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64"},
		{DO: newFakeDO(), Region: "nyc3", Size: "", Image: "ubuntu-24-04-x64"},
		{DO: newFakeDO(), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", MaxServers: -1},
	} {
		if _, err := New(Config{Store: e.store, Sealer: e.srv.sealer, PublicURL: testPublicURL, Provision: p}); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
	// Zero limits mean the defaults, and the start log says which release
	// ordered servers get.
	srv, err := New(Config{Store: e.store, Sealer: e.srv.sealer, PublicURL: testPublicURL, Log: e.log,
		Provision: &ProvisionConfig{DO: newFakeDO(), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", Version: "dev"}})
	if err != nil {
		t.Fatal(err)
	}
	if p := srv.provision; p.MaxServers != defaultMaxServers || p.MaxOrdersPerHour != defaultMaxOrdersPerHour || p.FailedRetention != defaultFailedRetention {
		t.Fatalf("defaults: %+v", p)
	}
	if !strings.Contains(e.log.String(), "ordered servers install the latest hatchyard release") {
		t.Fatalf("start log: %s", e.log.String())
	}
}

func TestDOClientListsOnlyOrderDropletsAcrossPages(t *testing.T) {
	_, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/droplets" || r.URL.Query().Get("per_page") != "200" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var ds []map[string]any
		switch r.URL.Query().Get("page") {
		case "1":
			for i := 0; i < doPageSize; i++ {
				tags := []string{"production"}
				if i == 7 {
					tags = []string{"web", "hatchyard-order-aaaa"}
				}
				ds = append(ds, map[string]any{"id": i + 1, "tags": tags})
			}
		case "2":
			ds = append(ds, map[string]any{"id": 999, "tags": []string{"hatchyard-order-bbbb"}})
		}
		json.NewEncoder(w).Encode(map[string]any{"droplets": ds})
	})
	got, err := c.OrderDroplets(context.Background())
	if err != nil || len(got) != 2 || got[0].ID != 8 || got[1].ID != 999 {
		t.Fatalf("listing: %+v %v", got, err)
	}
}

func TestDOClientListsDropletsByTagInOneRequest(t *testing.T) {
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v2/droplets" || r.URL.Query().Get("tag_name") != "hatchyard-order-aaaa" || r.URL.Query().Get("page") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Write([]byte(`{"droplets":[{"id":12,"tags":["hatchyard-order-aaaa"]},{"id":13,"tags":["other"]}]}`))
	})
	got, err := c.DropletsByTag(context.Background(), "hatchyard-order-aaaa")
	if err != nil || len(got) != 1 || got[0].ID != 12 {
		t.Fatalf("by tag: %+v %v", got, err)
	}
	if len(d.reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(d.reqs))
	}
	if _, err := c.DropletsByTag(context.Background(), "production"); err == nil || len(d.reqs) != 1 {
		t.Fatal("a tag that is not an order's was looked up")
	}
	// A refused create is told apart from one whose outcome is unknown.
	_, c2 := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		w.Write([]byte(`{"id":"unprocessable_entity","message":"region unavailable"}`))
	})
	if _, err := c2.CreateDroplet(context.Background(), DropletRequest{Name: "x"}); err == nil || !createRefused(err) {
		t.Fatalf("a 422 create: %v", err)
	}
	_, c3 := newDOServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	if _, err := c3.CreateDroplet(context.Background(), DropletRequest{Name: "x"}); err == nil || createRefused(err) {
		t.Fatalf("a 502 create: %v", err)
	}
}

// The real client never asks for a filesystem: the disk stays blank.
func TestDOClientCreatesABlankVolume(t *testing.T) {
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v2/volumes":
			w.Write([]byte(`{"volumes":[{"id":"6e1b2c3d-0000-4000-8000-000000000001","name":"hatchyard-data-ab","size_gigabytes":20,
				"droplet_ids":[42],"region":{"slug":"nyc3"}},{"id":"6e1b2c3d-0000-4000-8000-000000000002","name":"hatchyard-data-abc","region":{"slug":"nyc3"}}]}`))
		case r.Method == "POST" && r.URL.Path == "/v2/volumes":
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"volume":{"id":"6e1b2c3d-0000-4000-8000-000000000003","name":"hatchyard-data-ab","size_gigabytes":50,"region":{"slug":"nyc3"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()
	vs, err := c.VolumesByName(ctx, "hatchyard-data-ab", "nyc3")
	if err != nil || len(vs) != 1 || vs[0].SizeGB != 20 || vs[0].Region != "nyc3" || !slices.Equal(vs[0].DropletIDs, []int64{42}) {
		t.Fatalf("lookup: %+v %v", vs, err)
	}
	if q := d.reqs[0].URL.Query(); q.Get("name") != "hatchyard-data-ab" || q.Get("region") != "nyc3" {
		t.Fatalf("lookup query: %v", q)
	}
	v, err := c.CreateVolume(ctx, VolumeRequest{Name: "hatchyard-data-ab", Region: "nyc3", SizeGB: 50, Tags: []string{"hatchyard-order-ab"}})
	if err != nil || v.ID != "6e1b2c3d-0000-4000-8000-000000000003" {
		t.Fatalf("create: %+v %v", v, err)
	}
	b := d.body[1]
	if _, ok := b["filesystem_type"]; ok {
		t.Fatal("the volume asks for a filesystem")
	}
	if b["name"] != "hatchyard-data-ab" || b["region"] != "nyc3" || b["size_gigabytes"] != float64(50) {
		t.Fatalf("create body: %v", b)
	}
	// Nothing reaches DigitalOcean for a volume that is not a data disk.
	n := len(d.reqs)
	if _, err := c.VolumesByName(ctx, "production-db", ""); err == nil {
		t.Error("the client looked up a volume that is not a data disk")
	}
	if _, err := c.CreateVolume(ctx, VolumeRequest{Name: "production-db"}); err == nil {
		t.Error("the client created a volume that is not a data disk")
	}
	if len(d.reqs) != n {
		t.Fatal("a request for another volume reached DigitalOcean")
	}
}

// The volume access check lists one volume, then asks for an empty volume
// action (block_storage_action:create). 401 and 403 on either are no
// access; another 4xx on the action means the scope is there; another
// failure is unknown.
func TestDOClientChecksVolumeAccess(t *testing.T) {
	for _, c := range []struct {
		list, action int
		want         diskAccess
		reqs         int
	}{
		{http.StatusOK, http.StatusUnprocessableEntity, diskAccessYes, 2},
		{http.StatusOK, http.StatusBadRequest, diskAccessYes, 2},
		{http.StatusOK, http.StatusForbidden, diskAccessNo, 2},
		{http.StatusOK, http.StatusUnauthorized, diskAccessNo, 2},
		{http.StatusOK, http.StatusTooManyRequests, diskAccessUnknown, 2},
		{http.StatusOK, http.StatusBadGateway, diskAccessUnknown, 2},
		{http.StatusForbidden, 0, diskAccessNo, 1},
		{http.StatusUnauthorized, 0, diskAccessNo, 1},
		{http.StatusBadGateway, 0, diskAccessUnknown, 1},
	} {
		d, cl := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" {
				w.WriteHeader(c.action)
				w.Write([]byte(`{"id":"unprocessable_entity","message":"missing type"}`))
				return
			}
			w.WriteHeader(c.list)
			w.Write([]byte(`{"volumes":[]}`))
		})
		err := cl.CheckVolumeAccess(context.Background())
		if got := diskAccessOf(err); got != c.want {
			t.Errorf("list %d action %d: access %d (%v)", c.list, c.action, got, err)
		}
		if len(d.reqs) != c.reqs {
			t.Fatalf("list %d action %d: %d requests, want %d", c.list, c.action, len(d.reqs), c.reqs)
		}
		if r := d.reqs[0]; r.Method != "GET" || r.URL.Path != "/v2/volumes" || r.URL.Query().Get("per_page") != "1" {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
		if c.reqs == 2 {
			if r := d.reqs[1]; r.Method != "POST" || r.URL.Path != "/v2/volumes/actions" {
				t.Errorf("request %s %s", r.Method, r.URL)
			}
		}
	}
}

// The bandwidth read asks for the droplet's public interface in one
// direction over the window, and averages every value it gets back.
func TestDropletBandwidthParses(t *testing.T) {
	start, end := time.Unix(1700000000, 0), time.Unix(1700000300, 0)
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"direction":"inbound"},"values":[[1700000000,"1.5"],[1700000060,"2.5"],[1700000120,"5"]]}]}}`))
	})
	got, err := c.DropletBandwidth(context.Background(), 4242, "inbound", start, end)
	if err != nil {
		t.Fatal(err)
	}
	if got != 3 {
		t.Fatalf("average %v, want 3", got)
	}
	r := d.reqs[0]
	q := r.URL.Query()
	if r.Method != "GET" || r.URL.Path != "/v2/monitoring/metrics/droplet/bandwidth" || q.Get("host_id") != "4242" || q.Get("interface") != "public" ||
		q.Get("direction") != "inbound" || q.Get("start") != "1700000000" || q.Get("end") != "1700000300" {
		t.Fatalf("request %s %s", r.Method, r.URL)
	}
	if r.Header.Get("Authorization") != "Bearer "+testDOToken {
		t.Fatal("no token sent")
	}
	// Only inbound and outbound are asked.
	n := len(d.reqs)
	if _, err := c.DropletBandwidth(context.Background(), 4242, "sideways", start, end); err == nil || len(d.reqs) != n {
		t.Fatal("a direction that is not inbound or outbound was sent")
	}
}

// A key without monitoring scope is "no access", as for volumes; an answer
// with no numbers is an error, not zero traffic.
func TestDropletBandwidthErrors(t *testing.T) {
	_, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"id":"forbidden","message":"You do not have access for the attempted action."}`))
	})
	_, err := c.DropletBandwidth(context.Background(), 4242, "outbound", time.Unix(0, 0), time.Unix(300, 0))
	if diskAccessOf(err) != diskAccessNo {
		t.Fatalf("403: %v", err)
	}
	_, c = newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"result":[]}}`))
	})
	if _, err := c.DropletBandwidth(context.Background(), 4242, "outbound", time.Unix(0, 0), time.Unix(300, 0)); err == nil {
		t.Fatal("an empty answer gave a number")
	}
}

// Several series (public interfaces) are each averaged and then added up;
// a 429 carries DigitalOcean's ratelimit-reset time.
func TestDropletBandwidthSeriesAndRateLimit(t *testing.T) {
	_, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"result":[{"values":[[1,"1"],[2,"3"]]},{"values":[[1,"2"]]}]}}`))
	})
	got, err := c.DropletBandwidth(context.Background(), 4242, "inbound", time.Unix(0, 0), time.Unix(300, 0))
	if err != nil || got != 4 {
		t.Fatalf("two series: %v %v, want 4", got, err)
	}
	_, c = newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ratelimit-reset", "1700000420")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"id":"too_many_requests","message":"API rate limit exceeded"}`))
	})
	_, err = c.DropletBandwidth(context.Background(), 4242, "inbound", time.Unix(0, 0), time.Unix(300, 0))
	var de *doError
	if !errors.As(err, &de) || de.status != http.StatusTooManyRequests || !de.reset.Equal(time.Unix(1700000420, 0)) {
		t.Fatalf("429: %v", err)
	}
}

// Every answer's ratelimit-remaining and ratelimit-reset are remembered,
// whatever the call; an answer without them leaves the last ones.
func TestDropletBandwidthNotesRateLimit(t *testing.T) {
	var header atomic.Bool
	header.Store(true)
	_, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		if header.Load() {
			w.Header().Set("ratelimit-remaining", "987")
			w.Header().Set("ratelimit-reset", "1700000420")
		}
		w.Write([]byte(`{"status":"success","data":{"result":[{"values":[[1,"1"]]}]}}`))
	})
	if _, ok := c.RateLimit(); ok {
		t.Fatal("a rate limit before any answer")
	}
	if _, err := c.DropletBandwidth(context.Background(), 4242, "inbound", time.Unix(0, 0), time.Unix(300, 0)); err != nil {
		t.Fatal(err)
	}
	rl, ok := c.RateLimit()
	if !ok || rl.Remaining != 987 || !rl.Reset.Equal(time.Unix(1700000420, 0)) || rl.Seen.IsZero() {
		t.Fatalf("rate limit %+v %v", rl, ok)
	}
	header.Store(false)
	if _, err := c.DropletBandwidth(context.Background(), 4242, "inbound", time.Unix(0, 0), time.Unix(300, 0)); err != nil {
		t.Fatal(err)
	}
	if rl2, ok := c.RateLimit(); !ok || rl2 != rl {
		t.Fatalf("an answer without the headers changed it: %+v", rl2)
	}
}

// Of two answers with the same reset time, the lower count stands, so an
// answer that arrives late cannot raise it; a new reset time replaces it.
func TestDORateLimitKeepsLowerForSameReset(t *testing.T) {
	c := newDOAPI("https://api.example.test", testDOToken, nil)
	h := func(remaining, reset string) http.Header {
		return http.Header{"Ratelimit-Remaining": {remaining}, "Ratelimit-Reset": {reset}}
	}
	c.noteRateLimit(h("900", "1700000420"))
	c.noteRateLimit(h("950", "1700000420"))
	if rl, _ := c.RateLimit(); rl.Remaining != 900 {
		t.Fatalf("an older, higher answer overwrote: %d", rl.Remaining)
	}
	c.noteRateLimit(h("890", "1700000420"))
	if rl, _ := c.RateLimit(); rl.Remaining != 890 {
		t.Fatalf("a lower answer was not kept: %d", rl.Remaining)
	}
	c.noteRateLimit(h("1200", "1700000480"))
	if rl, _ := c.RateLimit(); rl.Remaining != 1200 || !rl.Reset.Equal(time.Unix(1700000480, 0)) {
		t.Fatalf("a new reset time was not taken: %+v", rl)
	}
}
