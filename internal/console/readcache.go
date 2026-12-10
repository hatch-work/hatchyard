package console

// readCache keeps a workspace's slower page reads (an app's tool calls, the
// backup status, an app's traffic) for readTTL, so views and the 5 second
// refresh of one page do not ask the gateway each time. Concurrent misses
// for one key share one read; a failed read is not kept.

import (
	"context"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// readTTL is how long a kept read is used.
const readTTL = 60 * time.Second

type readCache struct {
	mu sync.Mutex
	m  map[string]readEntry
	sf singleflight.Group
}

type readEntry struct {
	v  any
	at time.Time
}

// cachedRead returns the kept answer for (installID, key) when it is under
// readTTL old, else reads it once for every caller waiting on the same key.
// The shared read is not tied to one browser: it has its own time limit.
func cachedRead[T any](s *Server, ctx context.Context, installID, key string, read func(context.Context) (T, error)) (T, error) {
	k := installID + "|" + key
	now := s.now()
	s.reads.mu.Lock()
	e, ok := s.reads.m[k]
	s.reads.mu.Unlock()
	if age := now.Sub(e.at); ok && age >= 0 && age < readTTL {
		return e.v.(T), nil
	}
	v, err, _ := s.reads.sf.Do(k, func() (any, error) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gatewayTimeout)
		defer cancel()
		v, err := read(rctx)
		if err != nil {
			return v, err
		}
		s.reads.mu.Lock()
		if s.reads.m == nil {
			s.reads.m = map[string]readEntry{}
		}
		s.reads.m[k] = readEntry{v: v, at: s.now()}
		s.reads.mu.Unlock()
		return v, nil
	})
	out, _ := v.(T)
	return out, err
}

// readsDrop forgets every kept read of a workspace: when it is removed, or
// after something that changes what they say.
func (s *Server) readsDrop(installID string) {
	s.reads.mu.Lock()
	defer s.reads.mu.Unlock()
	for k := range s.reads.m {
		if strings.HasPrefix(k, installID+"|") {
			delete(s.reads.m, k)
		}
	}
}
