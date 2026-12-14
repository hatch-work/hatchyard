package gateway

// A connector joins (design §10 "Names and joining", §11): it POSTs its
// join code, its own public key, its version and its office address to
// https://connect.<slug>.<domain>/join, which Traefik routes here. There
// is no gateway key: the code is the credential. The answer is the
// tunnel's public key, the connector's address and the endpoint.
//
// Each source address may try a few times a minute. The code is compared
// by its sha256 in constant time, used once, in one transaction with the
// key it records; a refused join changes nothing. Neither the code nor
// the key is ever logged or audited.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// Join limits.
const (
	// joinPerMinute and joinBurst are how often one source address may
	// try to join.
	joinPerMinute = 10
	joinBurst     = 5
	// joinLimiters is the most source addresses remembered at once; past
	// it the memory starts again.
	joinLimiters = 4096
	// maxJoinBody is the largest join request.
	maxJoinBody = 4 << 10
	// joinSeenMax is the most sources whose refused joins are remembered
	// for sampling; past it, the oldest is forgotten.
	joinSeenMax = 4096
	// maxConnectorVersion is the longest version a connector may report.
	maxConnectorVersion = 64
)

// JoinRequest is what a connector sends.
type JoinRequest struct {
	Code       string `json:"code"`
	PublicKey  string `json:"public_key"`
	Version    string `json:"version"`
	LANAddress string `json:"lan_address"`
}

// JoinAnswer is what a connector gets back.
type JoinAnswer struct {
	ServerPublicKey string `json:"server_public_key"`
	Address         string `json:"address"`
	Endpoint        string `json:"endpoint"`
	// Names is the suffix of the team's app names (".<slug>.<domain>",
	// from the gateway's own domain): the connector forwards visitors
	// asking for names under it, and refuses the rest.
	Names string `json:"names"`
}

var versionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

// joinAllowed takes one try from addr.
func (g *Gateway) joinAllowed(addr string) bool {
	n := &g.net
	n.joinMu.Lock()
	defer n.joinMu.Unlock()
	if n.joinLim == nil || len(n.joinLim) >= joinLimiters {
		n.joinLim = map[string]*rate.Limiter{}
	}
	lim, ok := n.joinLim[addr]
	if !ok {
		lim = rate.NewLimiter(rate.Limit(float64(joinPerMinute)/60), joinBurst)
		n.joinLim[addr] = lim
	}
	return lim.Allow()
}

// officeAddress is a connector's reported office address when it is a
// private one, else "".
func officeAddress(s string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || a.Zone() != "" {
		return ""
	}
	a = a.Unmap()
	if !a.IsPrivate() {
		return ""
	}
	return a.String()
}

// connectorVersion is a connector's reported version when it looks like
// one, else "".
func connectorVersion(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxConnectorVersion || !versionRe.MatchString(s) {
		return ""
	}
	return s
}

// serveJoin is POST JoinPath.
func (g *Gateway) serveJoin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !g.joinAllowed(joinSource(clientAddr(r))) {
		g.recordAnon(r, StatusRateLimited, "network join: too many tries")
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "too many tries to join from this address; wait a minute and try again")
		return
	}
	var in JoinRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJoinBody))
	if err != nil || json.Unmarshal(body, &in) != nil {
		writeError(w, http.StatusBadRequest, "the join request is not valid: send code, public_key, version and lan_address as JSON")
		return
	}
	if strings.TrimSpace(in.Code) == "" {
		g.joinRefused(r, "no code")
		writeError(w, http.StatusForbidden, joinUnknownText)
		return
	}
	key, err := tunnel.ParsePublicKey(in.PublicKey)
	if err != nil || key == (tunnel.PublicKey{}) {
		writeError(w, http.StatusBadRequest, "the connector's public key is not a key: it is 44 characters of base64. Start the connector again; it makes its own key")
		return
	}
	codeHash := joinCodeHash(strings.TrimSpace(in.Code))
	// An unknown code is refused before the tunnel is asked anything.
	if known, err := g.store.JoinCodeKnown(codeHash); err != nil {
		writeQueueError(w, asServerError("the join code could not be checked", err))
		return
	} else if !known {
		g.joinRefused(r, "unknown code")
		writeError(w, http.StatusForbidden, joinUnknownText)
		return
	}
	info, serverKey, err := g.tunnelInfo(r.Context())
	if err != nil {
		writeQueueError(w, err)
		return
	}
	if key == serverKey {
		g.joinRefused(r, "the server's own key")
		writeError(w, http.StatusConflict, serverKeyText)
		return
	}
	names, ok := g.appNameSuffix()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "the private network isn't ready on this server yet: it has no domain for its apps")
		return
	}
	p, err := g.store.JoinConnector(store.JoinInput{
		CodeHash:   codeHash,
		PublicKey:  key.String(),
		Version:    connectorVersion(in.Version),
		LANAddress: officeAddress(in.LANAddress),
	}, g.now(), pickAddr(info.Range))
	switch {
	case errors.Is(err, store.ErrJoinUnknown):
		g.joinRefused(r, "unknown code")
		writeError(w, http.StatusForbidden, joinUnknownText)
		return
	case errors.Is(err, store.ErrJoinExpired):
		g.joinRefused(r, "expired code")
		writeError(w, http.StatusGone, "this join code has expired: a code works for one hour. Get a new one in the console (Private network, Add connector)")
		return
	case errors.Is(err, store.ErrJoinUsed):
		g.joinRefused(r, "used code")
		writeError(w, http.StatusGone, "this join code was already used: each code works once. Get a new one in the console (Private network, Add connector)")
		return
	case errors.Is(err, store.ErrJoinRemoved):
		g.joinRefused(r, "removed connector")
		writeError(w, http.StatusGone, "the connector this code was for has been removed. Add a connector again in the console to get a new code")
		return
	case errors.Is(err, store.ErrKeyTaken):
		g.joinRefused(r, "key in use")
		writeError(w, http.StatusConflict, "this connector's key is already used by another device of the team. Remove that device in the console, or start this connector with a new key")
		return
	case err != nil:
		writeQueueError(w, asServerError("the connector could not join", err))
		return
	}
	g.audit(r.Context(), "", "network.join", `{"connector":"`+p.ID+`"}`, StatusOK, "")
	writeJSON(w, http.StatusOK, JoinAnswer{ServerPublicKey: serverKey.String(), Address: p.Address, Endpoint: info.Endpoint, Names: names})
}

// serverKeyText refuses a device key equal to the server's own.
const serverKeyText = "this key is the server's own, so no device may use it. Start the connector with a new key"

const joinUnknownText = "this join code is not one this server gave. Check you copied the whole line, or get a new code in the console (Private network, Add connector)"

// joinRefused audits a refused join, at most once per source address
// (clientAddr, as the limiter) per anonWindow, with why: never the code or
// the key.
func (g *Gateway) joinRefused(r *http.Request, why string) {
	src := joinSource(clientAddr(r))
	if !g.joinRefusalSampled(src, time.Now()) {
		return
	}
	_ = g.Record(r.Context(), Call{Tool: r.URL.Path, Status: StatusRefused, Error: "network join refused from " + src + ": " + why})
}

// joinRefusalSampled reports whether a refused join from src at now is
// audited: once per source per anonWindow. The memory of sources is
// bounded: entries older than anonWindow go first, then the oldest.
func (g *Gateway) joinRefusalSampled(src string, now time.Time) bool {
	n := &g.net
	n.joinMu.Lock()
	defer n.joinMu.Unlock()
	if last, ok := n.joinSeen[src]; ok && now.Sub(last) < anonWindow {
		return false
	}
	if n.joinSeen == nil {
		n.joinSeen = map[string]time.Time{}
	}
	if _, ok := n.joinSeen[src]; !ok && len(n.joinSeen) >= joinSeenMax {
		var oldest string
		var oldestAt time.Time
		for k, at := range n.joinSeen {
			if now.Sub(at) >= anonWindow {
				delete(n.joinSeen, k)
				continue
			}
			if oldest == "" || at.Before(oldestAt) {
				oldest, oldestAt = k, at
			}
		}
		if len(n.joinSeen) >= joinSeenMax {
			delete(n.joinSeen, oldest)
		}
	}
	n.joinSeen[src] = now
	return true
}

// joinSource is the key a source address is limited and audited by: the
// address for IPv4, its /64 for IPv6 (one site has a whole /64).
func joinSource(addr string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil {
		return addr
	}
	a = a.Unmap().WithZone("")
	if a.Is6() {
		return netip.PrefixFrom(a, 64).Masked().String()
	}
	return a.String()
}

// appNameSuffix is "." + the domain the team's app names are under
// (Options.Domain: every app host ends with it, apphosts.go).
func (g *Gateway) appNameSuffix() (string, bool) {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(g.opts.Domain), "."))
	if d == "" || !endpointRe.MatchString(d) {
		return "", false
	}
	return "." + d, true
}
