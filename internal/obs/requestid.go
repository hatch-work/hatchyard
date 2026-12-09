package obs

import (
	"context"
	"net/http"
)

// RequestIDHeader carries a request ID between the console, the gateway,
// the agent and the tools the gateway calls.
const RequestIDHeader = "X-Request-ID"

type requestIDKey struct{}

// NewRequestID returns a random request ID: 16 lower-case hex digits.
func NewRequestID() string {
	return randomHex(8)
}

// ValidRequestID reports whether s is a request ID this code accepts:
// exactly 16 lower-case hex digits. Anything else is ignored, never echoed
// or logged.
func ValidRequestID(s string) bool {
	return isLowerHex(s, 16)
}

// WithRequestID returns a context that carries id; every log line written
// with it carries request_id. An invalid id is left out.
func WithRequestID(ctx context.Context, id string) context.Context {
	if !ValidRequestID(id) {
		return ctx
	}
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the request ID carried by ctx, or "".
func RequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// SetRequestHeader sends the request ID of req's context, when it has one,
// as X-Request-ID, so the other side's lines can be matched with ours.
func SetRequestHeader(req *http.Request) {
	if id := RequestID(req.Context()); id != "" {
		req.Header.Set(RequestIDHeader, id)
	}
}
