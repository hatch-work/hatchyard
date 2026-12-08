package console

import "net/http"

// securityTxt publishes the abuse contact (RFC 9116). Without
// HATCHYARD_ABUSE_EMAIL there is nothing to publish, so it answers 404.
func (s *Server) securityTxt(w http.ResponseWriter, r *http.Request) {
	if s.abuseEmail == "" {
		http.NotFound(w, r)
		return
	}
	expires := s.now().UTC().AddDate(0, 0, 365).Format("2006-01-02") + "T00:00:00Z"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write([]byte("Contact: mailto:" + s.abuseEmail + "\nExpires: " + expires + "\nPreferred-Languages: en\n"))
}
