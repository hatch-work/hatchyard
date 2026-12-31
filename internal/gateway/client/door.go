package client

// The front door of private apps (gateway/door.go): the door client the
// console pushes, and who may open an app.

import (
	"context"
	"net/http"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// SetDoorClient sets the gateway's door client with PUT
// /api/admin/door-client (an operator key): the console's OAuth client
// for this server's front door, its secret, the console's issuer, the
// team and the console's id for this server. The gateway seals the secret
// and never shows it again. A client that does not pass the gateway's
// checks is refused with 400; a gateway without a master key, or in IP
// mode, with 409. A gateway older than the route answers 404
// (ErrNotFound).
func (c *Client) SetDoorClient(ctx context.Context, in gateway.DoorClientInput) (gateway.DoorClientView, error) {
	var out gateway.DoorClientView
	err := c.do(ctx, http.MethodPut, "/api/admin/door-client", in, &out)
	return out, err
}

// ACMECredential has the gateway ask its console for a new ACME
// credential with POST /api/admin/acme-credential (an operator key), for
// wildcard certificates through the console. The console drops the
// server's earlier credential at once. A gateway with no door client
// answers 409, a console refusal 502; a gateway older than the route
// answers 404 (ErrNotFound).
func (c *Client) ACMECredential(ctx context.Context) (gateway.ACMECredential, error) {
	var out gateway.ACMECredential
	err := c.do(ctx, http.MethodPost, "/api/admin/acme-credential", nil, &out)
	return out, err
}

// DoorClient reads the gateway's door client, without its secret; Set is
// false when none is set. A gateway older than the route answers 404
// (ErrNotFound).
func (c *Client) DoorClient(ctx context.Context) (gateway.DoorClientView, error) {
	var out gateway.DoorClientView
	err := c.do(ctx, http.MethodGet, "/api/admin/door-client", nil, &out)
	return out, err
}

// ClearDoorClient clears the gateway's door client: every door session
// ends, and private apps refuse their visitors until a client is set
// again.
func (c *Client) ClearDoorClient(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, "/api/admin/door-client", nil, nil)
}

// SetAppAccess sets who may open an app with PATCH /api/apps/{id}: access
// gateway.AccessAnyone or gateway.AccessMembers (nil keeps it), and the
// account ids of the members listed (nil keeps the list). It keeps the
// app's member scope: use SetAppMemberAccess to set it.
func (c *Client) SetAppAccess(ctx context.Context, id string, access *string, members *[]int64) (gateway.AppPatched, error) {
	return c.SetAppMemberAccess(ctx, id, access, nil, members)
}

// SetAppMemberAccess sets who may open an app with PATCH /api/apps/{id}:
// access gateway.AccessAnyone or gateway.AccessMembers, scope
// gateway.MemberScopeTeam (everyone on the team) or
// gateway.MemberScopeListed (only the members listed; none listed: team
// admins only), and the account ids listed. Each nil keeps what the app
// has. Changing only the scope or the list applies at once, even while
// the app is stopped; changing access deploys the app again, and is
// refused with 409 while it is stopped (reason app_stopped) or, for
// members, while the server has no door client (reason no_door). The
// answer's Applies says when it applies (gateway.AllowApplies*), Note the
// same in a sentence. A gateway from before this answers without access:
// check App.Access != "" (and !App.AccessFixed) on a read first.
func (c *Client) SetAppMemberAccess(ctx context.Context, id string, access, scope *string, members *[]int64) (gateway.AppPatched, error) {
	in := struct {
		Access      *string  `json:"access,omitempty"`
		MemberScope *string  `json:"member_scope,omitempty"`
		Members     *[]int64 `json:"members,omitempty"`
	}{access, scope, members}
	if members != nil && *members == nil {
		empty := []int64{}
		in.Members = &empty
	}
	var out gateway.AppPatched
	err := c.act(ctx, "PATCH", "/api/apps/"+url.PathEscape(id), in, &out)
	return out, err
}

// AddAppMembers puts account ids on an app's list of members with PATCH
// /api/apps/{id} {"members_add": ids}: added to the list as it is when
// the gateway saves it, so a change made at the same time is kept. The
// app's member scope and access stay as they are.
func (c *Client) AddAppMembers(ctx context.Context, id string, ids []int64) (gateway.AppPatched, error) {
	return c.editAppMembers(ctx, id, "members_add", ids)
}

// RemoveAppMembers takes account ids off an app's list of members with
// PATCH /api/apps/{id} {"members_remove": ids}, against the list as it is
// when saved. With member scope "listed", taking off the last person
// leaves team admins only.
func (c *Client) RemoveAppMembers(ctx context.Context, id string, ids []int64) (gateway.AppPatched, error) {
	return c.editAppMembers(ctx, id, "members_remove", ids)
}

func (c *Client) editAppMembers(ctx context.Context, id, field string, ids []int64) (gateway.AppPatched, error) {
	if ids == nil {
		ids = []int64{}
	}
	var out gateway.AppPatched
	err := c.act(ctx, "PATCH", "/api/apps/"+url.PathEscape(id), map[string][]int64{field: ids}, &out)
	return out, err
}
