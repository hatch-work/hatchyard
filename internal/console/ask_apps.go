package console

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Ask's team settings: the monthly spend cap, and which app tools Ask may
// read. Git hosting, builds and deploys are always readable (as on the
// overview). Any other tool, such as an app connected from its OpenAPI
// document, is off until a team admin turns it on for one stack, seeing
// which outside hosts its calls reach: Ask's arguments go there.

// askAppView is one app's tools on one stack, for the settings page.
type askAppView struct {
	Install, Stack, Bundle string
	Tools                  int
	Hosts                  []string
	On                     bool
}

var askBundleName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// askAppHosts says where a bundle's read tools send their calls.
func askAppHosts(tools []struct{ Upstream json.RawMessage }) []string {
	set := map[string]bool{}
	for _, t := range tools {
		var up struct {
			Kind    string `json:"kind"`
			BaseURL string `json:"base_url"`
			URL     string `json:"url"`
		}
		if json.Unmarshal(t.Upstream, &up) != nil {
			continue
		}
		raw := up.BaseURL
		if raw == "" {
			raw = up.URL
		}
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			set[u.Host] = true
		} else if up.Kind != "" {
			set["inside the stack ("+up.Kind+")"] = true
		}
	}
	out := make([]string, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	sort.Strings(out)
	if len(out) == 0 {
		out = []string{"not stated by the stack"}
	}
	return out
}

func (s *Server) askAppsPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	p, v := s.askBase(r)
	p.Title = "Ask: app tools"
	c := askCaller{TeamID: st.member.TeamID, AccountID: st.account.ID, Role: st.member.Role}
	ins, err := s.askInstalls(c)
	if err != nil {
		panic(err)
	}
	var apps []askAppView
	var unreached []string
	for i := range ins {
		in := &ins[i]
		lock := s.stackLock(in.ID)
		lock.Lock()
		_, _, rc, err := s.freshReader(r.Context(), in)
		lock.Unlock()
		if err != nil {
			unreached = append(unreached, in.Name+" could not be reached: "+overviewProblemOf(err).msg)
			continue
		}
		bundles, err := rc.ListBundles(r.Context())
		if err != nil {
			unreached = append(unreached, in.Name+" could not be reached.")
			continue
		}
		on, err := s.store.AskBundles(in.ID)
		if err != nil {
			panic(err)
		}
		for _, b := range bundles {
			reads := b.Scopes["read"]
			if len(reads) == 0 || slices.Contains(overviewTools, b.Name) || askNeverRead[b.Name] {
				continue
			}
			var tools []struct{ Upstream json.RawMessage }
			for _, t := range b.Tools {
				if slices.Contains(reads, t.Name) {
					tools = append(tools, struct{ Upstream json.RawMessage }{t.Upstream})
				}
			}
			apps = append(apps, askAppView{Install: in.ID, Stack: in.Name, Bundle: b.Name, Tools: len(reads), Hosts: askAppHosts(tools), On: on[b.Name]})
		}
	}
	v.Apps, v.Unreached = apps, unreached
	p.Ask = v
	s.render(w, http.StatusOK, "ask_apps", p)
}

func (s *Server) askAppsSet(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	c := askCaller{TeamID: st.member.TeamID, AccountID: st.account.ID, Role: st.member.Role}
	ins, err := s.askInstalls(c)
	if err != nil {
		panic(err)
	}
	id, bundle := r.PostForm.Get("install"), r.PostForm.Get("bundle")
	i := slices.IndexFunc(ins, func(in Install) bool { return in.ID == id })
	if i < 0 || !askBundleName.MatchString(bundle) || slices.Contains(overviewTools, bundle) || askNeverRead[bundle] {
		s.message(w, http.StatusNotFound, "App tools not found", "There is no such app on a stack of your team. Go back and reload the page.")
		return
	}
	on := r.PostForm.Get("on") == "1"
	if err := s.store.SetAskBundle(id, bundle, on, st.account.ID, s.now()); err != nil {
		panic(err)
	}
	what := "off"
	if on {
		what = "on"
	}
	s.audit(st.account.ID, "ask_app_tools_"+what, fmt.Sprintf("%s on stack %s", bundle, ins[i].Name))
	http.Redirect(w, r, "/ask/apps", http.StatusSeeOther)
}

// askSettings sets the team's monthly spend cap on its Claude key.
func (s *Server) askSettings(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	raw := strings.TrimPrefix(strings.TrimSpace(r.PostForm.Get("cap")), "$")
	dollars, err := strconv.Atoi(raw)
	if err != nil || dollars < 0 || dollars > 100000 {
		s.message(w, http.StatusBadRequest, "That limit is not a whole number of dollars", "Give the monthly limit in whole US dollars, from 0 to 100000, such as 50.")
		return
	}
	if err := s.store.SetAskCap(st.member.TeamID, int64(dollars)*100, st.account.ID, s.now()); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "ask_cap_set", fmt.Sprintf("$%d a month", dollars))
	http.Redirect(w, r, "/ask/metrics", http.StatusSeeOther)
}
