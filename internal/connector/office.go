package connector

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// parseAllow reads HATCHYARD_ALLOW: host:port entries, each spelled one
// way (see tunnel.NormalTarget).
func parseAllow(entries []string) (map[string]bool, []string, error) {
	set := map[string]bool{}
	var list []string
	for _, e := range entries {
		if e == "" {
			continue
		}
		t, err := tunnel.NormalTarget(e)
		if err != nil {
			return nil, nil, fmt.Errorf("HATCHYARD_ALLOW: %w; write each office system as host:port, for example 192.0.2.5:1433 or erp.example.com:8080", err)
		}
		if !set[t] {
			set[t] = true
			list = append(list, t)
		}
	}
	return set, list, nil
}

// AllowedTargets is the list of office systems this connector lets the
// server reach.
func (c *Connector) AllowedTargets() []string { return append([]string(nil), c.allowL...) }

// handleOffice answers one request from the server on the office port.
// Deny by default: only a target on the list is dialed, matched exactly
// as written before any name is looked up.
func (c *Connector) handleOffice(sc net.Conn) {
	from, ok := sc.RemoteAddr().(*net.TCPAddr)
	if !ok || from.AddrPort().Addr().Unmap() != tunnel.ServerAddr {
		sc.Close() // only the server asks
		return
	}
	_ = sc.SetDeadline(time.Now().Add(tunnel.OfficeRequestTimeout))
	op, target, err := tunnel.ReadOfficeRequest(sc)
	if err != nil {
		_, _ = sc.Write([]byte{tunnel.StatusBadRequest})
		sc.Close()
		return
	}
	if op == tunnel.OpList {
		_ = tunnel.WriteOfficeList(sc, c.allowL)
		sc.Close()
		return
	}
	norm, err := tunnel.NormalTarget(target)
	if err != nil || !c.allow[norm] {
		if c.shouldLogRefusal("office "+target, time.Now()) {
			c.log.Info("refused a request from your Hatchyard server to reach an office system that is not on this connector's list (HATCHYARD_ALLOW)", "system", target)
		}
		_, _ = sc.Write([]byte{tunnel.StatusNotAllowed})
		sc.Close()
		return
	}
	// On the list: only now is a host name looked up, by the dial.
	ctx, cancel := context.WithTimeout(context.Background(), tunnel.OfficeDialTimeout)
	tc, err := c.cfg.dialTarget(ctx, "tcp", norm)
	cancel()
	if err != nil {
		if c.shouldLogRefusal("unreachable "+norm, time.Now()) {
			c.log.Warn("could not reach an office system on this connector's list", "system", norm)
		}
		_, _ = sc.Write([]byte{tunnel.StatusUnreachable})
		sc.Close()
		return
	}
	if _, err := sc.Write([]byte{tunnel.StatusOK}); err != nil {
		tc.Close()
		sc.Close()
		return
	}
	_ = sc.SetDeadline(time.Time{})
	tunnel.Pipe(sc, tc, tunnel.StreamIdle)
}
