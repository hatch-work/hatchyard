package console

import "net/http"

// abuseTitle and abuseDescription are the abuse page's title and its meta
// and Open Graph description.
const (
	abuseTitle       = "Report abuse"
	abuseDescription = "How to report phishing, malware, spam or copyright abuse on a site hosted by Hatchyard customers, and what happens next."
)

// abusePage is GET /abuse: how to report abuse of a hosted site, and where.
// It is the same public page for everyone, signed in or not, and draws
// nothing from the request or an account. Without HATCHYARD_ABUSE_EMAIL it
// still answers 200 and says reporting is not set up yet.
func (s *Server) abusePage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	s.render(w, http.StatusOK, "abuse", page{Title: abuseTitle, Landing: true, Description: abuseDescription,
		AbuseEmail: s.abuseEmail, Canonical: s.publicURL + "/abuse"})
}
