package console

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// fakeEnvRoutes is the fake gateway's environments (/api/apps/{id}/env) and
// team settings (/api/team-settings), under the gateway's mu. It behaves
// as the gateway's routes are agreed to: a save from an older version is
// 409 stale with the version the fake has, a secret's value is never read
// back, and team settings take only a newer version or the same content.
type fakeEnvRoutes struct {
	// settings is what the server holds, nil before the first PUT;
	// settingsPuts are every PUT's body, and noSettings leaves the route
	// out, as a gateway older than it.
	settings     *gateway.TeamSettings
	settingsPuts []gateway.TeamSettings
	noSettings   bool
	// envs are the environments by "<app> <component>", secrets the
	// secret values by "<app> <component> <name>", versions the history.
	envs     map[string]*gateway.AppEnv
	secrets  map[string]string
	versions map[string][]gateway.EnvVersion
	// patches, uses and wires are what PATCH, use and wire got, with the
	// component: "<app> <component>" for uses and wires.
	patches []fakeEnvPatch
	uses    []string
	wires   []string
	// noEnv leaves the env routes out, like a gateway older than them;
	// envDown, when set, is the status they answer, as from a proxy in
	// front of a gateway that is not up.
	noEnv   bool
	envDown int
	// refuseSave, when set, is the sentence a PATCH is refused with (400).
	refuseSave string
	// waiting, when set, is the change a save that went live at once
	// does not include (AppEnv.Waiting), as the gateway answers.
	waiting int64
}

// fakeEnvPatch is one PATCH the fake got.
type fakeEnvPatch struct {
	App, Component string
	Patch          gateway.EnvPatch
}

// setEnv puts an environment on the fake, its secrets' values in
// secrets by name.
func (g *fakeGateway) setEnv(env gateway.AppEnv, secrets map[string]string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.env.envs == nil {
		g.env.envs, g.env.secrets, g.env.versions = map[string]*gateway.AppEnv{}, map[string]string{}, map[string][]gateway.EnvVersion{}
	}
	k := env.App + " " + env.Component
	g.env.envs[k] = &env
	for n, v := range secrets {
		g.env.secrets[k+" "+n] = v
	}
}

// envOf is a copy of the fake's environment of app's component.
func (g *fakeGateway) envOf(app, component string) gateway.AppEnv {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.env.envs[app+" "+component]
	if e == nil {
		return gateway.AppEnv{}
	}
	out := *e
	out.Vars = slices.Clone(e.Vars)
	return out
}

func (g *fakeGateway) envRoutes(mux *http.ServeMux, authed func(http.HandlerFunc) http.HandlerFunc) {
	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	refuse := func(w http.ResponseWriter, status int, msg string) {
		writeJSON(w, status, map[string]string{"error": msg})
	}
	mux.HandleFunc("/api/team-settings", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.env.noSettings {
			refuse(w, http.StatusNotFound, "there is no such route")
			return
		}
		switch r.Method {
		case http.MethodGet:
			if g.env.settings == nil {
				writeJSON(w, http.StatusOK, gateway.TeamSettings{Settings: gateway.TeamSettingDefaults})
				return
			}
			writeJSON(w, http.StatusOK, g.env.settings)
		case http.MethodPut:
			var in gateway.TeamSettings
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				refuse(w, http.StatusBadRequest, "bad body")
				return
			}
			for k := range in.Settings {
				if _, ok := gateway.TeamSettingDefaults[k]; !ok {
					refuse(w, http.StatusBadRequest, "unknown setting "+k)
					return
				}
			}
			g.env.settingsPuts = append(g.env.settingsPuts, in)
			if have := g.env.settings; have != nil && (in.Version < have.Version || in.Version == have.Version && in.ContentHash != have.ContentHash) {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "stale", "have": have.Version})
				return
			}
			g.env.settings = &in
			writeJSON(w, http.StatusOK, in)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	env := func(h func(w http.ResponseWriter, r *http.Request, key string, e *gateway.AppEnv)) http.HandlerFunc {
		return authed(func(w http.ResponseWriter, r *http.Request) {
			g.mu.Lock()
			defer g.mu.Unlock()
			k := r.PathValue("id") + " " + r.URL.Query().Get("component")
			e := g.env.envs[k]
			if g.env.envDown != 0 {
				w.WriteHeader(g.env.envDown)
				return
			}
			if g.env.noEnv || e == nil {
				refuse(w, http.StatusNotFound, "there is no such component")
				return
			}
			h(w, r, k, e)
		})
	}
	mux.HandleFunc("GET /api/apps/{id}/env", env(func(w http.ResponseWriter, r *http.Request, _ string, e *gateway.AppEnv) {
		writeJSON(w, http.StatusOK, e)
	}))
	mux.HandleFunc("PATCH /api/apps/{id}/env", env(func(w http.ResponseWriter, r *http.Request, k string, e *gateway.AppEnv) {
		var p gateway.EnvPatch
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			refuse(w, http.StatusBadRequest, "bad body")
			return
		}
		g.env.patches = append(g.env.patches, fakeEnvPatch{App: e.App, Component: e.Component, Patch: p})
		if g.env.refuseSave != "" {
			refuse(w, http.StatusBadRequest, g.env.refuseSave)
			return
		}
		if p.BaseVersion != e.SavedVersion {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "stale", "have": e.SavedVersion})
			return
		}
		v := gateway.EnvVersion{Version: e.SavedVersion + 1, CreatedAt: time.Now().UTC(), CreatedBy: p.RequestedBy, Note: p.Note, Removed: p.Remove}
		for _, n := range slices.Sorted(maps.Keys(p.Set)) {
			c := p.Set[n]
			i := slices.IndexFunc(e.Vars, func(x gateway.EnvVar) bool { return x.Name == n })
			if i < 0 {
				e.Vars = append(e.Vars, gateway.EnvVar{Name: n})
				i = len(e.Vars) - 1
				v.Added = append(v.Added, n)
			} else {
				v.Changed = append(v.Changed, n)
			}
			x := &e.Vars[i]
			if c.Secret != nil {
				if x.Secret && !*c.Secret && c.Value == nil {
					refuse(w, http.StatusBadRequest, n+" is a secret. To make it plain, give it a new value.")
					return
				}
				x.Secret = *c.Secret
			}
			if c.Value != nil {
				x.HasValue, x.SetBy = true, p.RequestedBy
				if x.Secret {
					g.env.secrets[k+" "+n], x.Value = *c.Value, ""
				} else {
					x.Value = *c.Value
				}
			}
		}
		e.Vars = slices.DeleteFunc(e.Vars, func(x gateway.EnvVar) bool { return slices.Contains(p.Remove, x.Name) })
		e.SavedVersion++
		e.WrittenVersion = e.SavedVersion
		g.env.versions[k] = append([]gateway.EnvVersion{v}, g.env.versions[k]...)
		out := *e
		if g.env.waiting > 0 {
			out.Waiting, out.WaitingChange = model.EnvWaitingWords(g.env.waiting), g.env.waiting
		}
		writeJSON(w, http.StatusOK, out)
	}))
	mux.HandleFunc("GET /api/apps/{id}/env/versions", env(func(w http.ResponseWriter, r *http.Request, k string, _ *gateway.AppEnv) {
		out := g.env.versions[k]
		if out == nil {
			out = []gateway.EnvVersion{}
		}
		writeJSON(w, http.StatusOK, out)
	}))
	mux.HandleFunc("POST /api/apps/{id}/env/use", env(func(w http.ResponseWriter, r *http.Request, k string, e *gateway.AppEnv) {
		var in struct {
			Version int `json:"version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.env.uses = append(g.env.uses, k+" "+strconv.Itoa(in.Version))
		e.SavedVersion++
		e.WrittenVersion = e.SavedVersion
		writeJSON(w, http.StatusOK, e)
	}))
	mux.HandleFunc("POST /api/apps/{id}/env/wire", env(func(w http.ResponseWriter, r *http.Request, k string, e *gateway.AppEnv) {
		g.env.wires = append(g.env.wires, k)
		e.ReadOK, e.State = true, gateway.EnvStateOK
		w.WriteHeader(http.StatusNoContent)
	}))
}
