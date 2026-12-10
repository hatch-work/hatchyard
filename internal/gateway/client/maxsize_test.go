package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// QueueMaxSize and QueuePolicy send a {kind: policy} request with only the
// settings given.
func TestClientQueuePolicy(t *testing.T) {
	var got []gateway.InstallInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in gateway.InstallInput
		if r.Method != "POST" || r.URL.Path != "/api/installs" || json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		got = append(got, in)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(gateway.InstallRequest{ID: "r1", Kind: "policy", Set: in.Set})
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	if _, err := c.QueueMaxSize(context.Background(), "small", "console:billing"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.QueuePolicy(context.Background(), 7, "medium", "console:billing"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Kind != "policy" || got[0].Action != gateway.PolicyAction || len(got[0].Set) != 1 || got[0].Set[gateway.PolicyMaxSize] != "small" ||
		got[0].RequestedBy != "console:billing" || len(got[1].Set) != 2 || got[1].Set[gateway.PolicyRetainDays] != "7" || got[1].Set[gateway.PolicyMaxSize] != "medium" {
		t.Fatalf("sent %+v", got)
	}
}

// MaxSize reads max_size from GET /api/install; a gateway that does not
// send one allows every size.
func TestClientMaxSize(t *testing.T) {
	answer := `{"id":"abc","max_size":"small"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/install" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, answer)
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	if got, err := c.MaxSize(context.Background()); err != nil || got != "small" {
		t.Fatalf("%q, %v", got, err)
	}
	answer = `{"id":"abc"}`
	if got, err := c.MaxSize(context.Background()); err != nil || got != "large" {
		t.Fatalf("older gateway: %q, %v", got, err)
	}
}

// A size refusal keeps its reason.
func TestClientSizeRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"error":"This server allows apps up to size small. A bigger size needs a server that allows it.","reason":"size_not_allowed"}`)
	}))
	t.Cleanup(srv.Close)
	_, err := client.New(srv.URL, "op").CreateApp(context.Background(), gateway.AppInput{Name: "x", Recipe: "y", Size: "large"})
	if client.Reason(err) != gateway.ReasonSizeNotAllowed || !errors.Is(err, client.ErrConflict) ||
		client.RefusalText(err) != "This server allows apps up to size small. A bigger size needs a server that allows it." {
		t.Fatalf("%v", err)
	}
}

// AppResources reads an app's resources; used may be null.
func TestClientAppResources(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/apps/"+logsAppID+"/resources" || r.Header.Get("Authorization") != "Bearer op" {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"app":"`+logsAppID+`","name":"blog","size":"small","limit":{"cpu_millicores":500,"memory_bytes":536870912},"reserved":{"cpu_millicores":50,"memory_bytes":268435456},"used":null}`)
	}))
	t.Cleanup(srv.Close)
	got, err := client.New(srv.URL, "op").AppResources(context.Background(), logsAppID)
	if err != nil || got.Size != "small" || got.Limit == nil || got.Limit.CPUMillicores != 500 || got.Reserved.MemoryBytes != 256<<20 || got.Used != nil {
		t.Fatalf("%+v, %v", got, err)
	}
}

// QueueVisibleDays and QueuePolicySettings send only the settings given;
// Install reads the days kept and shown.
func TestClientQueueVisibleDays(t *testing.T) {
	var got []gateway.InstallInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/api/install" {
			fmt.Fprint(w, `{"id":"abc","max_size":"medium","retain_days":90,"visible_days":7}`)
			return
		}
		var in gateway.InstallInput
		if r.Method != "POST" || r.URL.Path != "/api/installs" || json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		got = append(got, in)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(gateway.InstallRequest{ID: "r1", Kind: "policy", Set: in.Set})
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	ctx := context.Background()
	if _, err := c.QueueVisibleDays(ctx, 7, "console:billing"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.QueuePolicySettings(ctx, client.PolicySettings{RetainDays: 90, VisibleDays: 90, MaxSize: "large"}, "console:billing"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(got[0].Set) != 1 || got[0].Set[gateway.PolicyVisibleDays] != "7" ||
		len(got[1].Set) != 3 || got[1].Set[gateway.PolicyRetainDays] != "90" || got[1].Set[gateway.PolicyVisibleDays] != "90" || got[1].Set[gateway.PolicyMaxSize] != "large" {
		t.Fatalf("sent %+v", got)
	}
	info, err := c.Install(ctx)
	if err != nil || info.ID != "abc" || info.RetainDays != 90 || info.VisibleDays != 7 || info.MaxSize != "medium" {
		t.Fatalf("%+v, %v", info, err)
	}
}
