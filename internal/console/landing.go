package console

import (
	"net/http"
	"slices"
	"sort"
)

// The public homepage's title and description, also its Open Graph ones.
const (
	landingTitle       = "Your whole stack, on a server you own"
	landingDescription = "Hatchyard sets up a whole project on your own server: code, scanned builds, blue/green deploys, your domain and one door for your AI. Open source."
)

// homeView is what the homepage draws from the product itself: the tool
// names in the "One door for your AI" picture come from the bundle
// manifests the console ships, so they are always tools the gateway offers.
type homeView struct {
	// AINodes are the platform tools wired to the gateway, in order. The
	// first tool of each is the call the animation sends to it.
	AINodes []homeNode
}

// homeNode is one tool on the gateway picture.
type homeNode struct {
	Title string
	Tools []string
}

// homeTools says which bundles the picture shows and, of each one's tools,
// the ones it would rather name first: the calls a change makes on its way
// to production. A name the manifest does not list is skipped, and the
// manifest's own tools fill any gap, so the picture never names a tool the
// gateway does not have.
var homeTools = []struct {
	bundle, title string
	prefer        []string
}{
	{"gitea", "Gitea", []string{"repo_change_files", "repo_create_pull_request", "repo_get_all_commits"}},
	{"jenkins", "Jenkins", []string{"build_wait", "build_start", "build_log"}},
	{"argocd", "Argo CD", []string{"deploy_and_wait", "app_rollback", "app_history"}},
}

// homeToolsPerNode is how many tool names each node shows.
const homeToolsPerNode = 3

// homeAINodes reads the gateway picture's tool names from the catalog.
func (s *Server) homeAINodes() []homeNode {
	var out []homeNode
	for _, h := range homeTools {
		m, _, err := s.catalog.Get(h.bundle)
		if err != nil {
			continue
		}
		var all []string
		scopes := make([]string, 0, len(m.Scopes))
		for sc := range m.Scopes {
			scopes = append(scopes, sc)
		}
		sort.Strings(scopes)
		for _, sc := range scopes {
			all = append(all, m.Scopes[sc]...)
		}
		var tools []string
		for _, t := range h.prefer {
			if slices.Contains(all, t) && len(tools) < homeToolsPerNode {
				tools = append(tools, t)
			}
		}
		for _, t := range all {
			if len(tools) >= homeToolsPerNode {
				break
			}
			if !slices.Contains(tools, t) {
				tools = append(tools, t)
			}
		}
		if len(tools) > 0 {
			out = append(out, homeNode{Title: h.title, Tools: tools})
		}
	}
	return out
}

// root is GET /: the dashboard for someone signed in, the public homepage
// for everyone else.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if stateOf(r).session != nil {
		s.requireSession(s.home)(w, r)
		return
	}
	s.render(w, http.StatusOK, "landing", page{Title: landingTitle, Landing: true, Description: landingDescription,
		Home: &homeView{AINodes: s.homeAINodes()}})
}
