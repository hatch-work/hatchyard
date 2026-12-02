// Package gateway is the Hatchyard gateway: client keys, grants, an audit log,
// an encrypted secret store, a registry of bundles and tools, the MCP endpoint
// and the operator API. This file holds the types the other packages share.
package gateway

import (
	"encoding/json"
	"time"
)

// Tool is one MCP tool exposed by a bundle. Its name is "<bundle>.<snake_case>".
// Either Handler runs in-process (bundles built into the binary and tests) or
// Upstream describes how an Executor reaches the tool's API.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	// Upstream is raw JSON with a required "kind" field; the executor
	// registered for that kind interprets the rest. Optional "auth": {"secret":
	// "<name>", ...} names the bundle secret the gateway resolves for the call.
	Upstream json.RawMessage `json:"upstream,omitempty"`
	// Handler, when set, runs the tool in-process; it is never stored.
	Handler func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) `json:"-"`
}

// HandlerContext is what an in-process tool gets. It is a plain alias so test
// bundles need no import beyond this package.
type HandlerContext = interface{ Done() <-chan struct{} }

// Bundle is a registered bundle: its tools and the scopes a key can be granted.
// Every scope lists tool names; every tool must appear in at least one scope.
type Bundle struct {
	Name     string              `json:"name"`
	Revision int                 `json:"revision,omitempty"`
	Tools    []Tool              `json:"tools"`
	Scopes   map[string][]string `json:"scopes"`
}

// Key is a client key as stored: never the plain key, only its hash.
type Key struct {
	ID         int64     `json:"-"`
	Name       string    `json:"name"`
	Grants     []string  `json:"grants"` // "<bundle>:<scope>" or "operator"
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitempty"`
	Revoked    bool      `json:"revoked"`
}

// Status is the outcome of one audited call.
type Status string

const (
	StatusOK              Status = "ok"
	StatusRefused         Status = "refused"
	StatusUnauthenticated Status = "unauthenticated"
	StatusRevoked         Status = "revoked"
	StatusRateLimited     Status = "rate_limited"
	StatusUpstreamError   Status = "upstream_error"
	StatusUpstreamTimeout Status = "upstream_timeout"
	StatusHandlerError    Status = "handler_error"
	StatusNotFound        Status = "not_found"
)

// Call is one audit row. ArgsSummary is already redacted and truncated.
type Call struct {
	ID          int64     `json:"id,omitempty"`
	At          time.Time `json:"at"`
	KeyName     string    `json:"key_name"`
	Tool        string    `json:"tool"`
	ArgsSummary string    `json:"args_summary,omitempty"`
	Status      Status    `json:"status"`
	Error       string    `json:"error,omitempty"`
	DurationMS  int64     `json:"duration_ms"`
}

// CallFilter narrows ListCalls. Zero values mean "any". Results are newest first.
type CallFilter struct {
	KeyName string
	Since   time.Time
	Limit   int
}
