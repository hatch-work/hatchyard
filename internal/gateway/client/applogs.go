package client

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// AppLogs reads the last lines of an app's own log, scrubbed by the
// gateway (operator key only: a log can hold customer data, so show it to
// team admins and developers, not readers). Zero fields of q are the
// gateway's defaults: 200 lines, the last hour.
func (c *Client) AppLogs(ctx context.Context, id string, q gateway.AppLogQuery) (gateway.AppLogs, error) {
	v := url.Values{}
	if q.Tail > 0 {
		v.Set("tail", strconv.Itoa(q.Tail))
	}
	if q.Since > 0 {
		v.Set("since", q.Since.String())
	}
	if q.Previous {
		v.Set("previous", "true")
	}
	if q.Q != "" {
		v.Set("q", q.Q)
	}
	path := "/api/apps/" + url.PathEscape(id) + "/logs"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	var out gateway.AppLogs
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// AppTraffic reads an app's traffic over window, "1h" (a point a minute)
// or "24h" (a point every 15 minutes); "" means 1h.
func (c *Client) AppTraffic(ctx context.Context, id, window string) (gateway.AppTraffic, error) {
	path := "/api/apps/" + url.PathEscape(id) + "/traffic"
	if window != "" {
		path += "?window=" + url.QueryEscape(window)
	}
	var out gateway.AppTraffic
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// Kinds of AppLogEvent.
const (
	LogEventLine = "line"
	LogEventGap  = "gap"
	LogEventEnd  = "end"
)

// AppLogEvent is one event of an app's live log: a line (Line), a gap
// (Gap: a pod restarted or was replaced, so lines may be missing), or the
// end (the app has no running pod: it is stopped or asleep).
type AppLogEvent struct {
	Kind string
	Line gateway.AppLogLine
	Gap  gateway.AppLogGap
}

// StreamAppLogs follows an app's own log from since ago (0: the gateway's
// default, 5 minutes). Events arrive on the channel, which is closed when
// the stream ends: after an end event, when the gateway closes it (after
// 30 minutes, or 5 minutes without a line), or when stop is called or ctx
// ends. Call stop when done; it may be called more than once. A refusal
// (429 at the stream limits, 403 for a key that may not read logs) is the
// error.
func (c *Client) StreamAppLogs(ctx context.Context, id string, since time.Duration) (<-chan AppLogEvent, func(), error) {
	path := "/api/apps/" + url.PathEscape(id) + "/logs/stream"
	if since > 0 {
		path += "?since=" + url.QueryEscape(since.String())
	}
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url+path, nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	setTrace(req)
	// The stream lasts up to 30 minutes: no overall time limit but ctx.
	h := *c.http
	h.Timeout = 0
	resp, err := h.Do(req)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("the gateway could not be reached: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		cancel()
		return nil, nil, answerError(resp.StatusCode, data)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			resp.Body.Close()
		})
	}
	ch := make(chan AppLogEvent, 64)
	go func() {
		defer close(ch)
		defer stop()
		_ = readEvents(resp.Body, func(event string, data []byte) bool {
			ev := AppLogEvent{Kind: event}
			switch event {
			case LogEventLine:
				if json.Unmarshal(data, &ev.Line) != nil {
					return true
				}
			case LogEventGap:
				if json.Unmarshal(data, &ev.Gap) != nil {
					return true
				}
			case LogEventEnd:
			default:
				return true // an event this client does not know
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return false
			}
			return event != LogEventEnd
		})
	}()
	return ch, stop, nil
}

// readEvents reads Server-Sent Events from r and calls fn with each
// event's name and data until fn returns false or r ends. Comments
// (": ping") are skipped.
func readEvents(r io.Reader, fn func(event string, data []byte) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	event, data := "", []byte(nil)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if event != "" || data != nil {
				if event == "" {
					event = "message"
				}
				if !fn(event, data) {
					return nil
				}
			}
			event, data = "", nil
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			d := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			if data != nil {
				data = append(data, '\n')
			}
			data = append(data, d...)
		}
	}
	return sc.Err()
}
