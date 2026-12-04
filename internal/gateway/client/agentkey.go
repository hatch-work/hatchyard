package client

import (
	"context"
	"net/url"
)

// AgentKeyActive asks whether the key with this SHA-256 is the gateway's
// live agent key. Only the hash is sent.
func (c *Client) AgentKeyActive(ctx context.Context, sha256 string) (bool, error) {
	var out struct {
		Active bool `json:"active"`
	}
	err := c.do(ctx, "GET", "/api/agent-key?sha256="+url.QueryEscape(sha256), nil, &out)
	return out.Active, err
}
