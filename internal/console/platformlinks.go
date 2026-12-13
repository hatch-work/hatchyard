package console

import "net/http"

// Links to the platform tools' own web pages (Gitea, Jenkins, ArgoCD). A
// bundle that has public hosts is reached at https://<host>.<domain>, the
// same names the stack publishes, so the console can link them wherever it
// shows the tool.

// platformURLs maps a platform tool's name to its public addresses on the
// stack: https://<host>.<domain> for each host of each catalog bundle that is
// not cluster-only. The domain is the stack's own, from its gateway address
// (yard.<domain>). A stack whose address is made from the server's IP has
// no domain to speak of and gets no links.
func (s *Server) platformURLs(in Install) map[string][]string {
	out := map[string][]string{}
	domain, ipBased := stackDomainOf(in.URL)
	if domain == "" || ipBased {
		return out
	}
	for _, n := range s.catalog.Names() {
		mf, _, err := s.catalog.Get(n)
		if err != nil || mf.Internal() {
			continue
		}
		for _, h := range mf.Hosts {
			out[n] = append(out[n], "https://"+h.Name+"."+domain)
		}
	}
	return out
}

// platformTitle is a platform tool's name as people read it.
func platformTitle(name string) string {
	if t := platformTitles[name]; t != "" {
		return t
	}
	return name
}

// stackToolLinks are the links a stack row on the overview shows: the
// platform tools the stack's last read says are installed. A stack that was
// never read gets none.
func (s *Server) stackToolLinks(sr stackRead) []ovToolLink {
	if sr.Snap == nil {
		return nil
	}
	urls := s.platformURLs(sr.In)
	have := map[string]bool{}
	for _, n := range sr.Snap.Bundles {
		have[n] = true
	}
	var out []ovToolLink
	for _, n := range overviewTools {
		if have[n] && len(urls[n]) > 0 {
			out = append(out, ovToolLink{Title: platformTitle(n), URL: openPath(sr.In.ID, n)})
		}
	}
	return out
}

// openPath is the console's own address that sends a member to a platform
// tool. Pages link to it rather than to the tool's host.
func openPath(installID, bundle string) string {
	return "/installs/" + installID + "/open/" + bundle
}

// openTool sends the member to the first public address of a platform tool:
// 302 with a Location header and no body. It is 404 for a tool with no
// public host and for a stack whose address is made from the server's IP:
// it never sends anyone to an IP-based name.
func (s *Server) openTool(w http.ResponseWriter, r *http.Request, in *Install) {
	urls := s.platformURLs(*in)[r.PathValue("bundle")]
	if len(urls) == 0 {
		s.message(w, http.StatusNotFound, "Nothing to open", "This workspace has no public address for that tool.")
		return
	}
	to := urls[0]
	// While personal sign-in is on, the tool's own sign-in (toolsignin.go).
	if u := s.toolSignInURL(r.Context(), in, r.PathValue("bundle"), urls); u != "" {
		to = u
	}
	w.Header().Set("Location", to)
	w.WriteHeader(http.StatusFound)
}
