// Package model holds the types the gateway packages share. It is a leaf:
// it imports nothing of Hatchyard, so store and gateway can both depend on it
// without a cycle. Package gateway re-exports every name as an alias.
package model

import (
	"context"
	"encoding/json"
	"fmt"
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

// Executor runs tools whose Upstream has its Kind. The gateway resolves the
// secret named by upstream "auth.secret" and passes its plaintext; it sets the
// call deadline on ctx. A non-2xx answer is returned as *UpstreamError with the
// body already truncated and free of the secret; a deadline is returned as
// context.DeadlineExceeded so the audit row can tell the two apart.
type Executor interface {
	Kind() string
	Invoke(ctx context.Context, upstream json.RawMessage, secret string, args json.RawMessage) (json.RawMessage, error)
}

// UpstreamError is a tool API answering with a failure status.
type UpstreamError struct {
	Status int
	Body   string // at most 500 characters, secrets removed
}

func (e *UpstreamError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("the tool answered with status %d", e.Status)
	}
	return fmt.Sprintf("the tool answered with status %d: %s", e.Status, e.Body)
}

// IsOperator reports whether the key carries the operator grant, which opens
// the operator API and gives no tool access.
func (k Key) IsOperator() bool {
	for _, g := range k.Grants {
		if g == "operator" {
			return true
		}
	}
	return false
}
