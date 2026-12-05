package console

// Links to the platform tools' own web pages (Gitea, Jenkins, ArgoCD). A
// bundle that has public hosts is reached at https://<host>.<domain>, the
// same names the stack publishes, so the console can link them wherever it
// shows the tool.

// platformURLs maps a platform tool's name to its public addresses on the
// stack: https://<host>.<domain> for each host of each catalog bundle that is
// not cluster-only. The domain is the stack's own, from its gateway address
// (yard.<domain>), even when that name is made from the server's IP. A
// stack with no usable domain gets no links.
func (s *Server) platformURLs(in Install) map[string][]string {
	out := map[string][]string{}
	domain, _ := stackDomainOf(in.URL)
	if domain == "" {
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
	for _, n := range []string{"gitea", "jenkins", "argocd"} {
		if have[n] && len(urls[n]) > 0 {
			out = append(out, ovToolLink{Title: platformTitle(n), URL: urls[n][0]})
		}
	}
	return out
}
