package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// QueueInstallActing queues an install request for a person: the gateway
// treats it as theirs (acting), so an app's install or removal they may
// not make alone is held under a change until it is approved. A held
// request answers with state "held" and the change in change_id.
//
// It is QueueInstall with acting on ctx (acting.go), the one way acting is
// sent.
func (c *Client) QueueInstallActing(ctx context.Context, in gateway.InstallInput, acting gateway.ChangeActing) (gateway.InstallRequest, error) {
	return c.QueueInstall(WithActing(ctx, &Acting{Who: acting}), in)
}

// DeleteAppActing forgets an app's record (DELETE /api/apps/{id}) for a
// person: the gateway treats it as theirs (acting). Forgetting an app
// already removed is made at once (held 0); any other is held under a
// change, whose number held is: the record stays until it goes live.
//
// It is DeleteApp with acting on ctx (acting.go): sent in
// gateway.ActingHeader, the held change read back from the answer.
func (c *Client) DeleteAppActing(ctx context.Context, id string, acting gateway.ChangeActing) (held int64, err error) {
	a := &Acting{Who: acting}
	status, err := c.doActing(WithActing(ctx, a), c.http, "DELETE", "/api/apps/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return 0, err
	}
	if status == http.StatusAccepted {
		if a.Held().Change == 0 {
			return 0, errors.New("the workspace held the forget but did not say under which change")
		}
		return a.Held().Change, nil
	}
	return 0, nil
}
