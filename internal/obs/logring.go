package obs

import (
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

// logRingSize is how many Warn+ records RecentLogs keeps.
const logRingSize = 1000

// LogRecord is one Warn+ log record kept for RecentLogs. Message and Attrs
// are redacted the same way as the written line; grouped attrs use dotted
// keys such as "req.path".
type LogRecord struct {
	Time      time.Time
	Level     slog.Level
	Component string
	Message   string
	TraceID   string
	RequestID string
	Attrs     map[string]string
}

type logRing struct {
	mu   sync.Mutex
	buf  []LogRecord
	next int // index the next record is written to
	n    int // records held, at most len(buf)
}

func newLogRing(size int) *logRing {
	return &logRing{buf: make([]LogRecord, size)}
}

func (r *logRing) add(rec LogRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf[r.next] = rec
	r.next = (r.next + 1) % len(r.buf)
	if r.n < len(r.buf) {
		r.n++
	}
}

// recent returns up to limit records at min or above, newest first, as
// deep copies. limit <= 0 means all.
func (r *logRing) recent(min slog.Level, limit int) []LogRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []LogRecord{}
	size := len(r.buf)
	for i := range r.n {
		if limit > 0 && len(out) >= limit {
			break
		}
		rec := r.buf[(r.next-1-i+size)%size]
		if rec.Level < min {
			continue
		}
		rec.Attrs = maps.Clone(rec.Attrs)
		out = append(out, rec)
	}
	return out
}

// currentLogs is the Warn+ ring of the most recent Setup.
var currentLogs atomic.Pointer[logRing]

// RecentLogs returns up to limit of the last 1000 Warn+ records whose
// level is min or above, newest first. limit <= 0 means all. It returns an
// empty list before Setup.
func RecentLogs(min slog.Level, limit int) []LogRecord {
	r := currentLogs.Load()
	if r == nil {
		return []LogRecord{}
	}
	return r.recent(min, limit)
}
