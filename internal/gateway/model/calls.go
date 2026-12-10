package model

import (
	"strings"
	"time"
)

// The four results a call can have, for filters and counts.
const (
	ResultOK      = "ok"      // the tool answered
	ResultError   = "error"   // the tool was called and failed or ran out of time
	ResultDenied  = "denied"  // the gateway refused the call; no tool was called
	ResultRunning = "running" // the call has not finished, or the gateway stopped during it
)

// ResultOf sorts a status into one of the four results.
func ResultOf(s Status) string {
	switch s {
	case StatusOK:
		return ResultOK
	case StatusUpstreamError, StatusUpstreamTimeout, StatusHandlerError:
		return ResultError
	case StatusStarted:
		return ResultRunning
	}
	return ResultDenied
}

// StatusesOf lists the statuses of one result, or nil for a word that is
// not a result.
func StatusesOf(result string) []Status {
	switch result {
	case ResultOK:
		return []Status{StatusOK}
	case ResultError:
		return []Status{StatusUpstreamError, StatusUpstreamTimeout, StatusHandlerError}
	case ResultRunning:
		return []Status{StatusStarted}
	case ResultDenied:
		return []Status{StatusRefused, StatusUnauthenticated, StatusRevoked, StatusRateLimited, StatusNotFound}
	}
	return nil
}

// KnownStatus reports whether s is one of the statuses the gateway writes.
func KnownStatus(s Status) bool {
	switch s {
	case StatusOK, StatusRefused, StatusUnauthenticated, StatusRevoked, StatusRateLimited,
		StatusUpstreamError, StatusUpstreamTimeout, StatusHandlerError, StatusNotFound, StatusStarted:
		return true
	}
	return false
}

// BundleOf is the bundle a tool name belongs to: the part before the first
// dot, or "" for a request path or a name without a dot.
func BundleOf(tool string) string {
	if strings.HasPrefix(tool, "/") {
		return ""
	}
	if i := strings.IndexByte(tool, '.'); i > 0 {
		return tool[:i]
	}
	return ""
}

// CallPage is one page of the filtered audit log, newest first. Next, when
// set, is the Before of the following page.
type CallPage struct {
	InstallID string `json:"install_id"`
	Calls     []Call `json:"calls"`
	Next      string `json:"next,omitempty"`
}

// CallCounts are the numbers for a set of calls. ErrorRate is Errors over
// the calls that reached the tool (OK + Errors), 0 when there are none.
// P50MS and P95MS are the median and 95th percentile duration of those same
// calls, by nearest rank; refused and running calls have no duration and
// are left out.
type CallCounts struct {
	Calls     int64   `json:"calls"`
	OK        int64   `json:"ok"`
	Errors    int64   `json:"errors"`
	Denied    int64   `json:"denied"`
	Running   int64   `json:"running"`
	ErrorRate float64 `json:"error_rate"`
	P50MS     int64   `json:"p50_ms"`
	P95MS     int64   `json:"p95_ms"`
}

// ToolCounts are one tool's numbers over the whole range.
type ToolCounts struct {
	Tool   string `json:"tool"`
	Bundle string `json:"bundle,omitempty"`
	CallCounts
}

// DayCounts are one tool's numbers on one day (UTC, written 2006-01-02).
type DayCounts struct {
	Day    string `json:"day"`
	Tool   string `json:"tool"`
	Bundle string `json:"bundle,omitempty"`
	CallCounts
}

// MaxCallDays is how many days of daily call counts the gateway keeps
// (CallFilter.Days), whatever the audit log's own retention.
const MaxCallDays = 30

// The kinds of key, read from what a key already is: its grants, the
// box's agent key, a key made for an installed bundle (its value is kept
// as that bundle's secret), or a short-lived key the console makes to set
// up or remove an app from a template. Every kind but member is internal.
const (
	KeyKindMember   = "member"   // a key a person made for their AI or tools
	KeyKindOperator = "operator" // the operator grant: the console's own key
	KeyKindObserver = "observer" // the observer grant: the console's read-only key
	KeyKindAgent    = "agent"    // the box's agent key
	KeyKindTool     = "tool"     // made for an installed bundle and kept as its secret
	KeyKindSetup    = "setup"    // the console's short-lived key for an app from a template
	KeyKindUnknown  = ""         // no such key: a request refused before it had one
)

// KeyCounts are one key's numbers over the whole range. Kind is one of
// the KeyKind words.
type KeyCounts struct {
	Key  string `json:"key"`
	Kind string `json:"kind"`
	CallCounts
}

// KeyDayCounts are one key's numbers on one day (UTC), every tool
// together.
type KeyDayCounts struct {
	Day string `json:"day"`
	Key string `json:"key"`
	CallCounts
}

// CallStats sums up the audit log over [Since, Until) for a CallFilter
// (its Limit and Before are ignored). Tools is sorted by tool, Days by day
// then tool. RetainDays is how many days back the gateway shows rows and
// counts (audit.visible_days, which is audit.retain_days unless set
// lower): nothing older is in the numbers, whatever Since asks for.
//
// Keys and KeyDays are set when the filter groups by key: Keys sorted by
// key, KeyDays by day then key. Daily says the numbers come from the
// daily roll-up (CallFilter.Days): Since is then the start of the first
// day, and p50_ms and p95_ms are 0, since the roll-up keeps no durations.
type CallStats struct {
	InstallID  string         `json:"install_id"`
	Since      time.Time      `json:"since"`
	Until      time.Time      `json:"until"`
	RetainDays int            `json:"retain_days"`
	Daily      bool           `json:"daily,omitempty"`
	Totals     CallCounts     `json:"totals"`
	Tools      []ToolCounts   `json:"tools"`
	Days       []DayCounts    `json:"days"`
	Keys       []KeyCounts    `json:"keys,omitempty"`
	KeyDays    []KeyDayCounts `json:"key_days,omitempty"`
}
