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
		q.Set("state", model.ChangeListAll)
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

// RequestDeploy asks for the change that makes a console template
// install's application (POST /api/changes/deploy), as in.Acting.
func (c *Client) RequestDeploy(ctx context.Context, in gateway.ConsoleDeployRequest) (model.ChangeAnswer, error) {
	var out model.ChangeAnswer
	err := c.do(ctx, http.MethodPost, gateway.ChangesDeployPath, in, &out)
	return out, err
}

// GetChange reads change n with its history.
func (c *Client) GetChange(ctx context.Context, n int64) (gateway.ChangeView, error) {
	var out gateway.ChangeView
	err := c.do(ctx, http.MethodGet, "/api/changes/"+strconv.FormatInt(n, 10), nil, &out)
	return out, err
}

// ChangeDecision is one of model.ChangeDecisions.
type ChangeDecision = model.ChangeDecision

// DecideChange makes decision d on change n, acting as acting; text is
// the note of an approval or the reason of a decline.
func (c *Client) DecideChange(ctx context.Context, n int64, d ChangeDecision, acting gateway.ChangeActing, text string) (model.Change, error) {
	body := map[string]any{"acting": acting}
	switch d {
	case model.ChangeApprove:
		if text != "" {
			body["note"] = text
		}
	case model.ChangeDecline:
		body["reason"] = text
	}
	var out model.Change
	err := c.do(ctx, http.MethodPost, "/api/changes/"+strconv.FormatInt(n, 10)+"/"+string(d), body, &out)
	return out, err
}

// PutChangePolicy sends the team's change policy, whole, with PUT
// /api/change-policy. A version below the gateway's, or the same version
// with other content, is refused as stale (StaleHave). A gateway older
// than the change queue answers 404 (ErrNotFound).
func (c *Client) PutChangePolicy(ctx context.Context, p model.ChangePolicy) (model.ChangePolicy, error) {
	var out model.ChangePolicy
	err := c.do(ctx, http.MethodPut, "/api/change-policy", p, &out)
	return out, err
}

// GetChangePolicy reads the change policy the gateway holds.
func (c *Client) GetChangePolicy(ctx context.Context) (model.ChangePolicy, error) {
	var out model.ChangePolicy
	err := c.do(ctx, http.MethodGet, "/api/change-policy", nil, &out)
	return out, err
}

// SetKeyChange changes how key name's changes are decided (PATCH
// /api/keys/{name}); a field of p left nil stays as it is.
func (c *Client) SetKeyChange(ctx context.Context, name string, p gateway.KeyChangePatch) (gateway.Key, error) {
	var out gateway.Key
	err := c.do(ctx, http.MethodPatch, "/api/keys/"+url.PathEscape(name), p, &out)
	return out, err
}
