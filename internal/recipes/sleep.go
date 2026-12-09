package recipes

import (
	"fmt"
	"strings"
	"time"
)

// DefaultSleep is how long an app may go without a request before it is
// stopped, when its recipe and its own setting say nothing.
const DefaultSleep = 30 * time.Minute

// SleepNever is the sleep value of an app that must keep running.
const SleepNever = "never"

// The bounds of a sleep duration.
const (
	minSleep = 5 * time.Minute
	maxSleep = 24 * time.Hour
)

// ParseSleep reads a sleep value: "" (the default), "never", or a duration
// from 5m to 24h such as 30m or 2h.
func ParseSleep(s string) (d time.Duration, never bool, err error) {
	switch strings.TrimSpace(s) {
	case "":
		return DefaultSleep, false, nil
	case SleepNever:
		return 0, true, nil
	}
	d, err = time.ParseDuration(s)
	if err != nil || d < minSleep || d > maxSleep {
		return 0, false, fmt.Errorf("sleep %q is not a time from 5m to 24h (such as 30m or 2h) or never", s)
	}
	return d, false, nil
}
