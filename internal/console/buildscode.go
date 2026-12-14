package console

import "github.com/hatch-work/hatchyard/internal/recipes"

// buildsCodeFrom says whether a workspace builds code, from what is already
// stored: repositories in its last read, a code platform tool among the
// installed bundles, a setup whose template builds code (builds says which
// do), or an app built from source.
func buildsCodeFrom(sn *stackSnap, apps []stackApp, tis []templateInstall, recs map[string]*recipes.Recipe, builds func(template string) bool) bool {
	if sn != nil {
		// Repositories read from it: it builds code, even when its
		// building blocks could not be read this time.
		if len(sn.Repos) > 0 {
			return true
		}
		for _, b := range sn.Bundles {
			if b == "gitea" || b == "jenkins" || b == "argocd" {
				return true
			}
		}
	}
	for _, ti := range tis {
		if ti.State != "removed" && builds(ti.Template) {
			return true
		}
	}
	for _, a := range apps {
		if r := recs[a.Recipe]; r != nil && r.Source.Build != nil {
			return true
		}
	}
	return false
}

// workspaceBuildsCode reads only stored data (the cached overview read, the
// recorded apps and setups): the sidebar never causes a gateway call.
func (s *Server) workspaceBuildsCode(teamID int64, in *Install) bool {
	var sn *stackSnap
	if c, err := s.store.OverviewCache(in.ID); err == nil {
		sn = decodeSnap(c.Body)
	}
	apps, _ := s.store.StackApps(teamID, in.InstallID)
	tis, _ := s.store.TemplateInstalls(teamID, in.InstallID)
	return buildsCodeFrom(sn, apps, tis, s.recipes, s.templateBuilds)
}

// templateBuilds reports whether the shipped template builds code: it has
// a component built from its repository.
func (s *Server) templateBuilds(template string) bool {
	t, ok := s.shippedTemplate(template)
	return ok && len(t.BuiltComponents()) > 0
}

// workspaceAppCount is the number of apps in the last cached read, and
// false when nothing is cached.
func (s *Server) workspaceAppCount(in *Install) (int, bool) {
	c, err := s.store.OverviewCache(in.ID)
	if err != nil {
		return 0, false
	}
	sn := decodeSnap(c.Body)
	if sn == nil {
		return 0, false
	}
	return len(sn.Apps), true
}
