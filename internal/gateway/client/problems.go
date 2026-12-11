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

// ReportDataConnections sends the agent's count of the shared database
// instances' connections, for the health check (agent key).
func (c *Client) ReportDataConnections(ctx context.Context, rep gateway.DataConnectionsReport) error {
	return c.do(ctx, http.MethodPost, "/api/health/data-connections", rep, nil)
}

// ReportDataDisk sends the agent's look at the server's data disk, for the
// health check (agent key).
func (c *Client) ReportDataDisk(ctx context.Context, rep gateway.DataDiskReport) error {
	return c.do(ctx, http.MethodPost, "/api/health/data-disk", rep, nil)
}
