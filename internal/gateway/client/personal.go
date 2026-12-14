package client

// Personal sign-in and roles inside apps (app accounts, phase 2): each
// member signs in to an app, or to the server's Gitea or Jenkins, as
// themselves, with a role on it. The gateway's shapes are fixed by
// docs/superpowers/specs/2026-12-13-app-accounts-phase2-gateway-shapes.md:
//
//   - PATCH /api/apps/{id} {"roles": {email: role}} sets per-person roles
//     ("team" removes one); it merges, never restarts the app, and an
//     email that is not a team member is refused with 400.
//   - GET /api/apps/{id} adds "roles" (the overrides only),
//     "personal_signin" {available, state, message} and "signin_url"
//     (when the state is "on"): gateway.App has them.
//   - POST /api/apps/{id}/personal-signin {"on": bool} answers 202 with
//     the app, or 409 when the app cannot change now.
//   - The same under /api/bundles/{name} for gitea and jenkins. Those may
//     answer 404 (or 405) until the gateway has them: that is
//     ErrNoPersonalSignIn, "not available yet", not a failure.
//
// gateway.App carries an app's fields; BundleSignInView is the same for a
// building block, which has no type of its own for them yet.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// ErrNoPersonalSignIn is a building block's routes answering 404 or 405:
// the gateway does not have them yet. It is ErrNotFound too.
var ErrNoPersonalSignIn = fmt.Errorf("%w: personal sign-in is not available on this server yet", ErrNotFound)

// BundleSignInView is what a read of a building block says about
// personal sign-in, in the same fields as gateway.App: PersonalSignin is
// nil from a gateway older than it, Roles lists only the people with a
// role of their own, by email, and SigninURL is set only while it is on.
type BundleSignInView struct {
	Roles          map[string]string          `json:"roles"`
	PersonalSignin *gateway.AppPersonalSignin `json:"personal_signin,omitempty"`
	SigninURL      string                     `json:"signin_url,omitempty"`
}

// rolesInput is the body of a role change.
type rolesInput struct {
	Roles map[string]string `json:"roles"`
}

// signInInput is the body of turning personal sign-in on or off.
type signInInput struct {
	On bool `json:"on"`
}

// SetAppRoles sets people's roles on an app with PATCH /api/apps/{id}
// {"roles": {email: role}}. Only the people sent change;
// gateway.AppRoleTeam gives one their team role back. An email that is
// not on the team is refused with 400 and the gateway's plain reason
// (RefusalText). The answer's App.Roles are the roles after it.
func (c *Client) SetAppRoles(ctx context.Context, id string, roles map[string]string) (gateway.AppPatched, error) {
	var out gateway.AppPatched
	err := c.act(ctx, http.MethodPatch, "/api/apps/"+url.PathEscape(id), rolesInput{nonNil(roles)}, &out)
	return out, err
}

// SetPersonalSignIn turns personal sign-in on or off for an app with POST
// /api/apps/{id}/personal-signin {"on": on}. The gateway answers 202 and
// restarts the app for about a minute. It refuses with 409 when the app
// cannot change now (not available, stopped, another change running):
// RefusalText is its plain reason.
func (c *Client) SetPersonalSignIn(ctx context.Context, id string, on bool) error {
	return c.do(ctx, http.MethodPost, "/api/apps/"+url.PathEscape(id)+"/personal-signin", signInInput{on}, nil)
}

// SetBundleRoles is SetAppRoles for a building block (gitea, jenkins),
// with PATCH /api/bundles/{name}. ErrNoPersonalSignIn when the gateway
// does not have the route yet.
func (c *Client) SetBundleRoles(ctx context.Context, name string, roles map[string]string) (BundleSignInView, error) {
	var out BundleSignInView
	err := c.act(ctx, http.MethodPatch, "/api/bundles/"+url.PathEscape(name), rolesInput{nonNil(roles)}, &out)
	return out, notYet(err)
}

// BundleSignIn reads a building block's personal sign-in with GET
// /api/bundles/{name}. ErrNoPersonalSignIn when the gateway does not have
// the route yet, or the block is not installed.
func (c *Client) BundleSignIn(ctx context.Context, name string) (BundleSignInView, error) {
	var out BundleSignInView
	err := c.do(ctx, http.MethodGet, "/api/bundles/"+url.PathEscape(name), nil, &out)
	return out, notYet(err)
}

// SetBundlePersonalSignIn is SetPersonalSignIn for a building block, with
// POST /api/bundles/{name}/personal-signin. ErrNoPersonalSignIn when the
// gateway does not have the route yet.
func (c *Client) SetBundlePersonalSignIn(ctx context.Context, name string, on bool) error {
	return notYet(c.do(ctx, http.MethodPost, "/api/bundles/"+url.PathEscape(name)+"/personal-signin", signInInput{on}, nil))
}

// notYet turns a 404 or 405 from a building block's routes into
// ErrNoPersonalSignIn.
func notYet(err error) error {
	if s := StatusCode(err); s == http.StatusNotFound || s == http.StatusMethodNotAllowed {
		return ErrNoPersonalSignIn
	}
	return err
}

// nonNil sends {} rather than null for no roles.
func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
