package client

import (
	"context"
	"net/http"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// Problems lists the gateway's health check problems: those open now,
// oldest first, then those cleared in the last day (operator key). For
// operators only: never show them to a customer.
func (c *Client) Problems(ctx context.Context) ([]gateway.Problem, error) {
	var out []gateway.Problem
	err := c.do(ctx, http.MethodGet, "/api/health/problems", nil, &out)
	return out, err
}
