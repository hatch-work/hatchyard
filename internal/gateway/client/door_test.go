package client_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// SetDoorClient, DoorClient and ClearDoorClient on a real gateway: set,
// read back without the secret, refused when not valid, cleared.
func TestClientDoorClient(t *testing.T) {
	c, _ := harness(t)
	ctx := context.Background()
	if v, err := c.DoorClient(ctx); err != nil || v.Set {
		t.Fatalf("none: %+v %v", v, err)
	}
	in := gateway.DoorClientInput{ClientID: "gw-42", ClientSecret: strings.Repeat("x", 43), Issuer: "https://console.example.com", TeamID: "9", InstallID: 42}
	v, err := c.SetDoorClient(ctx, in)
	if err != nil || !v.Set || v.ClientID != "gw-42" || v.TeamID != "9" || v.InstallID != 42 {
		t.Fatalf("set: %+v %v", v, err)
	}
	if v, err = c.DoorClient(ctx); err != nil || !v.Set || v.Issuer != "https://console.example.com" {
		t.Fatalf("read back: %+v %v", v, err)
	}
	bad := in
	bad.Issuer = "http://console.example.com"
	if _, err := c.SetDoorClient(ctx, bad); client.StatusCode(err) != http.StatusBadRequest {
		t.Fatalf("http issuer: %v", err)
	}
	if err := c.ClearDoorClient(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := c.DoorClient(ctx); err != nil || v.Set {
		t.Fatalf("cleared: %+v %v", v, err)
	}
}

// SetAppAccess sends only what changes, and members as [] (never null)
// for everyone on the team.
func TestClientSetAppAccess(t *testing.T) {
	var sent map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = nil
		_ = json.NewDecoder(r.Body).Decode(&sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + logsAppID + `","access":"members","members":[3],"applies":"now","note":"Saved. It applies now."}`))
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	ctx := context.Background()
	members := gateway.AccessMembers
	res, err := c.SetAppAccess(ctx, logsAppID, &members, nil)
	if err != nil || string(sent["access"]) != `"members"` || sent["members"] != nil || res.App.Access != "members" || res.Applies != "now" {
		t.Fatalf("access only: %v %s %+v", err, sent, res)
	}
	var none []int64
	if _, err := c.SetAppAccess(ctx, logsAppID, nil, &none); err != nil || string(sent["members"]) != `[]` || sent["access"] != nil {
		t.Fatalf("everyone: %v %s", err, sent)
	}
	ids := []int64{3}
	if _, err := c.SetAppAccess(ctx, logsAppID, nil, &ids); err != nil || string(sent["members"]) != `[3]` {
		t.Fatalf("people: %v %s", err, sent)
	}
	listed := gateway.MemberScopeListed
	if _, err := c.SetAppMemberAccess(ctx, logsAppID, nil, &listed, &none); err != nil || string(sent["member_scope"]) != `"listed"` || string(sent["members"]) != `[]` || sent["access"] != nil {
		t.Fatalf("listed, nobody: %v %s", err, sent)
	}
}

// AddAppMembers and RemoveAppMembers send only their change.
func TestClientEditAppMembers(t *testing.T) {
	var sent map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = nil
		_ = json.NewDecoder(r.Body).Decode(&sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + logsAppID + `","access":"members","member_scope":"listed","members":[3]}`))
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	ctx := context.Background()
	if _, err := c.AddAppMembers(ctx, logsAppID, []int64{3}); err != nil || len(sent) != 1 || string(sent["members_add"]) != `[3]` {
		t.Fatalf("add: %v %s", err, sent)
	}
	if res, err := c.RemoveAppMembers(ctx, logsAppID, []int64{4}); err != nil || len(sent) != 1 || string(sent["members_remove"]) != `[4]` || res.App.MemberScope != "listed" {
		t.Fatalf("remove: %v %s", err, sent)
	}
}
