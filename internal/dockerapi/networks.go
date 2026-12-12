package dockerapi

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
)

// NetworkSpec is a network Hatchyard makes: a bridge network, IPv6 off.
type NetworkSpec struct {
	// Name starts with "hy-".
	Name string
	// Subnet is the network's range, such as a /27 of the runner's /16.
	// Empty lets Docker pick one from its pool.
	Subnet string
	// Internal networks have no way out (section 4.5's later egress proxy).
	Internal bool
	// Labels must carry LabelManaged and LabelApp.
	Labels map[string]string
}

// Network is what the client reads of a network.
type Network struct {
	ID         string            `json:"Id"`
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Internal   bool              `json:"Internal"`
	Labels     map[string]string `json:"Labels"`
	Containers map[string]struct {
		Name string `json:"Name"`
	} `json:"Containers"`
	IPAM struct {
		Config []struct {
			Subnet string `json:"Subnet"`
		} `json:"Config"`
	} `json:"IPAM"`
}

// checkLabels refuses an object spec without Hatchyard's labels.
func checkLabels(what, name string, labels map[string]string) error {
	if !strings.HasPrefix(name, "hy-") {
		return fmt.Errorf("%q is not a name Hatchyard gives a %s (it starts with hy-)", name, what)
	}
	if err := checkID(what, name); err != nil {
		return err
	}
	if labels[managedLabel] != managedValue || labels[dockerguard.LabelApp] == "" {
		return fmt.Errorf("the %s %s does not carry the labels %s and %s", what, name, managedLabel, dockerguard.LabelApp)
	}
	return nil
}

// CreateNetwork makes a bridge network and returns its id.
func (c *Client) CreateNetwork(ctx context.Context, s NetworkSpec) (string, error) {
	if err := checkLabels("network", s.Name, s.Labels); err != nil {
		return "", err
	}
	body := map[string]any{
		"Name":           s.Name,
		"Driver":         "bridge",
		"CheckDuplicate": true,
		"Internal":       s.Internal,
		"Attachable":     false,
		"EnableIPv6":     false,
		"Labels":         s.Labels,
	}
	if s.Subnet != "" {
		p, err := netip.ParsePrefix(s.Subnet)
		if err != nil || !p.Addr().Is4() || !p.Addr().IsPrivate() || p.Masked() != p {
			return "", fmt.Errorf("the subnet %q is not a private IPv4 range", s.Subnet)
		}
		body["IPAM"] = map[string]any{"Driver": "default", "Config": []map[string]string{{"Subnet": p.String()}}}
	}
	var out struct {
		ID string `json:"Id"`
	}
	if err := c.call(ctx, "create network "+s.Name, http.MethodPost, "/networks/create", nil, body, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// inspectNetwork reads any network, for the checks that refuse the ones
// Hatchyard did not make.
func (c *Client) inspectNetwork(ctx context.Context, id string) (Network, error) {
	var n Network
	if err := checkID("network", id); err != nil {
		return n, err
	}
	err := c.call(ctx, "inspect network "+id, http.MethodGet, "/networks/"+id, nil, nil, &n)
	return n, err
}

// InspectNetwork reads a network Hatchyard made; any other is
// ErrNotManaged.
func (c *Client) InspectNetwork(ctx context.Context, id string) (Network, error) {
	n, err := c.inspectNetwork(ctx, id)
	if err != nil {
		return n, err
	}
	if !hasLabels(n.Labels, nil) {
		return Network{}, fmt.Errorf("network %s: %w", id, ErrNotManaged)
	}
	return n, nil
}

// ConnectNetwork joins a container Hatchyard made to a network Hatchyard
// made, with aliases other containers on it may use to reach it. This is
// how Caddy and the shared databases join an app's network.
func (c *Client) ConnectNetwork(ctx context.Context, network, container string, aliases []string) error {
	if _, err := c.InspectNetwork(ctx, network); err != nil {
		return err
	}
	if _, err := c.InspectContainer(ctx, container); err != nil {
		return err
	}
	for _, a := range aliases {
		if !aliasOK(a) {
			return fmt.Errorf("%q is not a network alias Hatchyard gives", a)
		}
	}
	body := map[string]any{"Container": container, "EndpointConfig": map[string]any{"Aliases": aliases}}
	return c.call(ctx, "connect "+container+" to "+network, http.MethodPost, "/networks/"+network+"/connect", nil, body, nil)
}

// DisconnectNetwork takes a container Hatchyard made off a network
// Hatchyard made.
func (c *Client) DisconnectNetwork(ctx context.Context, network, container string) error {
	if _, err := c.InspectNetwork(ctx, network); err != nil {
		return err
	}
	if _, err := c.InspectContainer(ctx, container); err != nil {
		return err
	}
	body := map[string]any{"Container": container, "Force": true}
	return c.call(ctx, "disconnect "+container+" from "+network, http.MethodPost, "/networks/"+network+"/disconnect", nil, body, nil)
}

// RemoveNetwork removes a network Hatchyard made for an app.
func (c *Client) RemoveNetwork(ctx context.Context, id string) error {
	n, err := c.InspectNetwork(ctx, id)
	if err != nil {
		return err
	}
	if own(n.Labels) {
		return fmt.Errorf("network %s is Hatchyard's own: %w", id, ErrNotManaged)
	}
	return c.call(ctx, "remove network "+id, http.MethodDelete, "/networks/"+id, nil, nil, nil)
}

// ListNetworks lists the networks Hatchyard made that carry every label in
// labels.
func (c *Client) ListNetworks(ctx context.Context, labels map[string]string) ([]Network, error) {
	f, err := labelFilter(labels)
	if err != nil {
		return nil, err
	}
	var all []Network
	if err := c.call(ctx, "list networks", http.MethodGet, "/networks", url.Values{"filters": {f}}, nil, &all); err != nil {
		return nil, err
	}
	out := all[:0]
	for _, n := range all {
		if hasLabels(n.Labels, labels) {
			out = append(out, n)
		}
	}
	return out, nil
}

// aliasOK is a DNS name: labels of letters, digits and dashes, joined by
// dots.
func aliasOK(a string) bool {
	if a == "" || len(a) > 253 {
		return false
	}
	for _, l := range strings.Split(a, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, r := range l {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}
