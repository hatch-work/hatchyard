package console

// How your sites go online: the Overview's strip of the four steps code
// takes to be online, each with the building block that does it. It reads
// only stored data (the workspace's last read, see workspaceBuildsCode):
// the Overview asks the gateway for nothing more.

import "net/http"

// The strip's words, in one place.
const (
	// goLiveTitle says "online", not "live": customer pages never show
	// the word Live (the old badge; customerV4Banned).
	goLiveTitle   = "How your sites go online"
	goLiveLead    = "Code goes from a repository through a build and its checks to a deploy, then visitors reach it at its address."
	goLiveOpen    = "Open"
	goLiveMissing = "Not set up"
	goLiveAdd     = "Add it"
)

// goLiveSteps are the steps in order: what the customer reads, and the
// building block that does the step ("" for the address, which every
// workspace with a domain has).
var goLiveSteps = []struct{ Title, Bundle string }{
	{"Repositories", "gitea"},
	{"Builds and scans", "jenkins"},
	{"Deploys", "argocd"},
	{"Your address", ""},
}

// goLiveStep is one step as drawn. Product is the building block's name
// (or the address pattern), shown small; Href is Open; Missing says the
// step is not set up, and AddHref is where a team admin adds it.
type goLiveStep struct {
	Title, Product, Href, AddHref string
	Missing                       bool
}

// goLiveOf is the strip of workspace in from its stored read sn, or nil
// when the workspace builds no code: no repository, build or deploy to
// tell of. When the read holds no building blocks (never read, or they
// could not be read this time), the steps are named with nothing said of
// whether they are set up: no Not set up, no Add it, no Open.
func (s *Server) goLiveOf(r *http.Request, in *Install, sn *stackSnap, buildsCode bool) []goLiveStep {
	if !buildsCode {
		return nil
	}
	have := map[string]bool{}
	if sn != nil {
		for _, b := range sn.Bundles {
			have[b] = true
		}
	}
	known := len(have) > 0
	base := "/installs/" + in.ID
	urls := s.platformURLs(*in)
	admin := s.canAdmin(r)
	row := rowOf(*in)
	var out []goLiveStep
	for _, d := range goLiveSteps {
		st := goLiveStep{Title: d.Title}
		switch {
		case d.Bundle == "" && row.Domain != "" && !row.IPBased:
			st.Product, st.Href = "<name>."+row.Domain, base+"/apps"
		case d.Bundle == "":
			// An address made from the server's IP: a domain is set in
			// the workspace's settings.
			st.Missing = true
			if admin {
				st.AddHref = base + "/edit"
			}
		case !known:
			st.Product = platformTitle(d.Bundle)
		case have[d.Bundle]:
			st.Product = platformTitle(d.Bundle)
			// Through the console's own link, which goes through personal
			// sign-in when it is on (openTool).
			if len(urls[d.Bundle]) > 0 {
				st.Href = openPath(in.ID, d.Bundle)
			}
		default:
			st.Product, st.Missing = platformTitle(d.Bundle), true
			if admin {
				st.AddHref = base + "/market#tool-" + d.Bundle
			}
		}
		out = append(out, st)
	}
	return out
}
