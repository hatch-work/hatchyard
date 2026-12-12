package model

import "time"

// The states of a proposed pull request.
const (
	ProposalOpen   = "open"
	ProposalMerged = "merged"
	ProposalClosed = "closed" // closed without being merged
)

// GiteaProposal is a pull request a propose-only caller opened through
// the gateway's MCP tools (gateway/gitea_proposals.go). A person with
// merge access reviews it; the console shows it in the team's Needs you
// queue until it is merged or closed.
type GiteaProposal struct {
	// Repo is "owner/repo", in lower case.
	Repo string `json:"repo"`
	// Number is the pull request's number in Repo.
	Number int64 `json:"number"`
	// URL is the pull request's page in Gitea (its html_url), or "" when
	// Gitea gave none.
	URL string `json:"url"`
	// State is open, merged or closed.
	State string `json:"state"`
	// KeyName is the key (or token's member) that opened it.
	KeyName  string    `json:"key_name"`
	OpenedAt time.Time `json:"opened_at"`
	// ClosedAt is when the gateway saw it merged or closed; zero while
	// open.
	ClosedAt time.Time `json:"closed_at,omitzero"`
	// CheckedAt is when the gateway last read its state from Gitea.
	CheckedAt time.Time `json:"-"`
}
