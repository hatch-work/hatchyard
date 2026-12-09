package obs

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getsentry/sentry-go"
)

const (
	// sentryQueueSize bounds the events waiting to be sent. When it is full,
	// new events are dropped rather than slowing the caller down.
	sentryQueueSize = 100
	// flushTimeout caps how long shutdown waits for Sentry.
	flushTimeout = 2 * time.Second
)

// sink sends events to Sentry from its own goroutine, so a slow or
// unreachable Sentry never blocks a log call.
type sink struct {
	client    *sentry.Client
	component string
	queue     chan *sentry.Event
	stop      chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
}

// currentSink is the sink of the most recent Setup, or nil without a DSN.
var currentSink atomic.Pointer[sink]

// newSink returns nil, nil when o.DSN is empty: nothing is ever sent.
func newSink(o Options) (*sink, error) {
	if o.DSN == "" {
		return nil, nil
	}
	serverName := o.Component
	if serverName == "" {
		serverName = "hatchyard" // sentry-go would use the machine's hostname
	}
	client, err := sentry.NewClient(sentry.ClientOptions{
		Dsn:         o.DSN,
		Release:     o.Version,
		Environment: o.Env,
		ServerName:  serverName, // never a hostname or IP
		// No personal data: DataCollection stays unset, so the SDK keeps its
		// legacy behavior with SendDefaultPII (deprecated) at its default,
		// false. Setting DataCollection would turn user info on by default.
		BeforeSend: beforeSend,
		Transport:  o.Transport,
	})
	if err != nil {
		return nil, err
	}
	s := &sink{
		client:    client,
		component: o.Component,
		queue:     make(chan *sentry.Event, sentryQueueSize),
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	go s.run()
	return s, nil
}

// send queues ev without blocking. It drops ev when the queue is full or
// the sink is shut down.
func (s *sink) send(ev *sentry.Event) {
	select {
	case <-s.stop:
		return
	default:
	}
	select {
	case s.queue <- ev:
	default:
	}
}

func (s *sink) run() {
	defer close(s.done)
	for {
		select {
		case ev := <-s.queue:
			s.client.CaptureEvent(ev, nil, nil)
		case <-s.stop:
			for {
				select {
				case ev := <-s.queue:
					s.client.CaptureEvent(ev, nil, nil)
				default:
					return
				}
			}
		}
	}
}

// shutdown sends what is queued and flushes, for at most flushTimeout in
// all. It is safe to call more than once.
func (s *sink) shutdown() {
	s.stopOnce.Do(func() {
		close(s.stop)
		deadline := time.Now().Add(flushTimeout)
		select {
		case <-s.done:
		case <-time.After(flushTimeout):
			return // the transport is stuck; give up rather than hang
		}
		if left := time.Until(deadline); left > 0 {
			s.client.Flush(left)
		}
	})
}

// attrsContext names the event context that holds a record's attrs.
const attrsContext = "attrs"

// event builds a Sentry event. attrs are already redacted and flattened; the
// ID attrs (trace_id, install_id, ...) become tags, the rest go in the
// "attrs" context.
func (s *sink) event(level sentry.Level, msg, traceID string, attrs map[string]string) *sentry.Event {
	ev := sentry.NewEvent()
	ev.Level = level
	ev.Message = msg
	ev.Tags["component"] = s.component
	if traceID != "" {
		ev.Tags["trace_id"] = traceID
	}
	extra := sentry.Context{}
	for k, v := range attrs {
		if idKeys[k] {
			ev.Tags[k] = v
		} else {
			extra[k] = v
		}
	}
	if len(extra) > 0 {
		ev.Contexts[attrsContext] = extra
	}
	return ev
}

// Capture sends a Sentry message, such as a Health alert. Without a DSN it
// does nothing. Sentry groups the messages by their text.
func Capture(ctx context.Context, msg string, attrs ...slog.Attr) {
	CaptureKey(ctx, msg, "", attrs...)
}

// CaptureKey is Capture with a grouping key: messages with the same text and
// different keys, such as one per order ID, become separate Sentry issues.
// An empty key groups by the text alone.
func CaptureKey(ctx context.Context, msg, key string, attrs ...slog.Attr) {
	s := currentSink.Load()
	if s == nil {
		return
	}
	flat := map[string]string{}
	flatten(flat, "", redactAttrs(ctxAttrs(ctx)))
	flatten(flat, "", redactAttrs(attrs))
	msg = scrubSecrets(msg)
	ev := s.event(sentry.LevelWarning, msg, TraceID(ctx), flat)
	if key != "" {
		ev.Fingerprint = []string{msg, key}
	}
	s.send(ev)
}

// CaptureTags is CaptureKey with tags set as given, such as the ids of a
// gateway problem (install_id, app_id, recipe, kind). Tag values must be
// ids and names, never free text: they are sent as they are, with only
// email and IP addresses hidden. Without a DSN it does nothing.
func CaptureTags(ctx context.Context, msg, key string, tags map[string]string) {
	s := currentSink.Load()
	if s == nil {
		return
	}
	flat := map[string]string{}
	flatten(flat, "", redactAttrs(ctxAttrs(ctx)))
	msg = scrubSecrets(msg)
	ev := s.event(sentry.LevelWarning, msg, TraceID(ctx), flat)
	for k, v := range tags {
		if v != "" {
			ev.Tags[k] = v
		}
	}
	if key != "" {
		ev.Fingerprint = []string{msg, key}
	}
	s.send(ev)
}

// beforeSend is the last check on every event: it drops the request body,
// cookies, headers, query string and environment, keeps only the user's ID,
// and hides email and IP addresses and long secret-looking runs.
func beforeSend(e *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	if r := e.Request; r != nil {
		url := r.URL
		if i := strings.IndexAny(url, "?#"); i >= 0 {
			url = url[:i]
		}
		e.Request = &sentry.Request{URL: scrubText(url), Method: r.Method}
	}
	e.User = sentry.User{ID: e.User.ID}

	e.Message = scrubText(e.Message)
	for i := range e.Exception {
		e.Exception[i].Value = scrubText(e.Exception[i].Value)
	}
	for _, b := range e.Breadcrumbs {
		if b == nil {
			continue
		}
		b.Message = scrubText(b.Message)
		scrubMap(b.Data)
	}
	for k, v := range e.Tags {
		e.Tags[k] = scrubPII(v)
	}
	for _, c := range e.Contexts {
		scrubMap(c)
	}
	return e
}

func scrubText(s string) string { return scrubPII(scrubSecrets(s)) }

// scrubMap scrubs string values in place. Other values, except numbers and
// booleans, are turned into scrubbed strings, since they may hold anything.
// The ID keys (trace_id, ...) keep their values, so Sentry's trace context
// stays linkable.
func scrubMap(m map[string]any) {
	for k, v := range m {
		if idKeys[k] {
			continue
		}
		switch v := v.(type) {
		case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		case string:
			m[k] = scrubText(v)
		default:
			m[k] = scrubText(fmt.Sprint(v))
		}
	}
}
