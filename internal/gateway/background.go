package gateway

import "context"

// goBackground runs fn in a goroutine of its own that WaitBackground
// waits for. fn must end soon after the context it works under ends.
func (g *Gateway) goBackground(fn func()) {
	g.bg.Add(1)
	go func() {
		defer g.bg.Done()
		fn()
	}()
}

// WaitBackground waits for the goroutines the gateway started on its own
// (switch-offs, wake watches, deploys after a start, repository copies,
// the coalesced people push), until ctx ends. It reports whether they
// all ended. Call it after the contexts they run under ended (the
// workers' context, given to RunDoor, RunSleeper and RunTemplates) and
// after the HTTP servers stopped.
func (g *Gateway) WaitBackground(ctx context.Context) bool {
	done := make(chan struct{})
	go func() {
		g.bg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}
