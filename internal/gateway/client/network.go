package client

// The private network (design: 2026-12-14 private network connector, §11):
// a team's connectors in its offices and its people's VPN devices, which
// reach the team's private apps, and the office systems those apps may
// reach through a connector. The routes take the operator key; observers
// may only read. Everything here applies at once; only an app's
// allow_mode (SetAppAllow with AllowTunnel) is a change-queue item.
//
// Every change goes through act (actingRoutes): a member's as that member
// (a VPN device is made for acting.member, never a member field), the
// console's own work as the operator (WithOperator).

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// AllowTunnel is the allow_mode of an app reached only through the team's
// private network (model.AllowTunnel): set it
// with SetAppAllow. Moving to it tightens; moving away from it loosens.
const AllowTunnel = model.AllowTunnel

// Device kinds.
const (
	DeviceConnector = "connector"
	DevicePerson    = "person"
)

// Transports of a connected device.
const (
	TransportFast     = "fast"
	TransportFallback = "fallback"
)

// Network is GET /api/network: whether the team's private network is on,
// its devices and the office systems its apps may reach. It carries no
// keys.
type Network struct {
	Enabled       bool           `json:"enabled"`
	Connectors    []Device       `json:"connectors"`
	People        []Device       `json:"people"`
	OfficeTargets []OfficeTarget `json:"office_targets"`
	// RangeOverlapWarning, when set, is the gateway's sentence about an
	// office network whose addresses overlap the private network's.
	RangeOverlapWarning string `json:"range_overlap_warning,omitempty"`
	// TunnelReady is whether the server's tunnel answered: false on a
	// server not yet set up for the network, or one too old to say.
	TunnelReady bool `json:"tunnel_ready"`
}

// Device is one connector or one person's VPN device.
type Device struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Kind is DeviceConnector or DevicePerson.
	Kind string `json:"kind"`
	// Member is the person's account id (the console's subject), for a
	// person's device.
	Member    string `json:"member,omitempty"`
	Connected bool   `json:"connected"`
	// Transport is TransportFast or TransportFallback while connected.
	Transport string    `json:"transport,omitempty"`
	LastSeen  time.Time `json:"last_seen,omitzero"`
	// Version is a connector's release, as it reported at join.
	Version   string    `json:"version,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	// LANAddress is a connector's address in its office, when it
	// reported one.
	LANAddress string `json:"lan_address,omitempty"`
}

// OfficeTarget is an office system a team's apps may reach through a
// connector: Target is its host:port, Name what the team calls it.
type OfficeTarget struct {
	Connector string `json:"connector"`
	Target    string `json:"target"`
	Name      string `json:"name"`
}

// ConnectorJoin is a new connector's way in: a single-use join code that
// lasts an hour, and the docker run line that uses it. It is shown once.
type ConnectorJoin struct {
	ID        string    `json:"id"`
	JoinCode  string    `json:"join_code"`
	ExpiresAt time.Time `json:"expires_at"`
	DockerRun string    `json:"docker_run"`
}

// String never shows the code, so a join printed or logged by mistake
// gives nothing away.
func (j ConnectorJoin) String() string { return "connector " + j.ID + " (join code hidden)" }

// LogValue is String for slog.
func (j ConnectorJoin) LogValue() slog.Value { return slog.StringValue(j.String()) }

// VPNSetup is a person's new VPN device: its id and its setup file, with
// the device's private key in it. The gateway makes the key, answers with
// it once and never keeps it.
type VPNSetup struct {
	ID     string `json:"id"`
	Config string `json:"config"`
}

// String never shows the setup file.
func (v VPNSetup) String() string { return "VPN device " + v.ID + " (setup hidden)" }

// LogValue is String for slog.
func (v VPNSetup) LogValue() slog.Value { return slog.StringValue(v.String()) }

// errVPNNeedsMember is AddVPN without a person to make the device for.
var errVPNNeedsMember = errors.New("client: a VPN device is made for a member: the call carries no person's acting")

// Network reads the team's private network with GET /api/network. A
// gateway older than the route answers 404 (ErrNotFound).
func (c *Client) Network(ctx context.Context) (Network, error) {
	var out Network
	err := c.do(ctx, http.MethodGet, "/api/network", nil, &out)
	return out, err
}

// SetNetwork turns the team's private network on or off with PUT
// /api/network (team admins). Off refuses every device of the team
// without revoking any.
func (c *Client) SetNetwork(ctx context.Context, enabled bool) error {
	return c.act(ctx, http.MethodPut, "/api/network", struct {
		Enabled bool `json:"enabled"`
	}{enabled}, nil)
}

// AddConnector adds a connector named name with POST
// /api/network/connectors (team admins) and returns its join.
func (c *Client) AddConnector(ctx context.Context, name string) (ConnectorJoin, error) {
	var out ConnectorJoin
	err := c.act(ctx, http.MethodPost, "/api/network/connectors", struct {
		Name string `json:"name"`
	}{name}, &out)
	return out, err
}

// RemoveConnector removes connector id with DELETE
// /api/network/connectors/{id} (team admins).
func (c *Client) RemoveConnector(ctx context.Context, id string) error {
	return c.act(ctx, http.MethodDelete, "/api/network/connectors/"+url.PathEscape(id), nil, nil)
}

// AddVPN makes a VPN device named name for the member the call is made
// for (acting), with POST /api/network/people. Its setup is answered
// once: show it, never keep it.
//
// The device is made for acting's member, so ctx must carry a person's
// Acting: it is always sent (never only on request), and without one no
// call is made.
func (c *Client) AddVPN(ctx context.Context, name string) (VPNSetup, error) {
	var out VPNSetup
	a := actingIn(ctx)
	if a == nil || a.Who.Member == "" {
		return out, errVPNNeedsMember
	}
	if a.OnRequest {
		a = &Acting{Who: a.Who}
	}
	err := c.act(WithActing(ctx, a), http.MethodPost, "/api/network/people", struct {
		Name string `json:"name"`
	}{name}, &out)
	return out, err
}

// RemoveVPN revokes VPN device id with DELETE /api/network/people/{id}:
// its owner's own, or any for a team admin.
func (c *Client) RemoveVPN(ctx context.Context, id string) error {
	return c.act(ctx, http.MethodDelete, "/api/network/people/"+url.PathEscape(id), nil, nil)
}

// RemoveMemberVPNs revokes every VPN device of member (the console's
// subject for the account) with DELETE /api/network/people?member=: the
// console's own call when a member leaves the team.
func (c *Client) RemoveMemberVPNs(ctx context.Context, member string) error {
	return c.act(ctx, http.MethodDelete, "/api/network/people?member="+url.QueryEscape(member), nil, nil)
}

// NameOfficeTarget names an office system with PUT
// /api/network/office-targets/{connector}/{target} (team admins).
func (c *Client) NameOfficeTarget(ctx context.Context, connector, target, name string) error {
	return c.act(ctx, http.MethodPut, "/api/network/office-targets/"+url.PathEscape(connector)+"/"+url.PathEscape(target), struct {
		Name string `json:"name"`
	}{name}, nil)
}
