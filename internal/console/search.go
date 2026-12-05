package console

// Search: /search?q= looks through what the console already holds, in one
// pass per request and with no call to any workspace. It reads:
//
//   - the person's own workspaces, the only ones they can open;
//   - each of those workspaces' last overview read (its apps and
//     repositories), as cached;
//   - the marketplace's templates and building blocks;
//   - for a team admin, the team's members, by name and role only.
//
// No result carries an address: apps link to their own page, so an app on
// a workspace whose address is made from the server's IP shows no IP.

import (
	"errors"
	"net/http"
	"strings"
	"unicode"
)

// searchKinds are the marketplace kinds search lists, in words.
var searchKinds = map[string]string{kindTemplate: "Template", kindApp: "Building block"}

// searchPerGroup bounds how many results each group lists.
const searchPerGroup = 20

// searchView is a search's results, one group per kind of thing.
type searchView struct {
	Query  string
	Groups []searchGroup
	Total  int
}

type searchGroup struct {
	ID, Title string
	Hits      []searchHit
	// More is how many further matches were left out.
	More int
}

// searchHit is one result: what it is called, a line of detail and where
// it opens.
type searchHit struct {
	Title, Detail, Href string
}

// searchMatcher reports whether every word of a query is in a set of
// fields, ignoring case.
type searchMatcher []string

func matcherOf(q string) searchMatcher { return strings.Fields(strings.ToLower(q)) }

func (m searchMatcher) match(fields ...string) bool {
	text := strings.ToLower(strings.Join(fields, " "))
	for _, w := range m {
		if !strings.Contains(text, w) {
			return false
		}
	}
	return len(m) > 0
}

// add puts a hit in the group, counting past the limit instead of listing.
func (g *searchGroup) add(h searchHit) {
	if len(g.Hits) >= searchPerGroup {
		g.More++
		return
	}
	g.Hits = append(g.Hits, h)
}

func (s *Server) searchPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	v := &searchView{Query: cleanQuery(r.URL.Query().Get("q"))}
	if v.Query != "" {
		v.Groups = s.searchFor(r, v.Query)
		for _, g := range v.Groups {
			v.Total += len(g.Hits) + g.More
		}
	}
	s.render(w, http.StatusOK, "search", page{Title: "Search", Account: st.account, CSRF: st.session.CSRF, Search: v,
		TeamAdmin: st.member.Role == RoleAdmin})
}

// searchFor runs one search for the signed-in person and returns the
// groups that found something, in a fixed order.
func (s *Server) searchFor(r *http.Request, q string) []searchGroup {
	st := stateOf(r)
	m := matcherOf(q)
	apps := searchGroup{ID: "apps", Title: "Apps"}
	catalog := searchGroup{ID: "catalog", Title: "Templates and building blocks"}
	repos := searchGroup{ID: "repos", Title: "Repositories"}
	people := searchGroup{ID: "people", Title: "People"}
	spaces := searchGroup{ID: "workspaces", Title: "Workspaces"}

	// Only the person's own workspaces: the same query the hubs and the
	// switcher use, so nothing from a stack they cannot open is read.
	ins, err := s.store.ListInstalls(st.account.ID)
	if err != nil {
		panic(err)
	}
	for _, in := range ins {
		row := rowOf(in)
		base := "/installs/" + in.ID
		if m.match(row.Name, row.Domain) {
			detail := row.Domain
			if detail == "" {
				detail = "No domain yet"
			}
			spaces.add(searchHit{Title: row.Name, Detail: detail, Href: base})
		}
		c, err := s.store.OverviewCache(in.ID)
		if errors.Is(err, ErrNotFound) {
			continue // never read yet: nothing to look through
		}
		if err != nil {
			panic(err)
		}
		sn := decodeSnap(c.Body)
		if sn == nil {
			continue
		}
		for _, a := range sn.Apps {
			if !m.match(a.Name, a.Recipe) {
				continue
			}
			href := base + "/apps"
			if a.ID != "" {
				href += "/" + a.ID
			}
			apps.add(searchHit{Title: a.Name, Detail: detailOf(a.Recipe, appWords(a.State), row.Name), Href: href})
		}
		for _, rp := range sn.Repos {
			if m.match(rp.Name) {
				repos.add(searchHit{Title: rp.Name, Detail: row.Name, Href: base + "/scans"})
			}
		}
	}

	for _, it := range s.allItems() {
		kind := searchKinds[it.Kind()]
		if kind == "" || !m.match(it.Title(), it.Name(), it.Summary()) {
			continue
		}
		catalog.add(searchHit{Title: it.Title(), Detail: detailOf(kind, it.Summary()), Href: publicHref(it)})
	}

	// People are for team admins, by name and role; never an email.
	if st.member.Role == RoleAdmin {
		members, err := s.store.TeamMembers(st.member.TeamID)
		if err != nil {
			panic(err)
		}
		for _, mb := range members {
			name := personName(mb.Email)
			if m.match(name) {
				people.add(searchHit{Title: name, Detail: "Team " + string(mb.Role), Href: "/team"})
			}
		}
	}

	var out []searchGroup
	for _, g := range []searchGroup{apps, catalog, repos, people, spaces} {
		if len(g.Hits) > 0 {
			out = append(out, g)
		}
	}
	return out
}

// personName is a name to show for an account, made from the name part of
// its email address ("jane.doe" becomes "Jane Doe"). Accounts hold no other
// name, and the address itself is not shown.
func personName(email string) string {
	local, _, _ := strings.Cut(email, "@")
	local, _, _ = strings.Cut(local, "+")
	parts := strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' || r == '-' })
	for i, p := range parts {
		rs := []rune(p)
		rs[0] = unicode.ToUpper(rs[0])
		parts[i] = string(rs)
	}
	if len(parts) == 0 {
		return "A teammate"
	}
	return strings.Join(parts, " ")
}

// detailOf joins the parts of a result's detail line that are set.
func detailOf(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}
