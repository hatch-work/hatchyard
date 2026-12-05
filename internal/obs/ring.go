package obs

import (
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

// ringSize is how many Error+ records Recent keeps.
const ringSize = 100

// Record is one Error+ log record kept for Recent. Attrs are already redacted;
// grouped attrs use dotted keys such as "req.path".
type Record struct {
	Time      time.Time
	Component string
	Message   string
	TraceID   string
	Attrs     map[string]string
}

type ring struct {
	mu   sync.Mutex
	buf  [ringSize]Record
	next int // index the next record is written to
	n    int // records held, at most ringSize
}

func (r *ring) add(rec Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf[r.next] = rec
	r.next = (r.next + 1) % ringSize
	if r.n < ringSize {
		r.n++
	}
}

// recent returns a newest-first deep copy.
func (r *ring) recent() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Record, r.n)
	for i := range r.n {
		rec := r.buf[(r.next-1-i+ringSize)%ringSize]
		rec.Attrs = maps.Clone(rec.Attrs)
		out[i] = rec
	}
	return out
}

// currentRing is the ring of the most recent Setup.
var currentRing atomic.Pointer[ring]

// Recent returns the last Error+ records, newest first. It returns nil
// before Setup.
func Recent() []Record {
	r := currentRing.Load()
	if r == nil {
		return nil
	}
	return r.recent()
}
