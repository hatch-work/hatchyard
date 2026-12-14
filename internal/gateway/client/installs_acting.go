package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// QueueInstallActing queues an install request for a person: the gateway
// treats it as theirs (acting), so an app's install or removal they may
// not make alone is held under a change until it is approved. A held
// request answers with state "held" and the change in change_id.
func (c *Client) QueueInstallActing(ctx context.Context, in gateway.InstallInput, acting gateway.ChangeActing) (gateway.InstallRequest, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return gateway.InstallRequest{}, err
	}
	var body map[string]any
	if err := json.Unmarshal(b, &body); err != nil {
		return gateway.InstallRequest{}, err
	}
	body["acting"] = acting
	var out gateway.InstallRequest
	err = c.do(ctx, "POST", "/api/installs", body, &out)
	return out, err
}

// DeleteAppActing forgets an app's record (DELETE /api/apps/{id}) for a
// person: the gateway treats it as theirs (acting). Forgetting an app
// already removed is made at once (held 0); any other is held under a
// change, whose number held is: the record stays until it goes live.
func (c *Client) DeleteAppActing(ctx context.Context, id string, acting gateway.ChangeActing) (held int64, err error) {
	var out struct {
		Change int64 `json:"change"`
	}
	status, err := c.doWith(ctx, c.http, "DELETE", "/api/apps/"+url.PathEscape(id), map[string]any{"acting": acting}, &out)
	if err != nil {
		return 0, err
	}
	if status == http.StatusAccepted {
		if out.Change == 0 {
			return 0, errors.New("the workspace held the forget but did not say under which change")
		}
		return out.Change, nil
	}
	return 0, nil
}
