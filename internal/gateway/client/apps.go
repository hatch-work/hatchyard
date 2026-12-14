package client

import (
	"context"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// CreateApp records an app; nothing is deployed until a recipe request is
// queued for it. A name in use is ErrConflict.
func (c *Client) CreateApp(ctx context.Context, in gateway.AppInput) (gateway.App, error) {
	var out gateway.App
	err := c.do(ctx, "POST", "/api/apps", in, &out)
	return out, err
}

// CheckRoom asks whether new apps fit on the server together, before any
// is recorded: nil when they do, a refusal (409, gateway.PlainRefusal)
// when they do not. A gateway from before room checks answers 404 or 405
// (StatusCode).
func (c *Client) CheckRoom(ctx context.Context, in gateway.RoomInput) error {
	return c.do(ctx, "POST", "/api/apps/room", in, nil)
}

// ListApps lists the apps by name.
func (c *Client) ListApps(ctx context.Context) ([]gateway.App, error) {
	var out []gateway.App
	err := c.do(ctx, "GET", "/api/apps", nil, &out)
	return out, err
}

// App reads one app by id; ErrNotFound when there is none.
func (c *Client) App(ctx context.Context, id string) (gateway.App, error) {
	var out gateway.App
	err := c.do(ctx, "GET", "/api/apps/"+url.PathEscape(id), nil, &out)
	return out, err
}

// DeleteApp forgets an app that is new or removed, with its values.
func (c *Client) DeleteApp(ctx context.Context, id string) error {
	return c.act(ctx, "DELETE", "/api/apps/"+url.PathEscape(id), nil, nil)
}

// SetAppExtraHosts replaces an app's domains of its own; the next deploy
// applies them.
func (c *Client) SetAppExtraHosts(ctx context.Context, id string, hosts []string) (gateway.App, error) {
	var out gateway.App
	if hosts == nil {
		hosts = []string{}
	}
	err := c.act(ctx, "PUT", "/api/apps/"+url.PathEscape(id)+"/extra-hosts", gateway.AppHostsInput{ExtraHosts: hosts}, &out)
	return out, err
}

// WakeApp starts a sleeping app now; it is a no-op for an app that runs.
func (c *Client) WakeApp(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/api/apps/"+url.PathEscape(id)+"/wake", nil, nil)
}

// RestartApp replaces a running app's pods; the app keeps running. A
// refusal (409) carries a reason (Reason): gateway.ReasonNotRunning,
// gateway.ReasonBusy.
func (c *Client) RestartApp(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/api/apps/"+url.PathEscape(id)+"/restart", nil, nil)
}

// StopApp stops a running (or sleeping) app until StartApp: its state
// becomes "stopped". A refusal (409) carries a reason (Reason):
// gateway.ReasonBlockInUse, with the apps that use it in UsedBy;
// gateway.ReasonNotRunning; gateway.ReasonBusy; gateway.ReasonCannotStop.
func (c *Client) StopApp(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/api/apps/"+url.PathEscape(id)+"/stop", nil, nil)
}

// StartApp starts a stopped app again; it is a no-op for an app that
// runs. A refusal (409) carries gateway.ReasonNotStopped.
func (c *Client) StartApp(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/api/apps/"+url.PathEscape(id)+"/start", nil, nil)
}

// SetAppSleep sets how long an app may go without a request before it
// sleeps: a time such as "30m" or "2h", "never", or "" to go back to its
// recipe's value.
func (c *Client) SetAppSleep(ctx context.Context, id, sleep string) error {
	return c.act(ctx, "PATCH", "/api/apps/"+url.PathEscape(id), struct {
		Sleep string `json:"sleep"`
	}{sleep}, nil)
}

// UpgradeApp queues the upgrade of an app to the newer revision of its
// recipe built into the gateway. in.To and in.SHA256, when set, are what
// the caller expects to get; the gateway refuses when its revision is not
// that one, or is not newer than the app's. The record moves to the new
// revision once the agent reports the upgrade done.
func (c *Client) UpgradeApp(ctx context.Context, id string, in gateway.AppUpgradeInput) (gateway.AppUpgrade, error) {
	var out gateway.AppUpgrade
	err := c.act(ctx, "POST", "/api/apps/"+url.PathEscape(id)+"/upgrade", in, &out)
	return out, err
}

// PutAppCredential stores one credential field ("<need>.<field>") for an
// app. The gateway never gives it back to an operator key.
func (c *Client) PutAppCredential(ctx context.Context, id, name string, value []byte) error {
	return c.act(ctx, "PUT", "/api/apps/"+url.PathEscape(id)+"/secrets/"+url.PathEscape(name), map[string]string{"value": string(value)}, nil)
}

// DeleteAppCredential removes one credential field of an app.
func (c *Client) DeleteAppCredential(ctx context.Context, id, name string) error {
	return c.act(ctx, "DELETE", "/api/apps/"+url.PathEscape(id)+"/secrets/"+url.PathEscape(name), nil, nil)
}

// AppSecrets reads every value kept for an app. Only the agent key may.
func (c *Client) AppSecrets(ctx context.Context, id string) (gateway.AppSecrets, error) {
	var out gateway.AppSecrets
	err := c.do(ctx, "GET", "/api/apps/"+url.PathEscape(id)+"/secrets", nil, &out)
	return out, err
}

// PutAppGenerated keeps a value the agent generated for an app
// ("<app>.<secret>"). Only the agent key may.
func (c *Client) PutAppGenerated(ctx context.Context, id, name string, value []byte) error {
	return c.do(ctx, "PUT", "/api/apps/"+url.PathEscape(id)+"/generated/"+url.PathEscape(name), map[string]string{"value": string(value)}, nil)
}

// ReportApp sends an app's state. Only the agent key may.
func (c *Client) ReportApp(ctx context.Context, id string, st gateway.AppStatus) (gateway.App, error) {
	var out gateway.App
	err := c.do(ctx, "POST", "/api/apps/"+url.PathEscape(id)+"/status", st, &out)
	return out, err
}

// PutAppOutput keeps an output of an app's bootstrap ("<app>.<output>").
// Only the agent key may.
func (c *Client) PutAppOutput(ctx context.Context, id, name string, value []byte) error {
	return c.do(ctx, "PUT", "/api/apps/"+url.PathEscape(id)+"/outputs/"+url.PathEscape(name), map[string]string{"value": string(value)}, nil)
}

// RevealAppLogin reads an app's admin login with the reveal token its
// create answer carried. The gateway gives it once; after that the answer
// is an error with status 410 (Gone).
func (c *Client) RevealAppLogin(ctx context.Context, id, token string) (gateway.AppLogin, error) {
	var out gateway.AppLogin
	err := c.do(ctx, "POST", "/api/apps/"+url.PathEscape(id)+"/login/reveal", map[string]string{"token": token}, &out)
	return out, err
}

// CreateSetupSession asks for a private link to a manual app's own setup
// page, for the person named by (gateway/setup.go). The link is good for
// 30 minutes and is meant for that person's browser only.
// token is the app's setup token from its create answer.
func (c *Client) CreateSetupSession(ctx context.Context, id, token, by string) (gateway.SetupSession, error) {
	var out gateway.SetupSession
	err := c.do(ctx, "POST", "/api/apps/"+url.PathEscape(id)+"/setup-session", gateway.SetupSessionInput{By: by, Token: token}, &out)
	return out, err
}

// SetupSession is the stack's live setup session (at most one, for any
// app), without its link; an error with status 404 when there is none.
func (c *Client) SetupSession(ctx context.Context) (gateway.SetupSession, error) {
	var out gateway.SetupSession
	err := c.do(ctx, "GET", "/api/setup-session", nil, &out)
	return out, err
}

// SetAppAllow sets who can reach an app: mode gateway.AllowAnyone (from
// must be empty) or gateway.AllowNetworks with the networks in from (none
// means nobody yet). The gateway checks the list, saves it and deploys the
// app again to apply it. The answer's Applies says when it applies
// (gateway.AllowApplies*), Note the same in a sentence. A gateway from
// before this answers without allow_mode: check App.AllowMode != "" (and
// !App.AllowFixed) on a read first.
func (c *Client) SetAppAllow(ctx context.Context, id, mode string, from []gateway.AllowEntry) (gateway.AppPatched, error) {
	if from == nil {
		from = []gateway.AllowEntry{}
	}
	var out gateway.AppPatched
	err := c.act(ctx, "PATCH", "/api/apps/"+url.PathEscape(id), struct {
		Mode string               `json:"allow_mode"`
		From []gateway.AllowEntry `json:"allow_from"`
	}{mode, from}, &out)
	return out, err
}
