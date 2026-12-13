package gateway

// The door client: the console's OAuth client for this server's front
// door (door.go). The console creates it when it registers the server and
// pushes it with PUT /api/admin/door-client (operator key only), next to
// the trusted issuer, and again on the same 10-minute re-check. GET reads
// it without its secret; DELETE clears it, and then no app can be private:
// a private app's visitors are refused until it is set again.
//
// The secret is sealed with the gateway's master key before it is saved,
// and is never written to an answer, a log or the app history. A new
// secret (the console rotates it with the install key) keeps every
// session; a new issuer or team ends them all.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DoorClientInput is what PUT /api/admin/door-client takes.
type DoorClientInput struct {
	// ClientID is the client's id at the console: gw-<install id>.
	ClientID string `json:"client_id"`
	// ClientSecret is its secret, sent with HTTP Basic to the console's
	// token endpoint. Write-only.
	ClientSecret string `json:"client_secret"`
	// Issuer is the console's issuer: its https address, with no trailing
	// slash. The door finds the console's endpoints under it.
	Issuer string `json:"issuer"`
	// TeamID is the team this server belongs to: only its members pass.
	TeamID string `json:"team_id"`
	// InstallID is the console's id for this server (its install row),
	// sent back on the console calls the door makes.
	InstallID int64 `json:"install_id"`
}

// DoorClientView is GET /api/admin/door-client: the client without its
// secret. Set is false when none is set; then the other fields are empty.
type DoorClientView struct {
	Set       bool      `json:"set"`
	ClientID  string    `json:"client_id,omitempty"`
	Issuer    string    `json:"issuer,omitempty"`
	TeamID    string    `json:"team_id,omitempty"`
	InstallID int64     `json:"install_id,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// doorClientStored is the client as saved: the secret sealed.
type doorClientStored struct {
	ClientID  string    `json:"client_id"`
	Secret    []byte    `json:"secret_sealed"`
	Issuer    string    `json:"issuer"`
	TeamID    string    `json:"team_id"`
	InstallID int64     `json:"install_id"`
	UpdatedAt time.Time `json:"updated_at"`
}

// doorClient is the client in force, secret open, in memory only.
type doorClient struct {
	ClientID, Secret, Issuer, TeamID string
	InstallID                        int64
	UpdatedAt                        time.Time
}

// The console's endpoints, under its issuer (oidc.DiscoveryDoc).
func (c *doorClient) authorizeURL() string { return c.Issuer + "/oauth/authorize" }
func (c *doorClient) tokenURL() string     { return c.Issuer + "/api/oauth/token" }
func (c *doorClient) jwksURL() string      { return c.Issuer + "/api/oauth/jwks" }
func (c *doorClient) revokeURL() string    { return c.Issuer + "/api/oauth/revoke" }
func (c *doorClient) membersURL() string {
	return c.Issuer + "/api/door/members?install=" + strconv.FormatInt(c.InstallID, 10)
}
func (c *doorClient) hostsURL() string {
	return c.Issuer + "/api/door/hosts?install=" + strconv.FormatInt(c.InstallID, 10)
}

// doorSealPurpose names the sealed client secret.
const doorSealPurpose = "door-client"

var (
	doorClientIDRe = regexp.MustCompile(`^gw-[1-9][0-9]{0,18}$`)
	doorTeamRe     = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
)

// checkDoorClient checks a client the console sends.
func checkDoorClient(in DoorClientInput) error {
	if !doorClientIDRe.MatchString(in.ClientID) {
		return errors.New("client_id must be gw- and this server's id at the console, such as gw-42")
	}
	if n := len(in.ClientSecret); n < 32 || n > 512 {
		return errors.New("client_secret must be 32 to 512 characters")
	}
	u, err := url.Parse(in.Issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery ||
		strings.HasSuffix(in.Issuer, "/") || len(in.Issuer) > 512 {
		return errors.New("issuer must be the console's https address with no trailing slash, query or fragment, such as https://console.example.com")
	}
	if !doorTeamRe.MatchString(in.TeamID) {
		return errors.New("team_id must be the team's id at the console, a whole number above 0")
	}
	if in.InstallID <= 0 {
		return errors.New("install_id must be this server's id at the console, a whole number above 0")
	}
	return nil
}

// initDoorClient reads the door client saved in the store.
func (g *Gateway) initDoorClient() error {
	raw, err := g.store.DoorClient()
	if err != nil {
		return fmt.Errorf("read the door client: %w", err)
	}
	if raw == "" {
		return nil
	}
	var st doorClientStored
	if err := json.Unmarshal([]byte(raw), &st); err != nil || g.secrets == nil {
		slog.Default().Warn("door: the saved door client cannot be read; private apps refuse visitors until the console sends it again", "kind", "door")
		return nil
	}
	secret, err := g.secrets.OpenInternal(doorSealPurpose, st.ClientID, st.Secret)
	if err != nil {
		slog.Default().Warn("door: the saved door client's secret cannot be opened with this master key; private apps refuse visitors until the console sends it again", "kind", "door")
		return nil
	}
	g.door.client.Store(&doorClient{ClientID: st.ClientID, Secret: string(secret), Issuer: st.Issuer, TeamID: st.TeamID, InstallID: st.InstallID, UpdatedAt: st.UpdatedAt})
	return nil
}

// doorClientNow is the door client in force, or nil.
func (g *Gateway) doorClientNow() *doorClient { return g.door.client.Load() }

// DoorClient is the door client in force, without its secret.
func (g *Gateway) DoorClient() DoorClientView {
	c := g.doorClientNow()
	if c == nil {
		return DoorClientView{}
	}
	return DoorClientView{Set: true, ClientID: c.ClientID, Issuer: c.Issuer, TeamID: c.TeamID, InstallID: c.InstallID, UpdatedAt: c.UpdatedAt}
}

// SetDoorClient checks, seals, saves and applies a door client; nil clears
// it. A client for another console or team ends every door session.
func (g *Gateway) SetDoorClient(in *DoorClientInput) error {
	old := g.doorClientNow()
	if in == nil {
		if err := g.store.SetDoorClient(""); err != nil {
			return fmt.Errorf("the door client could not be cleared: %w", err)
		}
		g.door.client.Store(nil)
		g.endDoorSessions()
		g.kickDoor()
		return nil
	}
	if err := checkDoorClient(*in); err != nil {
		return refuse(http.StatusBadRequest, "%s", err.Error())
	}
	if g.secrets == nil {
		return refuse(http.StatusConflict, "this server keeps no secrets (it has no master key), so it cannot keep the door's sign-in secret")
	}
	if g.ipMode() {
		return refuse(http.StatusConflict, "%s", accessIPModeText)
	}
	sealed, err := g.secrets.SealInternal(doorSealPurpose, in.ClientID, []byte(in.ClientSecret))
	if err != nil {
		return fmt.Errorf("the door client's secret could not be sealed: %w", err)
	}
	now := g.now().UTC()
	b, _ := json.Marshal(doorClientStored{ClientID: in.ClientID, Secret: sealed, Issuer: in.Issuer, TeamID: in.TeamID, InstallID: in.InstallID, UpdatedAt: now})
	if err := g.store.SetDoorClient(string(b)); err != nil {
		return fmt.Errorf("the door client could not be saved: %w", err)
	}
	g.door.client.Store(&doorClient{ClientID: in.ClientID, Secret: in.ClientSecret, Issuer: in.Issuer, TeamID: in.TeamID, InstallID: in.InstallID, UpdatedAt: now})
	if old == nil || old.Issuer != in.Issuer || old.TeamID != in.TeamID || old.ClientID != in.ClientID {
		g.endDoorSessions()
		g.door.resetConsoleCaches()
		g.markPeopleDirty() // a new console takes the people list too
	}
	g.kickDoor()
	return nil
}

func (g *Gateway) apiPutDoorClient(w http.ResponseWriter, r *http.Request) {
	var in DoorClientInput
	if !readJSON(w, r, &in) {
		return
	}
	err := g.SetDoorClient(&in)
	in.ClientSecret = ""
	g.auditChange(r, "door.client.set", doorClientSummary(in), err)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g.DoorClient())
}

func (g *Gateway) apiGetDoorClient(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, g.DoorClient())
}

func (g *Gateway) apiDeleteDoorClient(w http.ResponseWriter, r *http.Request) {
	err := g.SetDoorClient(nil)
	g.auditChange(r, "door.client.clear", "", err)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// doorClientSummary is the history line of a change: never the secret.
func doorClientSummary(in DoorClientInput) string {
	b, _ := json.Marshal(map[string]any{"client_id": in.ClientID, "issuer": in.Issuer, "team_id": in.TeamID, "install_id": in.InstallID})
	return string(b)
}
