package console

// waitOverview waits for every overview refresh running now: tests that
// look at what a refresh stored call it, since page views no longer wait.
func (s *Server) waitOverview() {
	s.overviewMu.Lock()
	var chs []<-chan struct{}
	for _, ch := range s.overviewFlights {
		chs = append(chs, ch)
	}
	s.overviewMu.Unlock()
	for _, ch := range chs {
		<-ch
	}
}
