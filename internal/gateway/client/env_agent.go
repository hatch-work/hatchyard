package client

// The agent's side of the environment (agent key only): what to write and
// check, one version's values, and what it wrote or found.

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// EnvWork is every component with variables on the box, and the key their
// macs are checked with, with GET /api/env/work. With wait, the gateway
// holds the answer until a save waits to be written, or wait passes.
func (c *Client) EnvWork(ctx context.Context, wait time.Duration) (gateway.EnvWork, error) {
	h := c.http
	if h.Timeout != 0 && h.Timeout < wait+15*time.Second {
		cp := *h
		cp.Timeout = wait + 15*time.Second
		h = &cp
	}
	path := "/api/env/work"
	if wait > 0 {
		path += "?wait=" + url.QueryEscape(wait.String())
	}
	var out gateway.EnvWork
	_, err := c.doWith(ctx, h, http.MethodGet, path, nil, &out)
	return out, err
}

// AppEnvValues is one saved version of a component's variables, as the
// agent writes them, with GET /api/apps/{id}/env/values.
func (c *Client) AppEnvValues(ctx context.Context, app, component string, version int) (gateway.EnvValues, error) {
	var out gateway.EnvValues
	err := c.do(ctx, http.MethodGet, envPath(app, component, "/values")+"&version="+strconv.Itoa(version), nil, &out)
	return out, err
}

// ReportAppEnv tells the gateway what the agent wrote or found for one
// component, with POST /api/apps/{id}/env/report.
func (c *Client) ReportAppEnv(ctx context.Context, app string, r gateway.EnvReport) error {
	return c.do(ctx, http.MethodPost, "/api/apps/"+url.PathEscape(app)+"/env/report", r, nil)
}
