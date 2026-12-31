package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/registryauth"
)

// newAPI builds the operator API. Every route needs a key with the operator
// grant; the authenticate middleware (shared with /mcp) has already resolved the key.
func (g *Gateway) newAPI() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/keys", g.apiCreateKey)
	mux.HandleFunc("GET /api/keys", g.apiListKeys)
	mux.HandleFunc("DELETE /api/keys/{name}", g.apiRevokeKey)
	mux.HandleFunc("POST /api/bundles", g.apiRegisterBundle)
	mux.HandleFunc("GET /api/bundles", g.apiListBundles)
	mux.HandleFunc("DELETE /api/bundles/{name}", g.apiDeleteBundle)
	// Personal sign-in for the building blocks Gitea and Jenkins
	// (appaccounts_bundles.go).
	mux.HandleFunc("GET /api/bundles/{name}", g.apiGetBundle)
	mux.HandleFunc(blockPatchRoute, g.withActing(g.heldRouteFor(blockPatchRoute, g.apiPatchBundle, g.blockSubject("name"), blockPatchHold), nil))
	mux.HandleFunc("POST /api/bundles/{name}/personal-signin", g.apiBundleSignin)
	mux.HandleFunc("GET /api/bundles/{name}/signin-settings", g.apiBundleSigninSettings)
	mux.HandleFunc(blockSecretPutRoute, bundleSecretRoute(g.withActing(g.heldRouteFor(blockSecretPutRoute, g.apiPutSecret, g.blockSubject("bundle"), blockSecretHold), nil)))
	mux.HandleFunc("GET /api/secrets/{bundle}/{name}", bundleSecretRoute(g.apiGetSecret))
	mux.HandleFunc(blockSecretDeleteRoute, bundleSecretRoute(g.withActing(g.heldRouteFor(blockSecretDeleteRoute, g.apiDeleteSecret, g.blockSubject("bundle"), blockSecretHold), nil)))
	// The registry token seed is used inside the gateway only: these more
	// specific patterns win over the secrets routes above.
	seed := "/api/secrets/" + registryauth.Bundle + "/" + registryauth.SeedSecret
	for _, m := range []string{"GET", "PUT", "DELETE"} {
		mux.HandleFunc(m+" "+seed, g.apiReservedSecret)
	}
	mux.HandleFunc("POST /api/registry/tokens", g.apiRegistryToken)
	mux.HandleFunc("GET /api/registry/cert", g.apiRegistryCert)
	mux.HandleFunc("GET /api/calls", g.apiCalls)
	mux.HandleFunc("GET /api/calls/page", g.apiCallPage)
	mux.HandleFunc("GET /api/calls/stats", g.apiCallStats)
	mux.HandleFunc("GET /api/scans/latest", g.apiLatestScans)
	mux.HandleFunc("GET /api/install", g.apiInstallID)
	mux.HandleFunc("PUT /api/admin/trusted-issuer", g.apiPutTrustedIssuer)
	mux.HandleFunc("GET /api/admin/trusted-issuer", g.apiGetTrustedIssuer)
	mux.HandleFunc("DELETE /api/admin/trusted-issuer", g.apiDeleteTrustedIssuer)
	mux.HandleFunc("PUT /api/admin/door-client", g.apiPutDoorClient)
	mux.HandleFunc("GET /api/admin/door-client", g.apiGetDoorClient)
	mux.HandleFunc("DELETE /api/admin/door-client", g.apiDeleteDoorClient)
	mux.HandleFunc("POST /api/admin/acme-credential", g.apiPostACMECredential)
	mux.HandleFunc("PUT /api/admin/console-link", g.apiPutConsoleLink)
	mux.HandleFunc("GET /api/admin/console-link", g.apiGetConsoleLink)
	mux.HandleFunc("DELETE /api/admin/console-link", g.apiDeleteConsoleLink)
	mux.HandleFunc("GET /api/admin/gitea-proposals", g.apiGiteaProposals)
	mux.HandleFunc("POST /api/installs", g.withActing(g.apiQueueInstall, installActingHold))
	mux.HandleFunc("GET /api/installs", g.apiListInstalls)
	mux.HandleFunc("GET /api/installs/next", g.apiNextInstall)
	mux.HandleFunc("PATCH /api/installs/{id}", g.apiReportInstall)
	g.registerAppRoutes(mux)
	g.registerEnvRoutes(mux)
	g.registerTemplateRoutes(mux)
	g.registerBackupAPI(mux)
	g.registerChangeRoutes(mux)
	g.registerNetworkRoutes(mux)
	// Operator keys only: not observer routes.
	mux.HandleFunc("GET /api/health/problems", g.apiProblems)
	mux.HandleFunc("GET /api/logs/recent", g.apiRecentLogs)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "there is no such route")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := keyFrom(r.Context())
		if ok && !key.IsOperator() && key.IsObserver() && observerAllowed(r) {
			mux.ServeHTTP(w, r)
			return
		}
		if !ok || !key.IsOperator() {
			_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: r.URL.Path, Status: StatusRefused, Error: "not an operator key"})
			writeError(w, http.StatusForbidden, "this key is not an operator key")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// observerRoutes are the only requests an observer key may make: reads
// that change nothing and carry no secret. Exact paths only, so no route
// with an id or a name in it (an app's secrets, a bundle secret) can match.
var observerRoutes = map[string]bool{
	"GET /api/calls":        true,
	"GET /api/calls/page":   true,
	"GET /api/calls/stats":  true,
	"GET /api/scans/latest": true,
	"GET /api/apps":         true,
	"GET /api/bundles":      true,
	"GET /api/install":      true,
	"GET /api/incidents":    true,
	"GET /api/changes":      true,
	"GET /api/network":      true,
}

// observerAppReads are the reads of one app an observer key may make, by
// what follows /api/apps/<32 hex>: its traffic (counts and times only),
// whether its address answers (probe.go), and its environment's names and
// history (env.go answers an observer no value, plain or secret). An
// app's log is not: it can hold customer data.
var observerAppReads = []string{"/traffic", "/health", "/env", "/env/versions"}

// observerAllowed says an observer key may make r: one of observerRoutes,
// one of observerAppReads, or a read of one change.
func observerAllowed(r *http.Request) bool {
	if observerRoutes[r.Method+" "+r.URL.Path] || signinBundleRead(r) {
		return true
	}
	if r.Method != http.MethodGet {
		return false
	}
	if changeNumberPath.MatchString(r.URL.Path) {
		return true
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/apps/")
	if !ok {
		return false
	}
	for _, read := range observerAppReads {
		if id, ok := strings.CutSuffix(rest, read); ok && appIDRe.MatchString(id) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, sentence string) {
	writeJSON(w, status, map[string]string{"error": sentence})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "the request body is not valid JSON: "+err.Error())
		return false
	}
	return true
}

// --- keys ---

// auditChange records an operator's change to a key or a secret as a call
// row: the acting key, the tool (keys.create, keys.revoke, secrets.put,
// secrets.delete) and a summary that holds names only, never a secret's
// value or a key's token. A failed change is recorded too, without the
// error's text, which may echo what was sent.
func (g *Gateway) auditChange(r *http.Request, tool, summary string, err error) {
	key, _ := keyFrom(r.Context())
	status, errText := StatusOK, ""
	if err != nil {
		status, errText = StatusHandlerError, "the change was not made"
	}
	g.audit(r.Context(), key.Name, tool, summary, status, errText)
}

// maxAuditName caps each name kept in an audit summary.
const maxAuditName = 200

// nameSummary is a JSON object of the given name/value pairs, each value
// cut to maxAuditName bytes. Only names may be passed: it is stored as is.
func nameSummary(kv ...string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		v := kv[i+1]
		if len(v) > maxAuditName {
			v = strings.ToValidUTF8(v[:maxAuditName], "")
		}
		k, _ := json.Marshal(kv[i])
		val, _ := json.Marshal(v)
		b.Write(k)
		b.WriteByte(':')
		b.Write(val)
	}
	b.WriteByte('}')
	return b.String()
}

type keyRequest struct {
	Name   string   `json:"name"`
	Grants []string `json:"grants"`
	// ExpiresInSeconds, when above 0, makes the key stop working after that
	// long (at most MaxKeyLifetime).
	ExpiresInSeconds int `json:"expires_in_seconds"`
	// Owner and ChangeMode set, at creation, the console account the key
	// acts for and how its changes are decided (as PATCH
	// /api/keys/{name}): a key made for a member's work is made in
	// request mode with them as owner, so it never has free rein.
	Owner      *string `json:"owner,omitempty"`
	ChangeMode *string `json:"change_mode,omitempty"`
}

type keyCreated struct {
	Key    string   `json:"key"`
	Name   string   `json:"name"`
	Grants []string `json:"grants"`
}

func (g *Gateway) apiCreateKey(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.ExpiresInSeconds < 0 || time.Duration(req.ExpiresInSeconds)*time.Second > MaxKeyLifetime {
		writeError(w, http.StatusBadRequest, "expires_in_seconds must be between 0 (never) and "+strconv.Itoa(int(MaxKeyLifetime.Seconds())))
		return
	}
	if req.Owner != nil && *req.Owner != "" && !memberSubRe.MatchString(*req.Owner) {
		writeError(w, http.StatusBadRequest, "owner must be a console account id, or empty for none")
		return
	}
	if req.ChangeMode != nil && *req.ChangeMode != model.ChangeModeAdmin && *req.ChangeMode != model.ChangeModeRequest {
		writeError(w, http.StatusBadRequest, "change_mode must be "+model.ChangeModeAdmin+" or "+model.ChangeModeRequest)
		return
	}
	plain, key, err := g.CreateKeyExpiring(r.Context(), req.Name, req.Grants, time.Duration(req.ExpiresInSeconds)*time.Second)
	if err == nil && (req.Owner != nil || req.ChangeMode != nil) {
		if _, perr := g.SetKeyChange(r.Context(), key.Name, KeyChangePatch{Owner: req.Owner, ChangeMode: req.ChangeMode}); perr != nil {
			// Never leave a key with more rein than asked for.
			_ = g.RevokeKey(r.Context(), key.Name)
			err = perr
		}
	}
	g.auditChange(r, "keys.create", nameSummary("name", req.Name), err)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, keyCreated{Key: plain, Name: key.Name, Grants: key.Grants})
}

func (g *Gateway) apiListKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := g.ListKeys(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the keys could not be read")
		return
	}
	if keys == nil {
		keys = []Key{}
	}
	writeJSON(w, http.StatusOK, keys)
}

func (g *Gateway) apiRevokeKey(w http.ResponseWriter, r *http.Request) {
	err := g.RevokeKey(r.Context(), r.PathValue("name"))
	g.auditChange(r, "keys.revoke", nameSummary("name", r.PathValue("name")), err)
	if err != nil {
		var qe *queueError
		if errors.As(err, &qe) {
			writeQueueError(w, err)
			return
		}
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- bundles ---

func (g *Gateway) apiRegisterBundle(w http.ResponseWriter, r *http.Request) {
	var b Bundle
	if !readJSON(w, r, &b) {
		return
	}
	if err := g.RegisterBundle(r.Context(), b); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (g *Gateway) apiListBundles(w http.ResponseWriter, r *http.Request) {
	bs := g.Bundles()
	if bs == nil {
		bs = []Bundle{}
	}
	writeJSON(w, http.StatusOK, bs)
}

func (g *Gateway) apiDeleteBundle(w http.ResponseWriter, r *http.Request) {
	if err := g.UnregisterBundle(r.Context(), r.PathValue("name")); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- secrets ---

// bundleSecretRoute lets a bundle secret route through only for a bundle
// name. An escaped slash ("app%2F<id>") would otherwise reach the values
// kept for apps, which no operator key may read.
func bundleSecretRoute(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !namePattern.MatchString(r.PathValue("bundle")) {
			writeError(w, http.StatusNotFound, "there is no building block by that name")
			return
		}
		next(w, r)
	}
}

func (g *Gateway) apiPutSecret(w http.ResponseWriter, r *http.Request) {
	if g.secrets == nil {
		writeError(w, http.StatusServiceUnavailable, "this gateway has no secret store")
		return
	}
	var body struct {
		Value string `json:"value"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	err := g.secrets.Put(r.Context(), r.PathValue("bundle"), r.PathValue("name"), []byte(body.Value))
	g.auditChange(r, "secrets.put", nameSummary("bundle", r.PathValue("bundle"), "name", r.PathValue("name")), err)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the secret could not be stored")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// apiGetSecret is audited as a call to "secrets.get": an operator reading a
// secret is an event worth a row, with the value never in it.
func (g *Gateway) apiGetSecret(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	bundle, name := r.PathValue("bundle"), r.PathValue("name")
	row := Call{KeyName: key.Name, Tool: "secrets.get", ArgsSummary: fmt.Sprintf(`{"bundle":%q,"name":%q}`, bundle, name)}
	if g.secrets == nil {
		writeError(w, http.StatusServiceUnavailable, "this gateway has no secret store")
		return
	}
	v, err := g.secrets.Get(r.Context(), bundle, name)
	if err != nil {
		row.Status, row.Error = StatusNotFound, "no such secret"
		_ = g.Record(r.Context(), row)
		if errors.Is(err, ErrSecretNotFound) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("building block %s has no secret named %s", bundle, name))
			return
		}
		writeError(w, http.StatusInternalServerError, "the secret could not be read")
		return
	}
	row.Status = StatusOK
	_ = g.Record(r.Context(), row)
	writeJSON(w, http.StatusOK, map[string]string{"value": string(v)})
}

func (g *Gateway) apiDeleteSecret(w http.ResponseWriter, r *http.Request) {
	if g.secrets == nil {
		writeError(w, http.StatusServiceUnavailable, "this gateway has no secret store")
		return
	}
	err := g.secrets.Delete(r.Context(), r.PathValue("bundle"), r.PathValue("name"))
	g.auditChange(r, "secrets.delete", nameSummary("bundle", r.PathValue("bundle"), "name", r.PathValue("name")), err)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the secret could not be deleted")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- calls ---

func (g *Gateway) apiCalls(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := CallFilter{KeyName: q.Get("client")}
	if s := q.Get("since"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			writeError(w, http.StatusBadRequest, "since must be a time like 2026-01-31T12:00:00Z")
			return
		}
		f.Since = t
	}
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "limit must be a whole number")
			return
		}
		f.Limit = n
	}
	if f.Limit == 0 || f.Limit > 1000 {
		f.Limit = 1000
	}
	calls, err := g.Calls(r.Context(), f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the audit log could not be read")
		return
	}
	if calls == nil {
		calls = []Call{}
	}
	writeJSON(w, http.StatusOK, calls)
}

// trimBearer returns the token of a "Bearer <token>" header (scheme
// case-insensitive, a space required) or "" for anything else.
func trimBearer(v string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(v), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}
