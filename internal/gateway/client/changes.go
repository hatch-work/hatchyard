package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ListChanges lists the change queue (GET /api/changes): app is a name or
// "", all lists every state, not only open ones.
func (c *Client) ListChanges(ctx context.Context, app string, all bool, limit int) (gateway.ChangeList, error) {
	q := url.Values{}
	if app != "" {
		q.Set("app", app)
	}
	if all {
		q.Set("state", "all")
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/api/changes"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out gateway.ChangeList
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// GetChange reads change n with its history.
func (c *Client) GetChange(ctx context.Context, n int64) (gateway.ChangeView, error) {
	var out gateway.ChangeView
	err := c.do(ctx, http.MethodGet, "/api/changes/"+strconv.FormatInt(n, 10), nil, &out)
	return out, err
}

// ChangeDecision is one of approve, decline, cancel and go-live-now.
type ChangeDecision string

const (
	ChangeApprove   ChangeDecision = "approve"
	ChangeDecline   ChangeDecision = "decline"
	ChangeCancel    ChangeDecision = "cancel"
	ChangeGoLiveNow ChangeDecision = "go-live-now"
)

// DecideChange makes decision d on change n, acting as acting; text is
// the note of an approval or the reason of a decline.
func (c *Client) DecideChange(ctx context.Context, n int64, d ChangeDecision, acting gateway.ChangeActing, text string) (model.Change, error) {
	body := map[string]any{"acting": acting}
	switch d {
	case ChangeApprove:
		if text != "" {
			body["note"] = text
		}
	case ChangeDecline:
		body["reason"] = text
	}
	var out model.Change
	err := c.do(ctx, http.MethodPost, "/api/changes/"+strconv.FormatInt(n, 10)+"/"+string(d), body, &out)
	return out, err
}
