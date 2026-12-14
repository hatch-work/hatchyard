package gateway

// The change queue's operator routes (changes.go). The console and the
// box's CLI decide for a person: every route that changes something
// requires the acting object, who is doing it, and refuses without it.
// The reads are open to observer keys too (observerAllowed).
//
//	GET  /api/changes                  ?app= &state=open|all &member= &since= &limit=
//	GET  /api/changes/{n}
//	POST /api/changes                  {acting, kind, app, ...}
//	POST /api/changes/{n}/approve      {acting, note}
//	POST /api/changes/{n}/decline      {acting, reason}
//	POST /api/changes/{n}/cancel       {acting}
//	POST /api/changes/{n}/go-live-now  {acting}
//	PUT  /api/change-policy, GET /api/change-policy
//	PATCH /api/keys/{name}             (keys.go)

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func (g *Gateway) registerChangeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/changes", g.apiListChanges)
	mux.HandleFunc("GET /api/changes/{n}", g.apiGetChange)
	mux.HandleFunc("POST /api/changes", g.apiRequestChange)
	mux.HandleFunc("POST /api/changes/{n}/approve", g.apiChangeDecision(changeApprove))
	mux.HandleFunc("POST /api/changes/{n}/decline", g.apiChangeDecision(changeDecline))
	mux.HandleFunc("POST /api/changes/{n}/cancel", g.apiChangeDecision(changeCancel))
	mux.HandleFunc("POST /api/changes/{n}/go-live-now", g.apiChangeDecision(changeGoLiveNow))
	mux.HandleFunc("PUT /api/change-policy", g.apiPutChangePolicy)
	mux.HandleFunc("GET /api/change-policy", g.apiGetChangePolicy)
	mux.HandleFunc("PATCH /api/keys/{name}", g.apiPatchKey)
}

// changeNumberPath is a change's own read, for observerAllowed.
var changeNumberPath = regexp.MustCompile(`^/api/changes/[1-9][0-9]{0,18}$`)

// ChangeActing is who a person acting through the console or the CLI is:
// a member, or {operator: true} for the box's operator.
type ChangeActing struct {
	Member   string `json:"member,omitempty"`
	Email    string `json:"email,omitempty"`
	Role     string `json:"role,omitempty"`
	Operator bool   `json:"operator,omitempty"`
}

// actor checks the acting object and makes the actor.
func (a *ChangeActing) actor() (model.ChangeActor, error) {
	const how = "acting is required: who is doing this, as {\"member\": \"<account id>\", \"email\": \"...\", \"role\": \"admin|developer|contributor\"}, or {\"operator\": true} on the box"
	switch {
	case a == nil:
		return model.ChangeActor{}, refuse(http.StatusBadRequest, "%s", how)
	case a.Operator && (a.Member != "" || a.Role != ""):
		return model.ChangeActor{}, refuse(http.StatusBadRequest, "acting is either a member or the operator, not both")
	case a.Operator:
		return model.ChangeActor{Operator: true, Email: a.Email}, nil
	case !memberSubRe.MatchString(a.Member) || !slices.Contains(model.MemberRoles, a.Role):
		return model.ChangeActor{}, refuse(http.StatusBadRequest, "%s", how)
	case len(a.Email) > model.MaxChangeEmail:
		return model.ChangeActor{}, refuse(http.StatusBadRequest, "acting's email is too long")
	}
	return model.ChangeActor{Member: a.Member, Email: a.Email, Role: a.Role}, nil
}

// decodeStrict reads r's JSON body into v, refusing unknown fields.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any, fields string) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		err = dec.Decode(v)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "the body takes "+fields+": "+err.Error())
		return false
	}
	return true
}

// changeNumber is the route's {n}, or 0 after writing the refusal.
func changeNumber(w http.ResponseWriter, r *http.Request) int64 {
	n, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
	if err != nil || n <= 0 {
		writeError(w, http.StatusNotFound, "there is no such change")
		return 0
	}
	return n
}

func (g *Gateway) apiListChanges(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	q := ChangeQuery{App: v.Get("app"), Member: v.Get("member")}
	switch v.Get("state") {
	case "", "open":
	case "all":
		q.All = true
	default:
		writeError(w, http.StatusBadRequest, "state must be open or all")
		return
	}
	if s := v.Get("since"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "since must be a whole number, 0 or more")
			return
		}
		q.Since = n
	}
	if s := v.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > model.MaxChangeList {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("limit must be 1 to %d", model.MaxChangeList))
			return
		}
		q.Limit = n
	}
	list, err := g.ListChanges(r.Context(), q)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (g *Gateway) apiGetChange(w http.ResponseWriter, r *http.Request) {
	n := changeNumber(w, r)
	if n == 0 {
		return
	}
	v, err := g.GetChange(r.Context(), n)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (g *Gateway) apiRequestChange(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Acting *ChangeActing `json:"acting"`
		ChangeRequest
	}
	if !decodeStrict(w, r, &in, "acting, kind, app, commit, ref, rollback_to, summary, risk, estimate_minutes, pages, checks, pr_url, preview_url and client_ref") {
		return
	}
	actor, err := in.Acting.actor()
	if err == nil {
		var ch model.Change
		var existing bool
		ch, existing, err = g.RequestChange(r.Context(), actor, model.ChangeApproversAny, model.ChangeOperatorClient, in.ChangeRequest)
		g.auditChange(r, "changes.request", nameSummary("app", in.App, "kind", string(in.Kind), "number", strconv.FormatInt(ch.Number, 10)), err)
		if err == nil {
			status := http.StatusCreated
			if existing {
				status = http.StatusOK
			}
			writeJSON(w, status, ch)
			return
		}
	}
	writeQueueError(w, err)
}

// changeDecision is one of the decisions on a change.
type changeDecision string

const (
	changeApprove   changeDecision = "approve"
	changeDecline   changeDecision = "decline"
	changeCancel    changeDecision = "cancel"
	changeGoLiveNow changeDecision = "go-live-now"
)

// apiChangeDecision is the route of one decision.
func (g *Gateway) apiChangeDecision(d changeDecision) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n := changeNumber(w, r)
		if n == 0 {
			return
		}
		var in struct {
			Acting *ChangeActing `json:"acting"`
			Note   string        `json:"note,omitempty"`
			Reason string        `json:"reason,omitempty"`
		}
		fields := map[changeDecision]string{changeApprove: "acting and note", changeDecline: "acting and reason"}[d]
		if fields == "" {
			fields = "acting"
		}
		if !decodeStrict(w, r, &in, fields) {
			return
		}
		if (in.Note != "" && d != changeApprove) || (in.Reason != "" && d != changeDecline) {
			writeError(w, http.StatusBadRequest, "the body takes "+fields)
			return
		}
		actor, err := in.Acting.actor()
		var ch model.Change
		if err == nil {
			ctx := r.Context()
			switch d {
			case changeApprove:
				ch, err = g.ApproveChange(ctx, actor, n, in.Note)
			case changeDecline:
				ch, err = g.DeclineChange(ctx, actor, n, in.Reason)
			case changeCancel:
				ch, err = g.CancelChange(ctx, actor, n)
			case changeGoLiveNow:
				ch, err = g.GoLiveNow(ctx, actor, n)
			}
			g.auditChange(r, "changes."+strings.ReplaceAll(string(d), "-", "_"), nameSummary("number", strconv.FormatInt(n, 10), "member", actor.Member), err)
		}
		if err != nil {
			writeQueueError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, ch)
	}
}

func (g *Gateway) apiPutChangePolicy(w http.ResponseWriter, r *http.Request) {
	var in model.ChangePolicy
	if !decodeStrict(w, r, &in, "version, content_hash, time_zone, any_time, windows, freezes and members") {
		return
	}
	key, _ := keyFrom(r.Context())
	p, err := g.PutChangePolicy(r.Context(), key.Name, in)
	if err != nil {
		writeEnvError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (g *Gateway) apiGetChangePolicy(w http.ResponseWriter, r *http.Request) {
	p, err := g.ChangePolicy()
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (g *Gateway) apiPatchKey(w http.ResponseWriter, r *http.Request) {
	var in KeyChangePatch
	if !decodeStrict(w, r, &in, "owner, change_mode, change_apps, change_approver_set and may_approve") {
		return
	}
	name := r.PathValue("name")
	k, err := g.SetKeyChange(r.Context(), name, in)
	g.auditChange(r, "keys.change", nameSummary("name", name), err)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, k)
}
