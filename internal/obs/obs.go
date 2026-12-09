// Package obs sets up logging for the console, the gateway and the agent:
// structured lines with secrets hidden, trace IDs carried in a context, the
// last Error records kept in memory, and optional error reporting to Sentry.
package obs

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"os"

	"github.com/getsentry/sentry-go"
)

// Options configures Setup.
type Options struct {
	Component string // console, gateway or agent
	Version   string // the release, cli.Version
	Env       string // production, staging or dev
	DSN       string // Sentry DSN; empty means nothing is sent
	Format    string // json or text
	Out       io.Writer

	// Transport replaces the Sentry transport. Tests only.
	Transport sentry.Transport
}

// OptionsFromEnv reads HATCHYARD_SENTRY_DSN, HATCHYARD_ENV (production,
// staging or dev; default production) and HATCHYARD_LOG_FORMAT (json or
// text; default json, or text when out is a terminal).
func OptionsFromEnv(component, version string, out io.Writer) Options {
	env := os.Getenv("HATCHYARD_ENV")
	switch env {
	case "production", "staging", "dev":
	default:
		env = "production"
	}
	format := os.Getenv("HATCHYARD_LOG_FORMAT")
	switch format {
	case "json", "text":
	default:
		format = defaultFormat(out)
	}
	return Options{
		Component: component,
		Version:   version,
		Env:       env,
		DSN:       os.Getenv("HATCHYARD_SENTRY_DSN"),
		Format:    format,
		Out:       out,
	}
}

func defaultFormat(out io.Writer) string {
	if f, ok := out.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			return "text"
		}
	}
	return "json"
}

// Setup builds the logger (format, then redaction, then the ring of recent
// errors, then Sentry), makes it the slog default and returns it. shutdown
// sends what Sentry has queued, waiting at most 2s.
func Setup(o Options) (logger *slog.Logger, shutdown func()) {
	if o.Out == nil {
		o.Out = os.Stderr
	}
	if o.Format == "" {
		o.Format = defaultFormat(o.Out)
	}
	if o.Env == "" {
		o.Env = "production"
	}

	hopts := &slog.HandlerOptions{Level: slog.LevelInfo}
	var base slog.Handler
	if o.Format == "text" {
		base = slog.NewTextHandler(o.Out, hopts)
	} else {
		base = slog.NewJSONHandler(o.Out, hopts)
	}
	base = base.WithAttrs([]slog.Attr{
		slog.String("component", o.Component),
		slog.String("version", o.Version),
	})

	r := &ring{}
	currentRing.Store(r)
	logs := newLogRing(logRingSize)
	currentLogs.Store(logs)
	s, sinkErr := newSink(o)
	currentSink.Store(s)

	logger = slog.New(&handler{base: base, inner: base, ring: r, logs: logs, sink: s, component: o.Component})
	slog.SetDefault(logger)
	if sinkErr != nil {
		// The error text is not logged: it may quote the DSN.
		logger.Warn("error reporting is off: HATCHYARD_SENTRY_DSN is not a valid Sentry DSN")
	}

	return logger, func() {
		if s != nil {
			s.shutdown()
			currentSink.CompareAndSwap(s, nil)
		}
	}
}

// NewRedactHandler wraps h with the same rules as Setup's logger: secret
// attrs and secret-looking runs are hidden, and the context's trace ID and
// attrs are added. Unlike Setup it changes no global state: records are not
// kept for Recent and nothing is sent to Sentry.
func NewRedactHandler(h slog.Handler) slog.Handler {
	return &handler{base: h, inner: h}
}

// step is one WithAttrs or WithGroup call, replayed when a record's context
// adds attrs that must sit at the top level.
type step struct {
	group string
	attrs []slog.Attr
}

// handler redacts every record, adds the context's trace_id, request_id
// and attrs, writes it with the format handler, keeps Warn+ records in the
// log ring and Error+ records in the error ring, and sends Error+ records
// to Sentry.
type handler struct {
	base      slog.Handler // format handler with component and version
	inner     slog.Handler // base with steps applied
	steps     []step
	prefix    string            // current group prefix for flattened keys, "a.b."
	pre       map[string]string // flattened, redacted attrs from WithAttrs
	ring      *ring
	logs      *logRing
	sink      *sink
	component string
}

func (h *handler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.base.Enabled(ctx, l)
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	red := redactAttrs(attrs)
	c := *h
	c.steps = append(h.steps[:len(h.steps):len(h.steps)], step{attrs: red})
	c.inner = h.inner.WithAttrs(red)
	c.pre = maps.Clone(h.pre)
	if c.pre == nil {
		c.pre = map[string]string{}
	}
	flatten(c.pre, h.prefix, red)
	return &c
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.steps = append(h.steps[:len(h.steps):len(h.steps)], step{group: name})
	c.inner = h.inner.WithGroup(name)
	c.prefix = h.prefix + name + "."
	return &c
}

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	var top []slog.Attr
	traceID := TraceID(ctx)
	if traceID != "" {
		top = append(top, slog.String("trace_id", traceID))
	}
	fromCtx := redactAttrs(dropShadowed(ctxAttrs(ctx), r, h.prefix))
	requestID := RequestID(ctx)
	if requestID != "" && !hasKey(fromCtx, "request_id") && !recordHas(r, h.prefix, "request_id") {
		top = append(top, slog.String("request_id", requestID))
	}
	top = append(top, fromCtx...)

	out := h.inner
	if len(top) > 0 {
		out = h.base.WithAttrs(top)
		for _, s := range h.steps {
			if s.group != "" {
				out = out.WithGroup(s.group)
			} else {
				out = out.WithAttrs(s.attrs)
			}
		}
	}

	nr := slog.NewRecord(r.Time, r.Level, scrubSecrets(r.Message), r.PC)
	var recAttrs []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		ra := redactAttr(a)
		recAttrs = append(recAttrs, ra)
		return true
	})
	nr.AddAttrs(recAttrs...)
	err := out.Handle(ctx, nr)

	keepWarn := r.Level >= slog.LevelWarn && h.logs != nil
	keepErr := r.Level >= slog.LevelError && (h.ring != nil || h.sink != nil)
	if keepWarn || keepErr {
		flat := map[string]string{}
		if requestID != "" {
			flat["request_id"] = requestID
		}
		flatten(flat, "", fromCtx)
		maps.Copy(flat, h.pre)
		flatten(flat, h.prefix, recAttrs)
		if keepWarn {
			h.logs.add(LogRecord{
				Time:      r.Time,
				Level:     r.Level,
				Component: h.component,
				Message:   nr.Message,
				TraceID:   traceID,
				RequestID: flat["request_id"],
				Attrs:     maps.Clone(flat),
			})
		}
		if !keepErr {
			return err
		}
		if h.ring != nil {
			h.ring.add(Record{
				Time:      r.Time,
				Component: h.component,
				Message:   nr.Message,
				TraceID:   traceID,
				Attrs:     flat,
			})
		}
		if h.sink != nil {
			h.sink.send(h.sink.event(sentry.LevelError, nr.Message, traceID, flat))
		}
	}
	return err
}

// dropShadowed leaves out the context's attrs that the record names
// itself at the top level, so a line never has the same key twice: the
// record's own value wins.
func dropShadowed(fromCtx []slog.Attr, r slog.Record, prefix string) []slog.Attr {
	if len(fromCtx) == 0 || prefix != "" || r.NumAttrs() == 0 {
		return fromCtx
	}
	own := map[string]bool{}
	r.Attrs(func(a slog.Attr) bool {
		own[a.Key] = true
		return true
	})
	out := make([]slog.Attr, 0, len(fromCtx))
	for _, a := range fromCtx {
		if !own[a.Key] {
			out = append(out, a)
		}
	}
	return out
}

// recordHas reports whether the record names key itself at the top level.
func recordHas(r slog.Record, prefix, key string) bool {
	if prefix != "" {
		return false
	}
	found := false
	r.Attrs(func(a slog.Attr) bool {
		found = a.Key == key
		return !found
	})
	return found
}

// hasKey reports whether attrs has a top-level attr named key.
func hasKey(attrs []slog.Attr, key string) bool {
	for _, a := range attrs {
		if a.Key == key {
			return true
		}
	}
	return false
}

// flatten adds attrs to m as strings, with grouped keys joined by dots.
func flatten(m map[string]string, prefix string, attrs []slog.Attr) {
	for _, a := range attrs {
		v := a.Value.Resolve()
		if v.Kind() == slog.KindGroup {
			p := prefix
			if a.Key != "" {
				p = prefix + a.Key + "."
			}
			flatten(m, p, v.Group())
			continue
		}
		if a.Key == "" {
			continue
		}
		m[prefix+a.Key] = v.String()
	}
}
