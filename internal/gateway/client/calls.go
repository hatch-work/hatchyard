package client

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The activity dashboard's reads (docs/connect-your-ai.md, "The activity
// API"). Both take the same filter; an operator or observer key may call
// them.

// CallPage reads one page of the audit log, newest first, filtered by key,
// tool, bundle, result and time ([Since, Until)). f.Limit is the page size
// (default 100, at most 1000). For the next page, pass the answer's Next as
// f.Before with the same filter; an empty Next is the last page.
func (c *Client) CallPage(ctx context.Context, f gateway.CallFilter) (gateway.CallPage, error) {
	var out gateway.CallPage
	err := c.do(ctx, "GET", "/api/calls/page"+callQuery(f, true), nil, &out)
	return out, err
}

// CallStats reads the numbers for the same filter: totals, each tool, and
// each tool on each day (UTC), with calls, errors, refusals, the error rate
// and the p50 and p95 duration. Until defaults to now and Since to 7 days
// before it; at most 366 days at a time.
func (c *Client) CallStats(ctx context.Context, f gateway.CallFilter) (gateway.CallStats, error) {
	var out gateway.CallStats
	err := c.do(ctx, "GET", "/api/calls/stats"+callQuery(f, false), nil, &out)
	return out, err
}

func callQuery(f gateway.CallFilter, paging bool) string {
	q := url.Values{}
	set := func(k, v string) {
		if v != "" {
			q.Set(k, v)
		}
	}
	set("key", f.KeyName)
	set("tool", f.Tool)
	set("bundle", f.Bundle)
	set("result", f.Result)
	if !f.Since.IsZero() {
		q.Set("since", f.Since.UTC().Format(time.RFC3339))
	}
	if !f.Until.IsZero() {
		q.Set("until", f.Until.UTC().Format(time.RFC3339))
	}
	if paging {
		if f.Limit > 0 {
			q.Set("limit", strconv.Itoa(f.Limit))
		}
		set("before", f.Before)
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}
