package console

import "net/http"

// The public homepage's title and description, also its Open Graph ones.
const (
	landingTitle       = "Your whole stack, on a server you own"
	landingDescription = "Hatchyard sets up a whole project on your own server: code, scanned builds, blue/green deploys, your domain and one door for your AI. Open source."
)

// root is GET /: the dashboard for someone signed in, the public homepage
// for everyone else.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if stateOf(r).session != nil {
		s.requireSession(s.home)(w, r)
		return
	}
	s.render(w, http.StatusOK, "landing", page{Title: landingTitle, Landing: true, Description: landingDescription})
}
