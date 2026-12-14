package client

// Environment: the settings and secrets of an app's built components
// (/api/apps/{id}/env), and the team's settings the console sends
// (/api/team-settings). A save made from an older version is refused with
// 409 {"error": "stale", "have": N} (StaleHave); a refused name or value
// with 400 and a plain sentence naming the variable, which is the error's
// text.

import (
	"context"
	"net/http"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// envPath is the route of one component's environment, with what follows
// /env (""; "/versions", "/use", "/wire").
func envPath(app, component, rest string) string {
	return "/api/apps/" + url.PathEscape(app) + "/env" + rest + "?component=" + url.QueryEscape(component)
}

// AppEnv reads one built component's environment with GET
// /api/apps/{id}/env?component=: names, secret flags and plain values,
// never a secret's value.
func (c *Client) AppEnv(ctx context.Context, app, component string) (gateway.AppEnv, error) {
	var out gateway.AppEnv
	err := c.do(ctx, http.MethodGet, envPath(app, component, ""), nil, &out)
	return out, err
}

// PatchAppEnv saves a change to one component's environment with PATCH
// /api/apps/{id}/env?component= and answers the environment as saved.
// p.BaseVersion is the version the change was made from: another save
// since is refused as stale (StaleHave).
func (c *Client) PatchAppEnv(ctx context.Context, app, component string, p gateway.EnvPatch) (gateway.AppEnv, error) {
	var out gateway.AppEnv
	err := c.act(ctx, http.MethodPatch, envPath(app, component, ""), p, &out)
	return out, err
}

// AppEnvVersions is one component's history with GET
// /api/apps/{id}/env/versions?component=, newest first.
func (c *Client) AppEnvVersions(ctx context.Context, app, component string) ([]gateway.EnvVersion, error) {
	var out []gateway.EnvVersion
	err := c.do(ctx, http.MethodGet, envPath(app, component, "/versions"), nil, &out)
	return out, err
}

// UseAppEnvVersion saves an earlier version's content again, as a new
// version, with POST /api/apps/{id}/env/use?component= {version,
// requested_by}.
func (c *Client) UseAppEnvVersion(ctx context.Context, app, component string, version int, requestedBy string) (gateway.AppEnv, error) {
	in := struct {
		Version     int    `json:"version"`
		RequestedBy string `json:"requested_by,omitempty"`
	}{version, requestedBy}
	var out gateway.AppEnv
	err := c.act(ctx, http.MethodPost, envPath(app, component, "/use"), in, &out)
	return out, err
}

// WireAppEnv puts back the line in the component's deploy file that loads
// its environment, with POST /api/apps/{id}/env/wire?component=
// {requested_by}: a commit to the team's repository, as the person on ctx
// (acting).
func (c *Client) WireAppEnv(ctx context.Context, app, component, requestedBy string) error {
	in := struct {
		RequestedBy string `json:"requested_by,omitempty"`
	}{requestedBy}
	return c.act(ctx, http.MethodPost, envPath(app, component, "/wire"), in, nil)
}

// PutTeamSettings sends the team's settings, whole, with PUT
// /api/team-settings. A version below the gateway's, or the same version
// with other content, is refused as stale (StaleHave); unknown settings
// with 400. A gateway older than the route answers 404 (ErrNotFound).
func (c *Client) PutTeamSettings(ctx context.Context, s gateway.TeamSettings) (gateway.TeamSettings, error) {
	var out gateway.TeamSettings
	err := c.do(ctx, http.MethodPut, "/api/team-settings", s, &out)
	return out, err
}

// GetTeamSettings reads the team's settings the gateway holds with GET
// /api/team-settings.
func (c *Client) GetTeamSettings(ctx context.Context) (gateway.TeamSettings, error) {
	var out gateway.TeamSettings
	err := c.do(ctx, http.MethodGet, "/api/team-settings", nil, &out)
	return out, err
}
