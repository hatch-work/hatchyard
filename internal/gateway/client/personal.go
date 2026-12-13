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
//     (when the state is "on").
//   - POST /api/apps/{id}/personal-signin {"on": bool} answers 202 with
//     the app, or 409 when the app cannot change now.
//   - The same under /api/bundles/{name} for gitea and jenkins. Those may
//     answer 404 (or 405) until the gateway has them: that is
//     ErrNoPersonalSignIn, "not available yet", not a failure.
//
// These types live here, not on gateway.App, which belongs to the
// gateway's side.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The states of personal sign-in (PersonalSignIn.State).
const (
	SignInOff        = "off"
	SignInTurningOn  = "turning_on"
	SignInOn         = "on"
	SignInTurningOff = "turning_off"
	SignInFailed     = "failed"
)

// The roles a person may have on an app (SetAppRoles). RoleTeam removes
// the person's own role: they get their team role.
const (
	AppRoleAdmin     = "admin"
	AppRoleDeveloper = "developer"
	AppRoleReader    = "reader"
	AppRoleTeam      = "team"
)

// ErrNoPersonalSignIn is a building block's routes answering 404 or 405:
// the gateway does not have them yet. It is ErrNotFound too.
var ErrNoPersonalSignIn = fmt.Errorf("%w: personal sign-in is not available on this server yet", ErrNotFound)

// PersonalSignIn is personal sign-in's state on an app or a building
// block. Available is false for one that cannot do it. Message is the
// gateway's sentence for a failed change.
type PersonalSignIn struct {
	Available bool   `json:"available"`
	State     string `json:"state"`
	Message   string `json:"message,omitempty"`
}

// AppSignInView is what a read of an app or building block says about
// personal sign-in. PersonalSignIn is nil from a gateway older than it,
// which hides the feature. Roles lists only the people with a role of
// their own, by email. SignInURL is the app's own sign-in address, set
// only while the state is "on".
type AppSignInView struct {
	Roles          map[string]string `json:"roles,omitempty"`
	PersonalSignIn *PersonalSignIn   `json:"personal_signin,omitempty"`
	SignInURL      string            `json:"signin_url,omitempty"`
}

// AppRolesPatched is the answer to SetAppRoles: the app as saved
// (gateway.AppPatched), with its roles.
type AppRolesPatched struct {
	gateway.AppPatched
	Roles map[string]string `json:"roles,omitempty"`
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
// {"roles": {email: role}}. Only the people sent change; AppRoleTeam
// gives one their team role back. An email that is not on the team is
// refused with 400 and the gateway's plain reason (RefusalText).
func (c *Client) SetAppRoles(ctx context.Context, id string, roles map[string]string) (AppRolesPatched, error) {
	var out AppRolesPatched
	err := c.do(ctx, http.MethodPatch, "/api/apps/"+url.PathEscape(id), rolesInput{nonNil(roles)}, &out)
	return out, err
}

// AppSignIn reads an app's roles, personal sign-in and sign-in address
// with GET /api/apps/{id}. ErrNotFound when there is no such app.
func (c *Client) AppSignIn(ctx context.Context, id string) (AppSignInView, error) {
	var out AppSignInView
	err := c.do(ctx, http.MethodGet, "/api/apps/"+url.PathEscape(id), nil, &out)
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
func (c *Client) SetBundleRoles(ctx context.Context, name string, roles map[string]string) (AppSignInView, error) {
	var out AppSignInView
	err := c.do(ctx, http.MethodPatch, "/api/bundles/"+url.PathEscape(name), rolesInput{nonNil(roles)}, &out)
	return out, notYet(err)
}

// BundleSignIn is AppSignIn for a building block, with GET
// /api/bundles/{name}. ErrNoPersonalSignIn when the gateway does not have
// the route yet, or the block is not installed.
func (c *Client) BundleSignIn(ctx context.Context, name string) (AppSignInView, error) {
	var out AppSignInView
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

// SignInBusy reports whether a personal sign-in state is a change on its
// way (turning on or off).
func SignInBusy(state string) bool { return state == SignInTurningOn || state == SignInTurningOff }
