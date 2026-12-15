package gateway

import (
	"cmp"
	"net/http"
)

// registerAppRoutes adds the operator's app routes to the operator API.
// None of them returns a value: credential values go in, never out. The
// one exception is an app's admin login, which the reveal route gives once
// (RevealAppLogin) so the console can show it to the app's installer.
func (g *Gateway) registerAppRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/apps", g.apiCreateApp)
	// Whether an app stack's apps fit, together, before any is recorded
	// (room.go).
	mux.HandleFunc("POST /api/apps/room", g.apiCheckRoom)
	mux.HandleFunc("GET /api/apps", g.apiListApps)
	mux.HandleFunc("GET /api/apps/{id}", g.apiGetApp)
	mux.HandleFunc("DELETE /api/apps/{id}", g.withActing(g.heldRoute("DELETE /api/apps/{id}", g.apiDeleteApp, deleteHold), nil))
	mux.HandleFunc("PUT /api/apps/{id}/extra-hosts", g.withActing(g.heldRoute("PUT /api/apps/{id}/extra-hosts", g.apiSetAppExtraHosts, hostsHold), nil))
	// The app's own log and its traffic, for its page (applogs.go,
	// traffic.go). Logs are for operator keys only: they can hold customer
	// data. Traffic may be read by observer keys too (observerAllowed).
	mux.HandleFunc("GET /api/apps/{id}/logs", g.apiAppLogs)
	mux.HandleFunc("GET /api/apps/{id}/logs/stream", g.apiAppLogStream)
	mux.HandleFunc("GET /api/apps/{id}/traffic", g.apiAppTraffic)
	// Whether the app's address answers, and the times it did not
	// (probe.go). Observer keys may read both.
	mux.HandleFunc("GET /api/apps/{id}/health", g.apiAppHealth)
	mux.HandleFunc("GET /api/incidents", g.apiIncidents)
	// The app's size, limits, reserved and used CPU and memory, for the
	// operator's own tracking (resources.go). Operator keys only.
	mux.HandleFunc("GET /api/apps/{id}/resources", g.apiAppResources)
	// Sleeping apps (sleep.go): the app's own sleep, and starting one now.
	// Nothing a person does needs either: a visit wakes an app by itself.
	mux.HandleFunc("PATCH /api/apps/{id}", g.withActing(g.heldRoute(patchAppRoute, g.apiPatchApp, g.patchHold), nil))
	mux.HandleFunc("POST /api/apps/{id}/wake", g.apiWakeApp)
	// A person's restart, stop and start of an app (appctl.go). Not acting
	// routes, by choice: they change no released version, and a start
	// runs only released values, so no change is held for them.
	mux.HandleFunc("POST /api/apps/{id}/restart", g.apiRestartApp)
	mux.HandleFunc("POST /api/apps/{id}/stop", g.apiStopApp)
	mux.HandleFunc("POST /api/apps/{id}/start", g.apiStartApp)
	// Upgrade to the newer revision of the app's recipe built into the
	// gateway (apps_upgrade.go).
	mux.HandleFunc("POST /api/apps/{id}/upgrade", g.withActing(g.apiUpgradeApp, upgradeActingHold))
	// Personal sign-in: each member signs in to the app as themselves
	// (appaccounts.go). The person's click is the restart time.
	mux.HandleFunc("POST /api/apps/{id}/personal-signin", g.apiPersonalSignin)
	mux.HandleFunc("PUT /api/apps/{id}/secrets/{name}", g.withActing(g.apiPutAppCredential, nil))
	mux.HandleFunc("DELETE /api/apps/{id}/secrets/{name}", g.withActing(g.heldRoute("DELETE /api/apps/{id}/secrets/{name}", g.apiDeleteAppCredential, secretDeleteHold), nil))
	mux.HandleFunc("POST /api/apps/{id}/login/reveal", g.apiRevealAppLogin)
	// A private link to a manual app's own setup page (setup.go).
	mux.HandleFunc("POST /api/apps/{id}/setup-session", g.apiCreateSetupSession)
	// The stack's live setup session, for any app (at most one).
	mux.HandleFunc("GET /api/setup-session", g.apiCurrentSetupSession)
	// Whether a key is the live agent key (by hash; the key is never sent).
	mux.HandleFunc("GET /api/agent-key", g.apiAgentKeyStatus)
}

// registerAgentRoutes adds the agent's routes to the gateway's top mux,
// where they win over /api/ because they are more specific. Only a key with
// the agent grant passes; an operator key is refused, so the console's key
// can never read a value back.
func (g *Gateway) registerAgentRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/apps/{id}/secrets", g.authenticate(g.agentOnly(g.apiAppSecrets)))
	mux.Handle("PUT /api/apps/{id}/generated/{name}", g.authenticate(g.agentOnly(g.apiPutAppGenerated)))
	mux.Handle("PUT /api/apps/{id}/outputs/{name}", g.authenticate(g.agentOnly(g.apiPutAppOutput)))
	mux.Handle("POST /api/apps/{id}/status", g.authenticate(g.agentOnly(g.apiReportApp)))
}

func (g *Gateway) agentOnly(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := keyFrom(r.Context())
		if !ok || !IsAgent(key) {
			_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: r.URL.Path, Status: StatusRefused, Error: "not the agent key"})
			writeError(w, http.StatusForbidden, "only the agent on the box may use this route")
			return
		}
		next(w, r)
	})
}

func (g *Gateway) apiCreateApp(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in AppInput
	if !readJSON(w, r, &in) {
		return
	}
	a, err := g.CreateApp(r.Context(), key.Name, in)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

// AppPatch is what PATCH /api/apps/{id} may change: the app's own sleep
// ("30m", "2h", "never", or "" for its recipe's), and who can reach it
// (apps_allow.go): allow_mode "anyone" or "networks", with allow_from the
// networks. allow_from alone means networks. One request may change both.
//
// access ("anyone" or "members") and members (account ids; empty means
// everyone on the team) are who may open it (apps_access.go): members
// alone keeps the access, access alone keeps the list. Changing only
// members needs no deploy and is taken for a stopped app too.
type AppPatch struct {
	Sleep     *string       `json:"sleep"`
	AllowMode *string       `json:"allow_mode"`
	AllowFrom *[]AllowEntry `json:"allow_from"`
	Access    *string       `json:"access"`
	// MemberScope is "team" or "listed" (model.MemberScope*).
	MemberScope *string  `json:"member_scope"`
	Members     *[]int64 `json:"members"`
	// MembersAdd and MembersRemove change the list as it is when saved;
	// not with Members.
	MembersAdd    *[]int64 `json:"members_add"`
	MembersRemove *[]int64 `json:"members_remove"`
	// Roles are people's roles on the app, by team member email: admin,
	// developer, reader, or team to go back to their team role. A merge:
	// people left out keep theirs. It applies at once and never restarts
	// the app (appaccounts.go).
	Roles *map[string]string `json:"roles"`
}

// AppPatched is the answer to PATCH /api/apps/{id}: the app, and with a
// change to who can reach it, Applies: when it applies (AllowApplies*),
// and Note: that in a sentence.
type AppPatched struct {
	App
	Applies string `json:"applies,omitempty"`
	Note    string `json:"note,omitempty"`
}

func (g *Gateway) apiPatchApp(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in AppPatch
	if !readJSON(w, r, &in) {
		return
	}
	if in.Sleep == nil && in.AllowMode == nil && in.AllowFrom == nil && in.Access == nil && in.MemberScope == nil && in.Members == nil && in.MembersAdd == nil && in.MembersRemove == nil && in.Roles == nil {
		writeError(w, http.StatusBadRequest, "nothing to change: only sleep, allow_mode, allow_from, access, member_scope, members, members_add, members_remove and roles may be set this way")
		return
	}
	id := r.PathValue("id")
	// Roles: checked first with the rest, saved last.
	var roles *rolesPlan
	if in.Roles != nil {
		p, err := g.planRoles(r.Context(), id, *in.Roles)
		if err != nil {
			writeQueueError(w, err)
			return
		}
		roles = &p
	}
	// Both are checked before either is made, so a request is never half
	// done.
	if in.Sleep != nil {
		if _, err := g.checkAppSleep(r.Context(), id, *in.Sleep); err != nil {
			writeQueueError(w, err)
			return
		}
	}
	// Who may open it: checked first too, saved before the allowlist's
	// deploy so one deploy applies both.
	var access *accessPlan
	if ch := (AccessChange{Access: in.Access, MemberScope: in.MemberScope, Members: in.Members, MembersAdd: in.MembersAdd, MembersRemove: in.MembersRemove}); !ch.empty() {
		p, err := g.planAccess(r.Context(), key.Name, id, ch)
		if err != nil {
			writeQueueError(w, err)
			return
		}
		access = &p
	}
	var out AppPatched
	allowing := in.AllowMode != nil || in.AllowFrom != nil
	var allow *allowPlan
	if allowing {
		mode := AllowNetworks
		if in.AllowMode != nil {
			mode = *in.AllowMode
		}
		var from []AllowEntry // nil: networks keeps the app's own list
		if in.AllowFrom != nil {
			from = *in.AllowFrom
			if from == nil {
				from = []AllowEntry{}
			}
		}
		p, err := g.planAllow(r.Context(), key.Name, id, mode, from)
		if err != nil {
			writeQueueError(w, err)
			return
		}
		allow = &p
	}
	if access != nil {
		// When the allowlist deploys the app anyway, that deploy applies
		// this too.
		res, err := g.applyAccess(r.Context(), *access, allow == nil || allow.unchanged)
		if err != nil {
			writeQueueError(w, err)
			return
		}
		out = AppPatched{App: res.App, Applies: res.Applies, Note: res.Note}
	}
	if allow != nil {
		res, err := g.applyAllow(r.Context(), *allow)
		if err != nil {
			if access != nil && access.deploy && !access.unchanged {
				g.undoAccess(id, *access)
			}
			writeQueueError(w, err)
			return
		}
		out = AppPatched{App: res.App, Applies: res.Applies, Note: res.Note}
	}
	if in.Sleep != nil {
		a, err := g.SetAppSleep(r.Context(), key.Name, id, *in.Sleep)
		if err != nil {
			writeQueueError(w, err)
			return
		}
		out.App = a
	}
	if roles != nil {
		a, err := g.applyRoles(r.Context(), key.Name, *roles)
		if err != nil {
			writeQueueError(w, err)
			return
		}
		out.App = a
	}
	writeJSON(w, http.StatusOK, out)
}

func (g *Gateway) apiWakeApp(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	a, err := g.WakeApp(r.Context(), key.Name, r.PathValue("id"))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (g *Gateway) apiListApps(w http.ResponseWriter, r *http.Request) {
	apps, err := g.ListApps(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the apps could not be read")
		return
	}
	// An observer key reads no one's email address: its answer leaves the
	// people's own roles out.
	if key, _ := keyFrom(r.Context()); !key.IsOperator() {
		for i := range apps {
			apps[i].Roles = map[string]string{}
		}
	}
	for i := range apps {
		g.fillSetupStopped(&apps[i])
	}
	writeJSON(w, http.StatusOK, apps)
}

// fillSetupStopped sets a.SetupStopped when a is a template install whose
// install run stopped (the run an AI's templates.install started): the
// run's reason, in the customer's words, never its next step for the AI.
// The console shows such an app as needing input, as apps.get does
// (viewOf).
func (g *Gateway) fillSetupStopped(a *App) {
	if a.Template == "" {
		return
	}
	run, err := g.loadRun(a.ID)
	if err != nil || run == nil || run.Action != runInstall || run.State != runFailed {
		return
	}
	a.SetupStopped = cmp.Or(run.Detail, "A step of its setup failed.")
}

func (g *Gateway) apiGetApp(w http.ResponseWriter, r *http.Request) {
	a, err := g.GetApp(r.Context(), r.PathValue("id"))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	// The agent's engine reads the app here to deploy it: a tunnel-only
	// app's block goes with this read only (fillTunnel), never with the
	// app lists or the MCP tools.
	g.fillTunnel(r.Context(), &a)
	g.fillSetupStopped(&a)
	writeJSON(w, http.StatusOK, a)
}

func (g *Gateway) apiDeleteApp(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	if err := g.DeleteApp(r.Context(), key.Name, r.PathValue("id")); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) apiSetAppExtraHosts(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in AppHostsInput
	if !readJSON(w, r, &in) {
		return
	}
	a, err := g.SetAppExtraHosts(r.Context(), key.Name, r.PathValue("id"), in.ExtraHosts)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (g *Gateway) apiUpgradeApp(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in AppUpgradeInput
	if !readJSON(w, r, &in) {
		return
	}
	u, err := g.UpgradeApp(r.Context(), key.Name, r.PathValue("id"), in)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, u)
}

func (g *Gateway) apiPutAppCredential(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var body struct {
		Value string `json:"value"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	ch, err := g.SetAppCredential(r.Context(), key.Name, r.PathValue("id"), r.PathValue("name"), []byte(body.Value))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	if ch == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ans := map[string]any{}
	addChange(ans, *ch)
	writeJSON(w, http.StatusAccepted, ans)
}

func (g *Gateway) apiDeleteAppCredential(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	if err := g.DeleteAppCredential(r.Context(), key.Name, r.PathValue("id"), r.PathValue("name")); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) apiAppSecrets(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	s, err := g.AppSecretsFor(r.Context(), key.Name, r.PathValue("id"))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s)
}

func (g *Gateway) apiPutAppGenerated(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var body struct {
		Value string `json:"value"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if err := g.PutAppGenerated(r.Context(), key.Name, r.PathValue("id"), r.PathValue("name"), []byte(body.Value)); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) apiPutAppOutput(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var body struct {
		Value string `json:"value"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if err := g.PutAppOutput(r.Context(), key.Name, r.PathValue("id"), r.PathValue("name"), []byte(body.Value)); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) apiRevealAppLogin(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var body struct {
		Token string `json:"token"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	l, err := g.RevealAppLogin(r.Context(), key.Name, r.PathValue("id"), body.Token)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, l)
}

func (g *Gateway) apiReportApp(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var st AppStatus
	if !readJSON(w, r, &st) {
		return
	}
	a, err := g.ReportApp(r.Context(), key.Name, r.PathValue("id"), st)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (g *Gateway) apiCreateSetupSession(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in SetupSessionInput
	if !readJSON(w, r, &in) {
		return
	}
	s, err := g.CreateSetupSession(r.Context(), key.Name, r.PathValue("id"), in)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s)
}

func (g *Gateway) apiCurrentSetupSession(w http.ResponseWriter, r *http.Request) {
	s, ok := g.CurrentSetupSession()
	if !ok {
		writeError(w, http.StatusNotFound, "no setup page is open")
		return
	}
	writeJSON(w, http.StatusOK, s)
}
