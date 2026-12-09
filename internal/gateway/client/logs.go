package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// RecentLogs lists the gateway's recent lines, newest first (operator
// key): level is "error" (the default when empty) or "warn" (warnings
// and errors), limit 1 to 500 (0 means the gateway's default, 100). For
// operators only: never show them to a customer.
func (c *Client) RecentLogs(ctx context.Context, level string, limit int) ([]gateway.LogEntry, error) {
	q := url.Values{}
	if level != "" {
		q.Set("level", level)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/api/logs/recent"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out []gateway.LogEntry
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}
