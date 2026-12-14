package client

import (
	"context"
	"net/http"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// AppHealth reads whether an app's public address answers, as the
// gateway's uptime probe last saw it (also App.Health on every app read).
// Observer keys may read it.
func (c *Client) AppHealth(ctx context.Context, id string) (gateway.AppHealth, error) {
	var out gateway.AppHealth
	err := c.do(ctx, http.MethodGet, "/api/apps/"+url.PathEscape(id)+"/health", nil, &out)
	return out, err
}

// Incidents reads the times apps' addresses were not answering, newest
// first: of the app with id appID when it is not "", and only the open
// ones with openOnly. Observer keys may read them.
func (c *Client) Incidents(ctx context.Context, appID string, openOnly bool) ([]gateway.Incident, error) {
	q := url.Values{}
	if appID != "" {
		q.Set("app", appID)
	}
	if openOnly {
		q.Set("open", "true")
	}
	path := "/api/incidents"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out []gateway.Incident
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}
