package client_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// SetAppAllow patches the app with allow_mode and allow_from (never null)
// and reads the app and the note back.
func TestClientSetAppAllow(t *testing.T) {
	var sent map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PATCH" || r.URL.Path != "/api/apps/"+logsAppID {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + logsAppID + `","name":"soap","allow_mode":"networks","allow_from":[{"cidr":"203.0.113.0/24","label":"Head office"}],"applies":"now","note":"Saved. It applies in about a minute, once the app is deployed again."}`))
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	res, err := c.SetAppAllow(context.Background(), logsAppID, gateway.AllowNetworks, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(sent["allow_mode"]) != `"networks"` || string(sent["allow_from"]) != `[]` {
		t.Fatalf("sent %s %s", sent["allow_mode"], sent["allow_from"])
	}
	a, note := res.App, res.Note
	if res.Applies != gateway.AllowAppliesNow {
		t.Errorf("applies %q", res.Applies)
	}
	if a.Name != "soap" || a.AllowMode != gateway.AllowNetworks || !slices.Equal(a.AllowFrom, []gateway.AllowEntry{{CIDR: "203.0.113.0/24", Label: "Head office"}}) || note == "" {
		t.Fatalf("read back %+v %q", a, note)
	}
}
