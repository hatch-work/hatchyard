package builds

import (
	"testing"
	"time"
)

// One repository's summary lock does not hold up another's, the same
// repository's waits, and a lock no one holds is dropped.
func TestRepoLocks(t *testing.T) {
	var l repoLocks
	unlockA := l.lock("yard/a")
	done := make(chan struct{})
	go func() {
		l.lock("yard/b")()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("another repository's lock waited")
	}
	second := make(chan struct{})
	go func() {
		l.lock("yard/a")()
		close(second)
	}()
	select {
	case <-second:
		t.Fatal("the same repository's lock did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	unlockA()
	<-second
	l.mu.Lock()
	n := len(l.locks)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("locks left: %d", n)
	}
}
