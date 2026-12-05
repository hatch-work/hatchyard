package obs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"strings"
)

// W3C trace context (https://www.w3.org/TR/trace-context/), parsed by hand.
// A version 00 traceparent is exactly 55 characters:
// "00-" + 32 hex trace ID + "-" + 16 hex parent ID + "-" + 2 hex flags.
const traceparentLen = 55

type traceKey struct{}
type attrsKey struct{}

// NewTraceID returns a random trace ID: 32 lower-case hex digits, never all zeros.
func NewTraceID() string {
	return randomHex(16)
}

func randomHex(n int) string {
	b := make([]byte, n)
	for {
		rand.Read(b) // crypto/rand.Read never returns an error
		for _, c := range b {
			if c != 0 {
				return hex.EncodeToString(b)
			}
		}
	}
}

// ParseTraceparent returns the trace ID from a W3C traceparent header. It
// accepts only well-formed version 00-style headers of exactly 55 characters;
// anything else (wrong length, upper case, all-zero IDs, version ff) is
// rejected so the caller starts a fresh trace instead of echoing it.
func ParseTraceparent(h string) (traceID string, ok bool) {
	if len(h) != traceparentLen {
		return "", false
	}
	parts := strings.Split(h, "-")
	if len(parts) != 4 {
		return "", false
	}
	version, trace, parent, flags := parts[0], parts[1], parts[2], parts[3]
	if !isLowerHex(version, 2) || version == "ff" ||
		!isLowerHex(trace, 32) || isZeros(trace) ||
		!isLowerHex(parent, 16) || isZeros(parent) ||
		!isLowerHex(flags, 2) {
		return "", false
	}
	return trace, true
}

// Traceparent builds a W3C traceparent header for traceID: version 00, a
// random parent span ID, and flags 01 (sampled).
func Traceparent(traceID string) string {
	return "00-" + traceID + "-" + randomHex(8) + "-01"
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isZeros(s string) bool {
	return strings.Trim(s, "0") == ""
}

// WithTrace returns a context that carries traceID.
func WithTrace(ctx context.Context, traceID string) context.Context {
	return context.WithValue(ctx, traceKey{}, traceID)
}

// TraceID returns the trace ID carried by ctx, or "".
func TraceID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(traceKey{}).(string)
	return id
}

// WithAttrs returns a context whose log records carry attrs, such as
// install_id and account_id. It adds to any attrs already in ctx.
func WithAttrs(ctx context.Context, attrs ...slog.Attr) context.Context {
	prev := ctxAttrs(ctx)
	all := make([]slog.Attr, 0, len(prev)+len(attrs))
	all = append(all, prev...)
	all = append(all, attrs...)
	return context.WithValue(ctx, attrsKey{}, all)
}

func ctxAttrs(ctx context.Context) []slog.Attr {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(attrsKey{}).([]slog.Attr)
	return a
}
