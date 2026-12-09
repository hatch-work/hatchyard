package obs

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"time"
)

// maxStack caps the stack trace a panic line carries.
const maxStack = 8 << 10

// restartPause is how long KeepRunning waits before it starts a job again
// after a panic. Tests shorten it.
var restartPause = 10 * time.Second

// LogPanic writes one Error line for a panic recovered in what: the
// request or job's IDs from ctx, and the stack. The panic's value is
// named only by its type, unless it is a runtime error (an index out of
// range, a nil pointer): other values may hold anything.
func LogPanic(ctx context.Context, what string, v any) {
	stack := debug.Stack()
	if len(stack) > maxStack {
		stack = stack[:maxStack]
	}
	desc := fmt.Sprintf("a value of type %T", v)
	if re, ok := v.(runtime.Error); ok {
		desc = re.Error()
	}
	slog.Default().ErrorContext(ctx, what+" failed unexpectedly", "kind", "panic", "panic", desc, "stack", string(stack))
}

// Safely runs fn and turns a panic in it into one Error line with the
// stack (LogPanic), so one bad tick does not stop the process. It reports
// whether fn panicked.
func Safely(ctx context.Context, what string, fn func()) (panicked bool) {
	defer func() {
		if v := recover(); v != nil {
			panicked = true
			LogPanic(ctx, what, v)
		}
	}()
	fn()
	return false
}

// KeepRunning runs fn until ctx ends. When fn panics the panic is logged
// (Safely) and fn is started again after a pause; when it returns on its
// own, KeepRunning returns too.
func KeepRunning(ctx context.Context, what string, fn func(context.Context)) {
	for {
		if !Safely(ctx, what, func() { fn(ctx) }) || ctx.Err() != nil {
			return
		}
		t := time.NewTimer(restartPause)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		slog.Default().WarnContext(ctx, what+" started again after it failed unexpectedly", "kind", "panic")
	}
}
