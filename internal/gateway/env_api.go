package gateway

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// registerEnvRoutes adds the environment's routes to the operator API
// (env.go). The console reads and changes a component's environment with
// them; an observer key may read the names (observerAllowed), never a
// value. The team's settings are the console's alone (operator keys).
func (g *Gateway) registerEnvRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/apps/{id}/env", g.apiAppEnv)
	mux.HandleFunc("PATCH /api/apps/{id}/env", g.withActing(g.apiPatchAppEnv, nil))
	mux.HandleFunc("GET /api/apps/{id}/env/versions", g.apiAppEnvVersions)
	mux.HandleFunc("POST /api/apps/{id}/env/use", g.withActing(g.apiUseAppEnv, nil))
	mux.HandleFunc("POST /api/apps/{id}/env/wire", g.withActing(g.apiWireAppEnv, nil))
	mux.HandleFunc("PUT /api/team-settings", g.apiPutTeamSettings)
	mux.HandleFunc("GET /api/team-settings", g.apiGetTeamSettings)
}

// registerEnvAgentRoutes adds the agent's environment routes to the
// gateway's top mux: only the agent key passes, so no other key can read
// a value back.
func (g *Gateway) registerEnvAgentRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/env/work", g.authenticate(g.agentOnly(g.apiEnvWork)))
	mux.Handle("GET /api/apps/{id}/env/values", g.authenticate(g.agentOnly(g.apiAppEnvValues)))
	mux.Handle("POST /api/apps/{id}/env/report", g.authenticate(g.agentOnly(g.apiReportAppEnv)))
}

// envPatchRoute says r saves a component's variables (PATCH
// /api/apps/<32 hex>/env), whose body may hold a whole set
// (model.EnvMaxPatchBody).
func envPatchRoute(r *http.Request) bool {
	if r.Method != http.MethodPatch {
		return false
	}
	id, ok := strings.CutPrefix(r.URL.Path, "/api/apps/")
	if !ok {
		return false
	}
	id, ok = strings.CutSuffix(id, "/env")
	return ok && appIDRe.MatchString(id)
}

// writeEnvError writes a refusal; a stale save is 409 {"error": "stale",
// "have": N}.
func writeEnvError(w http.ResponseWriter, err error) {
	var stale *envStaleError
	if errors.As(err, &stale) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "stale", "have": stale.have})
		return
	}
	writeQueueError(w, err)
}

// apiChanger is who makes a change through the API: the key, and for the
// console's key the person it names.
func apiChanger(r *http.Request, requestedBy string) envChanger {
	key, _ := keyFrom(r.Context())
	return envChanger{key: key.Name, by: envBy(key, requestedBy)}
}

func (g *Gateway) apiAppEnv(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	env, err := g.AppEnv(r.Context(), r.PathValue("id"), r.URL.Query().Get("component"), key.IsOperator())
	if err != nil {
		writeEnvError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, env)
}

func (g *Gateway) apiPatchAppEnv(w http.ResponseWriter, r *http.Request) {
	var in EnvPatch
	if !readJSON(w, r, &in) {
		return
	}
	defer clearEnvPatch(&in)
	env, err := g.PatchAppEnv(r.Context(), apiChanger(r, in.RequestedBy), r.PathValue("id"), r.URL.Query().Get("component"), in)
	if err != nil {
		writeEnvError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, env)
}

// clearEnvPatch drops the values a request carried.
func clearEnvPatch(p *EnvPatch) {
	for n := range p.Set {
		delete(p.Set, n)
	}
}

func (g *Gateway) apiAppEnvVersions(w http.ResponseWriter, r *http.Request) {
	list, err := g.AppEnvVersions(r.Context(), r.PathValue("id"), r.URL.Query().Get("component"))
	if err != nil {
		writeEnvError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (g *Gateway) apiUseAppEnv(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Version     int    `json:"version"`
		RequestedBy string `json:"requested_by"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	env, err := g.UseAppEnvVersion(r.Context(), apiChanger(r, in.RequestedBy), r.PathValue("id"), r.URL.Query().Get("component"), in.Version)
	if err != nil {
		writeEnvError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, env)
}

func (g *Gateway) apiWireAppEnv(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RequestedBy string `json:"requested_by"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	changed, err := g.WireAppEnv(r.Context(), apiChanger(r, in.RequestedBy), r.PathValue("id"), r.URL.Query().Get("component"))
	if err != nil {
		writeEnvError(w, err)
		return
	}
	msg := "The deploy file loads these settings already; nothing was changed."
	if changed {
		msg = "Added the line that loads these settings. " + EnvWireNotice
	}
	writeJSON(w, http.StatusOK, map[string]any{"changed": changed, "message": msg})
}

func (g *Gateway) apiPutTeamSettings(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in TeamSettings
	if !readJSON(w, r, &in) {
		return
	}
	out, err := g.PutTeamSettings(r.Context(), key.Name, in)
	if err != nil {
		writeEnvError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (g *Gateway) apiGetTeamSettings(w http.ResponseWriter, r *http.Request) {
	s, err := g.TeamSettings()
	if err != nil {
		writeEnvError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

func (g *Gateway) apiEnvWork(w http.ResponseWriter, r *http.Request) {
	wait, err := parseWait(r.URL.Query().Get("wait"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// EnvWork holds at most model.EnvAgentWait.
	work, err := g.EnvWork(r.Context(), wait)
	if err != nil {
		writeEnvError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, work)
}

func (g *Gateway) apiAppEnvValues(w http.ResponseWriter, r *http.Request) {
	version, err := strconv.Atoi(r.URL.Query().Get("version"))
	if err != nil || version < 1 {
		writeError(w, http.StatusBadRequest, "version must be a saved version's number")
		return
	}
	v, err := g.AppEnvValues(r.Context(), r.PathValue("id"), r.URL.Query().Get("component"), version)
	if err != nil {
		writeEnvError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
	clear(v.Vars)
}

func (g *Gateway) apiReportAppEnv(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in EnvReport
	if !readJSON(w, r, &in) {
		return
	}
	if err := g.ReportAppEnv(r.Context(), key.Name, r.PathValue("id"), in); err != nil {
		writeEnvError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
