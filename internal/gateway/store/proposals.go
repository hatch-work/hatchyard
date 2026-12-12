package store

import (
	"database/sql"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// Proposed pull requests (migration 30, gateway/gitea_proposals.go).

const proposalColumns = `repo, number, url, state, key_name, opened_at, checked_at, closed_at`

func scanProposal(row interface{ Scan(...any) error }) (model.GiteaProposal, error) {
	var p model.GiteaProposal
	var opened, checked, closed sql.NullString
	if err := row.Scan(&p.Repo, &p.Number, &p.URL, &p.State, &p.KeyName, &opened, &checked, &closed); err != nil {
		return model.GiteaProposal{}, err
	}
	p.OpenedAt, p.CheckedAt, p.ClosedAt = parseTime(opened), parseTime(checked), parseTime(closed)
	return p, nil
}

// AddGiteaProposal records an open pull request. A row already there for
// the same repo and number (a retried call) is left as it is.
func (s *Store) AddGiteaProposal(p model.GiteaProposal) error {
	_, err := s.db.Exec(`INSERT INTO gitea_proposals (`+proposalColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, NULL)
		ON CONFLICT(repo, number) DO NOTHING`,
		p.Repo, p.Number, p.URL, model.ProposalOpen, p.KeyName, fmtTime(p.OpenedAt), fmtTime(p.OpenedAt))
	return err
}

// SetGiteaProposalState records the state of a recorded pull request as
// read at at: closed_at is set when it leaves open and cleared when it is
// opened again. It reports whether the state changed; a pull request not
// recorded changes nothing.
func (s *Store) SetGiteaProposalState(repo string, number int64, state string, at time.Time) (bool, error) {
	var closed any
	if state != model.ProposalOpen {
		closed = fmtTime(at)
	}
	if _, err := s.db.Exec(`UPDATE gitea_proposals SET checked_at = ? WHERE repo = ? AND number = ?`, fmtTime(at), repo, number); err != nil {
		return false, err
	}
	res, err := s.db.Exec(`UPDATE gitea_proposals SET state = ?, closed_at = ? WHERE repo = ? AND number = ? AND state != ?`,
		state, closed, repo, number, state)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// GiteaProposals lists the open pull requests and those closed at or
// after closedSince, the oldest first, at most limit.
func (s *Store) GiteaProposals(closedSince time.Time, limit int) ([]model.GiteaProposal, error) {
	return s.proposals(`WHERE closed_at IS NULL OR closed_at >= ? ORDER BY opened_at, repo, number LIMIT ?`, fmtTime(closedSince), limit)
}

// StaleGiteaProposals lists, at most limit, open pull requests whose state
// was last read before before, the least recently read first.
func (s *Store) StaleGiteaProposals(before time.Time, limit int) ([]model.GiteaProposal, error) {
	return s.proposals(`WHERE state = ? AND checked_at < ? ORDER BY checked_at LIMIT ?`, model.ProposalOpen, fmtTime(before), limit)
}

// PruneGiteaProposals removes pull requests closed before before.
func (s *Store) PruneGiteaProposals(before time.Time) error {
	_, err := s.db.Exec(`DELETE FROM gitea_proposals WHERE closed_at IS NOT NULL AND closed_at < ?`, fmtTime(before))
	return err
}

func (s *Store) proposals(where string, args ...any) ([]model.GiteaProposal, error) {
	rows, err := s.db.Query(`SELECT `+proposalColumns+` FROM gitea_proposals `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.GiteaProposal{}
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
