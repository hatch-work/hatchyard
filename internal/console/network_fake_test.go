package console

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// fakeNetRoutes is the fake gateway's private network (/api/network...),
// under the gateway's mu, keeping the agreed contract (design §11): off by
// default, the join and the VPN setup answered once, the setup's owner
// from the call's acting member, never from a field.
type fakeNetRoutes struct {
	// none leaves the routes out, as a gateway older than them.
	none bool
	n    client.Network
	// calls are every call as "METHOD path?query body".
	calls []string
	// refuse, when set, refuses every change with 403 and this sentence.
	refuse string
	// seq numbers new devices.
	seq int
	// readFail, when set, answers GET /api/network with this status.
	readFail int
	// onCreate, when set, runs after a connector or a VPN device is made.
	onCreate func(n *fakeNetRoutes)
	// createFail, when set, answers a connector or VPN create with this
	// status, as a server that failed partway.
	createFail int
	// refuseMemberDrop refuses DELETE /api/network/people?member= with 403.
	refuseMemberDrop bool
	// noTunnel answers tunnel_ready false: a server whose release has the
	// network but was not set up for it yet. Every other read says true.
	noTunnel bool
}

// netCalls is a copy of the network calls the fake got.
func (g *fakeGateway) netCalls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.net.calls)
}

// setNet sets what GET /api/network answers.
func (g *fakeGateway) setNet(n client.Network) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.net.n = n
}

// netNow is a copy of the fake's network.
func (g *fakeGateway) netNow() client.Network {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := g.net.n
	n.Connectors, n.People, n.OfficeTargets = slices.Clone(n.Connectors), slices.Clone(n.People), slices.Clone(n.OfficeTargets)
	return n
}

// fakeVPNConfig is the setup file the fake answers, with its key.
const fakeVPNConfig = "[Interface]\nPrivateKey = FAKE-PRIVATE-KEY-0123456789abcdefghijklmnopq=\nAddress = 100.96.0.2/32\n\n[Peer]\nEndpoint = connect.team.example.com:51830\n"

// fakeJoinCode is the join code the fake answers.
const fakeJoinCode = "JOIN-FAKE-SECRET-CODE"

func (g *fakeGateway) netRoutes(mux *http.ServeMux, authed func(http.HandlerFunc) http.HandlerFunc) {
	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	// route records the call and, for a change, answers a refusal.
	route := func(pattern string, change bool, h func(w http.ResponseWriter, r *http.Request, body []byte)) {
		mux.HandleFunc(pattern, authed(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.net.none {
				http.NotFound(w, r)
				return
			}
			g.net.calls = append(g.net.calls, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+strings.TrimSpace(string(body))))
			if change && g.net.refuse != "" {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": g.net.refuse})
				return
			}
			h(w, r, body)
		}))
	}
	name := func(body []byte) string {
		var in struct {
			Name string `json:"name"`
		}
		json.Unmarshal(body, &in)
		return in.Name
	}
	created := func() {
		if g.net.onCreate != nil {
			g.net.onCreate(&g.net)
		}
	}
	route("GET /api/network", false, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if g.net.readFail != 0 {
			writeJSON(w, g.net.readFail, map[string]string{"error": "The network could not be read."})
			return
		}
		n := g.net.n
		n.TunnelReady = !g.net.noTunnel
		if n.Connectors == nil {
			n.Connectors = []client.Device{}
		}
		if n.People == nil {
			n.People = []client.Device{}
		}
		if n.OfficeTargets == nil {
			n.OfficeTargets = []client.OfficeTarget{}
		}
		writeJSON(w, http.StatusOK, n)
	})
	route("PUT /api/network", true, func(w http.ResponseWriter, r *http.Request, body []byte) {
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		if json.Unmarshal(body, &in) != nil || in.Enabled == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Send enabled true or false."})
			return
		}
		g.net.n.Enabled = *in.Enabled
		w.WriteHeader(http.StatusNoContent)
	})
	route("POST /api/network/connectors", true, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if g.net.createFail != 0 {
			writeJSON(w, g.net.createFail, map[string]string{"error": "Something went wrong."})
			return
		}
		g.net.seq++
		id := "conn" + strconv.Itoa(g.net.seq)
		g.net.n.Connectors = append(g.net.n.Connectors, client.Device{ID: id, Name: name(body), Kind: client.DeviceConnector, CreatedAt: time.Now()})
		created()
		writeJSON(w, http.StatusCreated, client.ConnectorJoin{ID: id, JoinCode: fakeJoinCode, ExpiresAt: time.Now().Add(time.Hour),
			DockerRun: "docker run -d --network host -e HATCHYARD_JOIN=" + fakeJoinCode + " ghcr.io/example/connector"})
	})
	route("DELETE /api/network/connectors/{id}", true, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		before := len(g.net.n.Connectors)
		g.net.n.Connectors = slices.DeleteFunc(g.net.n.Connectors, func(d client.Device) bool { return d.ID == r.PathValue("id") })
		if len(g.net.n.Connectors) == before {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "There is no such connector."})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	route("POST /api/network/people", true, func(w http.ResponseWriter, r *http.Request, body []byte) {
		var in map[string]any
		json.Unmarshal(body, &in)
		if g.net.createFail != 0 {
			writeJSON(w, g.net.createFail, map[string]string{"error": "Something went wrong."})
			return
		}
		if _, ok := in["member"]; ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "The member comes from acting, never a field."})
			return
		}
		who := actingOfCall(r)
		if who == nil || who.Member == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "A VPN device is made for the member the call acts for."})
			return
		}
		g.net.seq++
		id := "vpn" + strconv.Itoa(g.net.seq)
		g.net.n.People = append(g.net.n.People, client.Device{ID: id, Name: name(body), Kind: client.DevicePerson, Member: who.Member, CreatedAt: time.Now()})
		created()
		writeJSON(w, http.StatusCreated, client.VPNSetup{ID: id, Config: fakeVPNConfig})
	})
	route("DELETE /api/network/people/{id}", true, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		before := len(g.net.n.People)
		g.net.n.People = slices.DeleteFunc(g.net.n.People, func(d client.Device) bool { return d.ID == r.PathValue("id") })
		if len(g.net.n.People) == before {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "There is no such VPN device."})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	route("DELETE /api/network/people", true, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		member := r.URL.Query().Get("member")
		if g.net.refuseMemberDrop {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Not allowed."})
			return
		}
		if member == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Say whose devices."})
			return
		}
		g.net.n.People = slices.DeleteFunc(g.net.n.People, func(d client.Device) bool { return d.Member == member })
		w.WriteHeader(http.StatusNoContent)
	})
	route("PUT /api/network/office-targets/{connector}/{target}", true, func(w http.ResponseWriter, r *http.Request, body []byte) {
		for i, t := range g.net.n.OfficeTargets {
			if t.Connector == r.PathValue("connector") && t.Target == r.PathValue("target") {
				g.net.n.OfficeTargets[i].Name = name(body)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "There is no such office system."})
	})
}
