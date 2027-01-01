package console

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"
)

// overviewFreshURL is the team overview's freshness poll (console.js
// data-fresh). It answers from the stored reads alone, never a gateway,
// and starts a background refresh of the team's stale stacks, so a tab
// left open keeps up.
const overviewFreshURL = "/workspaces/fresh"

// storedReads loads the stacks as the cache holds them, with the
// freshness line for exactly those reads: its version changes whenever a
// stack's read, apps or problem does, and its time is the newest read.
// Both come from one load, so a page drawn from the reads carries their
// own version.
func (s *Server) storedReads(ins []Install) ([]stackRead, *freshLine) {
	out := make([]stackRead, len(ins))
	h := sha256.New()
	var at time.Time
	for i, in := range ins {
		out[i] = stackRead{In: in}
		h.Write([]byte(in.ID + "\x00"))
		c, err := s.store.OverviewCache(in.ID)
		if err != nil {
			h.Write([]byte("-\x00"))
			continue
		}
		out[i].Snap, out[i].ReadAt, out[i].Problem = decodeSnap(c.Body), c.ReadAt, c.Problem
		h.Write([]byte(strconv.FormatInt(c.ReadAt.UnixNano(), 10) + "\x00" + c.Problem + "\x00" + c.Body + "\x00"))
		if c.ReadAt.After(at) {
			at = c.ReadAt
		}
	}
	l := &freshLine{URL: overviewFreshURL, V: hex.EncodeToString(h.Sum(nil))[:12]}
	if !at.IsZero() {
		l.AtMS = at.UnixMilli()
	}
	return out, l
}

// overviewFreshVersion is GET /workspaces/fresh: {"v":"<hex>","at":<unix
// ms>} for the viewer's team overview, the same stacks the page shows.
func (s *Server) overviewFreshVersion(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	ins, err := s.store.ListInstalls(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	ins = s.dedupeStacks(ins, st.account.ID)
	stale, _ := s.staleStacks(ins)
	s.refreshTeam(st.member.TeamID, stale)
	_, l := s.storedReads(ins)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	// v is hex and at a number: nothing here needs escaping.
	w.Write([]byte(`{"v":"` + l.V + `","at":` + strconv.FormatInt(l.AtMS, 10) + "}\n"))
}
