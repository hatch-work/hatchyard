package console

import (
	"context"
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// A platform upgrade also upgrades each installed building block in turn,
// and the gateway keeps each one's outcome on the upgrade request. The
// request still ends done when some block could not be upgraded, so the
// upgrade sweep (upgrade.go) reads the blocks of each server's newest
// finished upgrade: one left on its old version gets a line on the
// workspace page, a console problem for site admins (one per upgrade) and
// an audit row. Blocks that were upgraded stay quiet. A gateway from
// before the blocks field sends none, and nothing changes.

// blockMiss is a building block an upgrade left on its old version.
type blockMiss struct{ Bundle, From, To string }

// blockUpgradeKeyPrefix starts the console problem key of install id's
// block upgrade problems; the request id ends it.
func blockUpgradeKeyPrefix(id string) string { return "block-upgrade:" + id + ":" }

// newestFinishedUpgrade is the newest upgrade request among reqs that has
// ended, whoever sent it, or nil.
func newestFinishedUpgrade(reqs []gateway.InstallRequest) *gateway.InstallRequest {
	var last *gateway.InstallRequest
	for i := range reqs {
		q := &reqs[i]
		if q.Kind != "upgrade" || (q.State != "done" && q.State != "failed") {
			continue
		}
		if last == nil || !q.CreatedAt.Before(last.CreatedAt) {
			last = q
		}
	}
	return last
}

func (st *upgradeState) setBlocks(id string, miss []blockMiss) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(miss) == 0 {
		delete(st.blocks, id)
		return
	}
	if st.blocks == nil {
		st.blocks = map[string][]blockMiss{}
	}
	st.blocks[id] = miss
}

func (st *upgradeState) blocksOf(id string) []blockMiss {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.blocks[id]
}

// noteBlockUpgrades acts on the building blocks of install in's newest
// finished upgrade, as read in reqs. While none has finished, what is known
// stays as it is.
func (s *Server) noteBlockUpgrades(ctx context.Context, in *Install, reqs []gateway.InstallRequest) {
	q := newestFinishedUpgrade(reqs)
	if q == nil {
		return
	}
	var miss []blockMiss
	var notes []string
	for _, b := range q.Blocks {
		if b.State != "failed" {
			continue
		}
		miss = append(miss, blockMiss{Bundle: b.Bundle, From: b.From, To: b.To})
		note := fmt.Sprintf("%s stayed on %s, not %s", b.Bundle, b.From, b.To)
		if b.Message != "" {
			note += ": " + b.Message
		}
		notes = append(notes, note)
	}
	s.upgrades.setBlocks(in.ID, miss)
	prefix := blockUpgradeKeyPrefix(in.ID)
	key := prefix + q.ID
	// A newer upgrade ends the problems of the ones before it.
	open, err := s.store.OpenProblems()
	if err != nil {
		s.log.ErrorContext(ctx, "hatchyard upgrade: the console's problems could not be read", "install_id", in.InstallID, "err", err)
		return
	}
	for _, p := range open {
		if p.Kind == problemBlockUpgrade && strings.HasPrefix(p.Key, prefix) && (p.Key != key || len(miss) == 0) {
			s.clearProblem(ctx, p.Key)
		}
	}
	if len(miss) == 0 {
		return
	}
	// One problem and one audit row per upgrade, even after the console
	// restarts or a site admin's problem is cleared.
	known, err := s.store.ProblemKnown(key)
	if err != nil {
		s.log.ErrorContext(ctx, "hatchyard upgrade: the console's problems could not be read", "install_id", in.InstallID, "err", err)
		return
	}
	if known {
		return
	}
	detail := fmt.Sprintf("%s (install %s, request %s): the upgrade to %s left %d of %d building blocks on their old version. %s",
		in.Name, in.InstallID, q.ID, q.Version, len(miss), len(q.Blocks), strings.Join(notes, "; "))
	s.raiseProblem(ctx, key, problemBlockUpgrade, in.TeamID, detail)
	s.audit(0, "block_upgrade_incomplete", detail)
	s.log.WarnContext(ctx, "hatchyard upgrade: building blocks stayed on their old version",
		"install_id", in.InstallID, "request", q.ID, "version", q.Version, "blocks", strings.Join(notes, "; "))
}

// blockUpgradeLines are the workspace page's lines for install id's
// building blocks the last upgrade left on their old version.
func (s *Server) blockUpgradeLines(id string) []string {
	var out []string
	for _, b := range s.upgrades.blocksOf(id) {
		out = append(out, fmt.Sprintf("%s stayed on version %s; its upgrade to %s didn't finish. The Hatchyard team has been told.",
			platformTitle(b.Bundle), b.From, b.To))
	}
	return out
}
