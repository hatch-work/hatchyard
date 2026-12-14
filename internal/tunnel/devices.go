package tunnel

import (
	"net/netip"
	"sort"
	"time"
)

// Kind says what a device is.
type Kind string

const (
	KindConnector Kind = "connector" // a connector in an office
	KindPerson    Kind = "person"    // one person's VPN device
)

// Device is one connector or VPN device as the gateway records it: public
// key and address only, never a private key.
type Device struct {
	PublicKey PublicKey
	Addr      netip.Addr
	Workspace string // the workspace's key, its namespace
	Kind      Kind
	Name      string // what people call it: "Front office", "Ana's laptop"
	// Version is the connector's version, recorded when it joined. People's
	// devices run the standard VPN apps and have none.
	Version string
}

// Transport words for people.
const (
	TransportWordsFast     = "fast path"
	TransportWordsFallback = "fallback"
)

// DeviceStatus is what the gateway and console show for one device: plain
// field names, ready for JSON.
type DeviceStatus struct {
	Name      string     `json:"name"` // its name, or its address when it has none
	Address   string     `json:"address"`
	Workspace string     `json:"workspace"`
	Kind      Kind       `json:"kind"`
	Connected bool       `json:"connected"`           // a handshake within ConnectedWindow
	Transport string     `json:"transport,omitempty"` // "fast path" or "fallback"
	LastSeen  *time.Time `json:"last_seen,omitempty"` // its last handshake
	RxBytes   uint64     `json:"rx_bytes"`
	TxBytes   uint64     `json:"tx_bytes"`
	Version   string     `json:"version,omitempty"`
}

// StatusFor is the status of one workspace's devices now, sorted by
// address. It never shows another workspace's devices.
func (s *Server) StatusFor(workspace string) ([]DeviceStatus, error) {
	peers, err := s.Peers()
	if err != nil {
		return nil, err
	}
	byKey := make(map[PublicKey]Peer, len(peers))
	for _, p := range peers {
		byKey[p.PublicKey] = p
	}
	now := s.now()
	s.mu.Lock()
	out := make([]DeviceStatus, 0, len(s.devices))
	for _, d := range s.devices {
		if d.Workspace != workspace {
			continue
		}
		p := byKey[d.PublicKey]
		st := DeviceStatus{
			Name: d.Name, Address: d.Addr.String(), Workspace: d.Workspace, Kind: d.Kind,
			Connected: p.Connected(now), RxBytes: p.RxBytes, TxBytes: p.TxBytes, Version: d.Version,
		}
		if st.Name == "" {
			st.Name = st.Address
		}
		switch p.Transport {
		case TransportUDP:
			st.Transport = TransportWordsFast
		case TransportWebSocket:
			st.Transport = TransportWordsFallback
		}
		if !p.LastHandshake.IsZero() {
			t := p.LastHandshake
			st.LastSeen = &t
		}
		out = append(out, st)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		return netip.MustParseAddr(out[i].Address).Less(netip.MustParseAddr(out[j].Address))
	})
	return out, nil
}

func (s *Server) now() time.Time {
	if s.cfg.clock != nil {
		return s.cfg.clock()
	}
	return time.Now()
}

// workspaceConnectors are the connectors of a workspace that are connected
// now, the most recently heard first.
func (s *Server) workspaceConnectors(workspace string) []Device {
	peers, err := s.Peers()
	if err != nil {
		return nil
	}
	hs := map[PublicKey]time.Time{}
	now := s.now()
	for _, p := range peers {
		if p.Connected(now) {
			hs[p.PublicKey] = p.LastHandshake
		}
	}
	s.mu.Lock()
	var out []Device
	for k, d := range s.devices {
		if _, ok := hs[k]; ok && d.Kind == KindConnector && d.Workspace == workspace {
			out = append(out, d)
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return hs[out[i].PublicKey].After(hs[out[j].PublicKey]) })
	return out
}
