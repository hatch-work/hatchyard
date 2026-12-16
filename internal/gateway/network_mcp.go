package gateway

// NetworkBundle is the built-in bundle with which an AI reads and looks
// after the team's private network (network.go; design 2026-12-14 §3.5):
//
//   - read:  network.status (the switch, the connectors, the office
//     systems' names and the people's VPN devices; never a key or a code),
//     and network.add_connector, which only says where a person adds one;
//   - admin: read, plus network.remove_connector and
//     network.name_office_system.
//
// The console gives read to every team role and admin to team admins only
// (console/mcp_scope.go: no admin scope for anyone else). What makes or
// carries a credential stays in the console: adding a connector (its join
// code), a person's VPN setup (its private key), and turning the network
// on or off (a recent sign-in, and a warning about the apps nobody could
// reach then). Keys never pass through an AI chat.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// The network bundle's name and scopes, and so its grants network:read and
// network:admin.
const (
	NetworkBundleName = "network"
	NetworkReadScope  = "read"
	NetworkAdminScope = "admin"
)

// The network bundle's tools.
const (
	NetworkStatusTool           = "network.status"
	NetworkAddConnectorTool     = "network.add_connector"
	NetworkRemoveConnectorTool  = "network.remove_connector"
	NetworkNameOfficeSystemTool = "network.name_office_system"
)

// NetworkConsoleOnlyText is what an AI is told about what only a person in
// the console may do: each makes a credential, which never goes through an
// AI chat.
const NetworkConsoleOnlyText = "Adding a connector, getting a VPN setup and turning the private network on or off are done by a person in the Hatchyard console, on this server's Private network page: each makes a join code or a key, and those never go through an AI chat. Send the person there."

// NetworkBundle is the built-in network bundle.
func NetworkBundle(g *Gateway) Bundle {
	read := []string{NetworkStatusTool, NetworkAddConnectorTool}
	admin := append(append([]string{}, read...), NetworkRemoveConnectorTool, NetworkNameOfficeSystemTool)
	noArgs := json.RawMessage(`{"type":"object","additionalProperties":false}`)
	addSchema := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"What the person wants to call it, such as Head office"}},"additionalProperties":false}`)
	removeSchema := json.RawMessage(`{"type":"object","properties":{` +
		`"connector":{"type":"string","description":"The connector's id or name, from network.status"}},"required":["connector"],"additionalProperties":false}`)
	nameSchema := json.RawMessage(`{"type":"object","properties":{` +
		`"connector":{"type":"string","description":"The connector's id or name, from network.status"},` +
		`"target":{"type":"string","description":"The office system's host:port, such as 10.0.0.5:1433 or erp.lan:8080"},` +
		`"name":{"type":"string","description":"Its name, such as Orders database; empty removes the name"}},"required":["connector","target","name"],"additionalProperties":false}`)
	return Bundle{
		Name: NetworkBundleName,
		Tools: []Tool{
			{Name: NetworkStatusTool, InputSchema: noArgs,
				Description: "The team's private network on this server: whether it is on, its connectors (one per office: connected or not, when last seen, its address in the office), the office systems apps may reach through them, and the people's VPN devices. An app set to private_network with apps.allow_from is reached only through it. Never shows a key or a join code. " + NetworkConsoleOnlyText,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					if err := strictJSON(args, &struct{}{}); err != nil {
						return nil, errors.New("network.status takes no arguments")
					}
					v, err := g.Network(ctxOf(ctx))
					if err != nil {
						return nil, err
					}
					return json.Marshal(networkToolView(v))
				}},
			{Name: NetworkAddConnectorTool, InputSchema: addSchema,
				Description: "Adding a connector for an office is done by a person in the console, never through an AI: it makes a join code. This tool says where.",
				Handler: func(HandlerContext, json.RawMessage) (json.RawMessage, error) {
					return nil, errors.New(NetworkConsoleOnlyText)
				}},
			{Name: NetworkRemoveConnectorTool, InputSchema: removeSchema,
				Description: "Remove a connector: its office can no longer reach the private network at once, and its office systems' names go. Only a team admin's key or token may. Every change is kept in the server's history.",
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Connector string `json:"connector"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the argument is connector: its id or name, from network.status")
					}
					c := ctxOf(ctx)
					d, err := g.connectorByRef(c, in.Connector)
					if err != nil {
						return nil, err
					}
					if err := g.RemoveConnector(c, d.ID); err != nil {
						return nil, err
					}
					msg := fmt.Sprintf("Connector %s is removed: its office no longer reaches the private network.", d.Name)
					out := map[string]any{"removed": d.ID}
					if names, people := g.strandedPrivateApps(c); len(names) > 0 {
						out["unreachable_apps"] = names
						msg += " " + StrandedAppsText(names, people)
					}
					out["message"] = msg
					return json.Marshal(out)
				}},
			{Name: NetworkNameOfficeSystemTool, InputSchema: nameSchema,
				Description: "Name an office system a connector reaches (host:port), so people and apps know it, such as Orders database; an empty name removes it. Only a team admin's key or token may.",
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Connector string `json:"connector"`
						Target    string `json:"target"`
						Name      string `json:"name"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments are connector (id or name), target (host:port) and name")
					}
					c := ctxOf(ctx)
					d, err := g.connectorByRef(c, in.Connector)
					if err != nil {
						return nil, err
					}
					if err := g.NameOfficeTarget(c, d.ID, in.Target, in.Name); err != nil {
						return nil, err
					}
					msg := fmt.Sprintf("%s through %s is named %s.", in.Target, d.Name, strings.TrimSpace(in.Name))
					if strings.TrimSpace(in.Name) == "" {
						msg = fmt.Sprintf("%s through %s has no name now.", in.Target, d.Name)
					}
					return json.Marshal(map[string]any{"message": msg})
				}},
		},
		Scopes: map[string][]string{NetworkReadScope: read, NetworkAdminScope: admin},
	}
}

// networkToolDevice is a connector or VPN device as an AI sees it.
type networkToolDevice struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Member        string `json:"member,omitempty"`
	Connected     bool   `json:"connected"`
	Path          string `json:"path,omitempty"`
	LastSeen      string `json:"last_seen,omitempty"`
	OfficeAddress string `json:"office_address,omitempty"`
	Version       string `json:"version,omitempty"`
}

// networkToolView is v as network.status answers it.
func networkToolView(v NetworkView) map[string]any {
	dev := func(d NetworkDevice) networkToolDevice {
		t := networkToolDevice{ID: d.ID, Name: d.Name, Member: d.Member, Connected: d.Connected, Path: d.Transport, OfficeAddress: d.LANAddress, Version: d.Version}
		if !d.LastSeen.IsZero() {
			t.LastSeen = d.LastSeen.UTC().Format(time.RFC3339)
		}
		return t
	}
	conns, people := []networkToolDevice{}, []networkToolDevice{}
	for _, d := range v.Connectors {
		conns = append(conns, dev(d))
	}
	for _, d := range v.People {
		people = append(people, dev(d))
	}
	out := map[string]any{"enabled": v.Enabled, "connectors": conns, "vpn_devices": people, "office_systems": v.OfficeTargets}
	switch {
	case !v.TunnelReady:
		out["message"] = "This server needs a short restart before its private network works; the team arranges a time with Hatchyard."
	case !v.Enabled:
		out["message"] = "The private network is off. " + NetworkConsoleOnlyText
	case len(v.Connectors) == 0 && len(v.People) == 0:
		out["message"] = "No connector or VPN device yet, so nobody could reach a private app. " + NetworkConsoleOnlyText
	}
	return out
}

// strandedPrivateApps are the apps reached only through the private
// network, by name, when no connector is left to bring an office to them;
// people says whether VPN devices still reach them. None while a
// connector is left, or when the network cannot be read.
func (g *Gateway) strandedPrivateApps(ctx context.Context) (names []string, people bool) {
	v, err := g.Network(ctx)
	if err != nil || len(v.Connectors) > 0 {
		return nil, false
	}
	apps, err := g.ListApps(ctx)
	if err != nil {
		return nil, false
	}
	for _, a := range apps {
		if a.AllowMode == AllowTunnel && a.State != "removed" && a.State != "removing" {
			names = append(names, a.Name)
		}
	}
	slices.Sort(names)
	return names, len(v.People) > 0
}

// StrandedAppsText says which private apps no office reaches once the
// last connector is gone, and what to do: the AI's words and the
// console's alike.
func StrandedAppsText(names []string, people bool) string {
	who := "Nobody can reach these apps now"
	if people {
		who = "No office reaches these apps now, only people with a VPN setup"
	}
	return who + ", as they are reached only through the private network: " + strings.Join(names, ", ") + ". Add a connector on the Private network page, or change who can reach them."
}

// connectorByRef is the team's connector whose id or name is ref. A name
// two connectors share is refused: the AI must give the id.
func (g *Gateway) connectorByRef(ctx context.Context, ref string) (NetworkDevice, error) {
	ref = strings.TrimSpace(ref)
	v, err := g.Network(ctx)
	if err != nil {
		return NetworkDevice{}, err
	}
	var found []NetworkDevice
	for _, d := range v.Connectors {
		if d.ID == ref {
			return d, nil
		}
		if ref != "" && strings.EqualFold(d.Name, ref) {
			found = append(found, d)
		}
	}
	switch len(found) {
	case 0:
		return NetworkDevice{}, refuse(http.StatusNotFound, "there is no connector %q; network.status lists them", ref)
	case 1:
		return found[0], nil
	}
	return NetworkDevice{}, refuse(http.StatusConflict, "%d connectors are named %q; give the id from network.status", len(found), ref)
}
