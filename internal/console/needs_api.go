package console

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The "Needs you" API (/api/needs): a team's approvals, tasks and
// questions, which Hatch shows beside its chat. A bearer token with scope
// hatchyard:needs is a person; one exchanged for hatchyard:needs.assist
// (oauth_exchange.go) is the assistant, acting for that person. The
// source of an item is the OAuth client the token was issued to, never
// anything in the request. Every rule is checked on the token's team, and
// an id in another team is 404.
//
// Who may do what (deny by default):
//
//   - create: a person a task; a person through a source client (needsSources)
//     also a question or an approval, with source_ref and approvers; the
//     assistant a task or question, at most assistantOpenMax open per team,
//     never with an assignee.
//   - done, dismiss: a person any open task or question of the team; the
//     assistant only one it made, with a reason. An approval is never done;
//     only its own source dismisses it, with a reason.
//   - reopen, assign: a person, on a task or question.
//   - decide: an open approval, by a person among its approvers. Never the
//     assistant.

const (
	// needsCallsPerMinute caps the calls of one access token. Hatch polls
	// every 30 seconds while the panel is open, so this is plenty.
	needsCallsPerMinute = 120
	// assistantOpenMax is how many open items the assistant may have made
	// in one team at a time.
	assistantOpenMax = 5
	maxNeedTitle     = 120 // runes
	maxNeedReason    = 500 // runes
	maxNeedLink      = 2048
	maxNeedRef       = 200
	maxNeedApprovers = 20
	maxNeedsBody     = 16 << 10
	// needsClosedDays is how far back GET /api/needs/closed looks by
	// default; needsClosedMax is the most it may be asked for.
	needsClosedDays = 7
	needsClosedMax  = 90
)

// needsSources are the OAuth clients that are sources: they may make
// approvals and questions, give a source_ref and approvers, and dismiss
// their own approvals. sourceHatchyard is the console itself, which makes
// items in code only, never over HTTP.
var needsSources = map[string]bool{"hatch": true}

const sourceHatchyard = "hatchyard"

// needJSON is an item as the API gives it. Member ids are account ids in
// decimal, the sub of the sign-in; times are RFC 3339 in UTC.
type needJSON struct {
	ID                 string   `json:"id"`
	Kind               string   `json:"kind"`
	Title              string   `json:"title"`
	Link               string   `json:"link"`
	Source             string   `json:"source"`
	SourceRef          string   `json:"source_ref"`
	CreatedBy          string   `json:"created_by"`
	CreatedByAssistant bool     `json:"created_by_assistant"`
	Assignee           *string  `json:"assignee"`
	Approvers          []string `json:"approvers"`
	State              string   `json:"state"`
	ClosedBy           *string  `json:"closed_by"`
	ClosedByAssistant  bool     `json:"closed_by_assistant"`
	ClosedAt           *string  `json:"closed_at"`
	Reason             string   `json:"reason"`
	CreatedAt          string   `json:"created_at"`
}

func apiTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func optID(id int64) *string {
	if id == 0 {
		return nil
	}
	s := subjectOf(id)
	return &s
}

// needView is it as the API answers it. A link the console made to one
// of its pages ("/installs/…") goes out as a whole https address on this
// console, so an app that shows it, such as Hatch, opens the console and
// not a page of its own. An app's own link stays as the app gave it.
func (s *Server) needView(it needItem) needJSON {
	v := needJSON{ID: it.ID, Kind: it.Kind, Title: it.Title, Link: s.needLink(it), Source: it.Source, SourceRef: it.SourceRef,
		CreatedBy: subjectOf(it.CreatedBy), CreatedByAssistant: it.CreatedByAssistant, Assignee: optID(it.Assignee),
		Approvers: []string{}, State: it.State, ClosedBy: optID(it.ClosedBy), ClosedByAssistant: it.ClosedByAssistant,
		Reason: it.Reason, CreatedAt: apiTime(it.CreatedAt)}
	for _, a := range it.Approvers {
		v.Approvers = append(v.Approvers, subjectOf(a))
	}
	if !it.ClosedAt.IsZero() {
		at := apiTime(it.ClosedAt)
		v.ClosedAt = &at
	}
	return v
}

type needsList struct {
	Items []needJSON `json:"items"`
}

// needLink is it's link as the API gives it: a console path the console
// made ("/…", not "//…") on this console's public address; anything else
// as it is.
func (s *Server) needLink(it needItem) string {
	if it.Source == sourceHatchyard && strings.HasPrefix(it.Link, "/") && !strings.HasPrefix(it.Link, "//") {
		return strings.TrimSuffix(s.publicURL, "/") + it.Link
	}
	return it.Link
}

func (s *Server) needsListOf(items []needItem) needsList {
	l := needsList{Items: []needJSON{}}
	for _, it := range items {
		l.Items = append(l.Items, s.needView(it))
	}
	return l
}

// needsRefusal is a refused call: its status, code and plain words, and
// a console address that settles it when there is one (link).
type needsRefusal struct {
	status        int
	code, message string
	link          string
}

func (e needsRefusal) Error() string { return e.code }

func refuse(status int, code, message string) needsRefusal {
	return needsRefusal{status: status, code: code, message: message}
}

var (
	errNeedNotFound   = refuse(http.StatusNotFound, "not_found", "There is no such item in your team.")
	errNeedNotOpen    = refuse(http.StatusConflict, "not_open", "This item is already closed.")
	errReasonRequired = refuse(http.StatusBadRequest, "reason_required", "Say why the item is being closed.")
	errAssistantNot   = refuse(http.StatusForbidden, "assistant_not_allowed", "The assistant cannot do this. Ask a person on the team to do it.")
)

// writeNeedsError answers {"error":code,"message":words}, never cached.
func writeNeedsError(w http.ResponseWriter, status int, code, message string) {
	writeNeedsErrorLink(w, status, code, message, "")
}

// writeNeedsErrorLink is writeNeedsError with "link", the console address
// that settles the refusal, when link is not "".
func writeNeedsErrorLink(w http.ResponseWriter, status int, code, message, link string) {
	b, err := json.Marshal(struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Link    string `json:"link,omitempty"`
	}{code, message, link})
	if err != nil {
		panic(err)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(b)
}

func writeNeedsJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(b)
}

// needsCaller is who is calling: the token's view, whether it is the
// assistant, and the client it was issued to (the source).
type needsCaller struct {
	v         accessView
	assistant bool
	client    string
}

func (c needsCaller) team() int64          { return c.v.Member.TeamID }
func (c needsCaller) account() int64       { return c.v.Account.ID }
func (c needsCaller) isSource() bool       { return needsSources[c.client] }
func (c needsCaller) owns(src string) bool { return c.isSource() && src == c.client }

// needsAuth reads the body (for a POST), then the bearer token, its scope
// and the rate limit. It answers a refusal itself and reports false.
func (s *Server) needsAuth(w http.ResponseWriter, r *http.Request) (needsCaller, []byte, bool) {
	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxNeedsBody+1))
		if err != nil || len(b) > maxNeedsBody {
			writeNeedsError(w, http.StatusRequestEntityTooLarge, "too_large", "The request is too large.")
			return needsCaller{}, nil, false
		}
		body = b
		// The body is JSON, read here; bearer must not read it again.
		r.Body = http.NoBody
	}
	v, err := s.bearer(r)
	switch {
	case err == nil:
	case errors.Is(err, errMembershipEnded):
		writeNeedsError(w, http.StatusForbidden, "access_ended", "Your access to this team has ended. Ask a team admin to invite you again.")
		return needsCaller{}, nil, false
	case errors.Is(err, errBadToken):
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeNeedsError(w, http.StatusUnauthorized, "invalid_token", "The sign-in is not valid or has expired. Sign in again.")
		return needsCaller{}, nil, false
	default:
		s.log.ErrorContext(r.Context(), "an access token could not be checked", "err", err)
		writeNeedsError(w, http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again in a minute.")
		return needsCaller{}, nil, false
	}
	c := needsCaller{v: v, assistant: v.assistant(), client: v.Grant.ClientID}
	want := scopeNeeds
	if c.assistant {
		want = scopeNeedsAssist
	}
	if (c.assistant && v.Act != actAssistant) || !v.hasScope(want) {
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+want+`"`)
		writeNeedsError(w, http.StatusForbidden, "insufficient_scope", "This sign-in does not include the Needs you queue. Sign in again to allow it.")
		return needsCaller{}, nil, false
	}
	// Assistant tokens count against the person's token they came from, so
	// exchanging again buys no more calls.
	key := v.TokenHash
	if v.Parent != "" {
		key = v.Parent
	}
	if !s.needsCalls.take(key, s.now()) {
		w.Header().Set("Retry-After", strconv.Itoa(int(time.Minute.Seconds())))
		writeNeedsError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Wait a minute and try again.")
		return needsCaller{}, nil, false
	}
	return c, body, true
}

// decodeNeedsBody decodes a JSON object into v: only the named fields, one
// object, and Content-Type application/json. An empty body is allowed
// when empty is true and leaves v as it is.
func decodeNeedsBody(r *http.Request, body []byte, v any, empty bool) error {
	if len(bytes.TrimSpace(body)) == 0 {
		if empty {
			return nil
		}
		return refuse(http.StatusBadRequest, "bad_body", "Send a JSON object.")
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return refuse(http.StatusUnsupportedMediaType, "bad_body", "Send the body as application/json.")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return refuse(http.StatusBadRequest, "bad_body", "The body is not a JSON object with the fields this call takes.")
	}
	if dec.More() {
		return refuse(http.StatusBadRequest, "bad_body", "Send one JSON object.")
	}
	return nil
}

// plainLine reports whether s is plain text on one line: valid UTF-8 with
// no control or format characters (such as direction overrides and
// zero-width ones) and no line or paragraph separators.
func plainLine(s string) bool {
	return utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
	}) < 0
}

// checkTitle is the trimmed title, one line of 1 to maxNeedTitle runes.
func checkTitle(raw string) (string, error) {
	t := strings.TrimSpace(raw)
	if t == "" || !plainLine(t) || utf8.RuneCountInString(t) > maxNeedTitle {
		return "", refuse(http.StatusBadRequest, "bad_title", "The title must be one line of plain text, at most 120 characters.")
	}
	return t, nil
}

// checkReason is the trimmed reason, one line of at most maxNeedReason runes.
func checkReason(raw string) (string, error) {
	t := strings.TrimSpace(raw)
	if !plainLine(t) || utf8.RuneCountInString(t) > maxNeedReason {
		return "", refuse(http.StatusBadRequest, "bad_reason", "The reason must be one line of plain text, at most 500 characters.")
	}
	return t, nil
}

// checkLink allows "" (no link), an https address with a host and no
// user name, or a path relative to the app that shows the item ("/…", not
// "//…").
func checkLink(link string) error {
	bad := refuse(http.StatusBadRequest, "bad_link", "The link must be an https address or a path starting with /.")
	if link == "" {
		return nil
	}
	if len(link) > maxNeedLink || !plainLine(link) || strings.ContainsAny(link, " \\") {
		return bad
	}
	if strings.HasPrefix(link, "/") {
		if strings.HasPrefix(link, "//") {
			return bad
		}
		if _, err := url.ParseRequestURI(link); err != nil {
			return bad
		}
		return nil
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" {
		return bad
	}
	return nil
}

// teamMemberID is the account id idStr names when it is a live member of
// teamID, else 0 and a refusal with code.
func (s *Server) teamMemberID(teamID int64, idStr, code, what string) (int64, error) {
	bad := refuse(http.StatusBadRequest, code, what+" must be a member of your team.")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != idStr {
		return 0, bad
	}
	m, err := s.store.TeamMember(teamID, id)
	if errors.Is(err, ErrNotFound) {
		return 0, bad
	}
	if err != nil {
		return 0, err
	}
	if m.Expired(s.now()) {
		return 0, bad
	}
	return id, nil
}

// needsFailed answers err: a refusal as itself, ErrNotFound as 404, and
// anything else as a logged 500.
func (s *Server) needsFailed(w http.ResponseWriter, r *http.Request, err error) {
	var ref needsRefusal
	switch {
	case errors.As(err, &ref):
		writeNeedsErrorLink(w, ref.status, ref.code, ref.message, ref.link)
	case errors.Is(err, ErrNotFound):
		writeNeedsError(w, errNeedNotFound.status, errNeedNotFound.code, errNeedNotFound.message)
	default:
		s.log.ErrorContext(r.Context(), "a needs call could not be answered", "err", err)
		writeNeedsError(w, http.StatusInternalServerError, "server_error", "Something went wrong on our side. Try again in a minute.")
	}
}

// needID is the path's item id when it has an id's shape; anything else
// is not found without a lookup.
func needID(r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if len(id) != 24 {
		return "", false
	}
	_, err := hex.DecodeString(id)
	return id, err == nil && strings.ToLower(id) == id
}

// needsListAPI is GET /api/needs?scope=me|team: the open items, oldest
// first. scope=me is the items assigned to the caller or waiting for their
// decision. The answer has an ETag; an If-None-Match that names it gets
// 304.
func (s *Server) needsListAPI(w http.ResponseWriter, r *http.Request) {
	c, _, ok := s.needsAuth(w, r)
	if !ok {
		return
	}
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = "team"
	}
	if scope != "team" && scope != "me" {
		writeNeedsError(w, http.StatusBadRequest, "bad_scope", "scope must be me or team.")
		return
	}
	items, err := s.store.OpenNeeds(c.team())
	if err != nil {
		s.needsFailed(w, r, err)
		return
	}
	items = slices.DeleteFunc(s.syncBindNeeds(r.Context(), c.team(), items), func(it needItem) bool { return it.State != needOpen })
	if scope == "me" {
		me := c.account()
		items = slices.DeleteFunc(items, func(it needItem) bool {
			return it.Assignee != me && !(it.Kind == needApproval && slices.Contains(it.Approvers, me))
		})
	}
	b, err := json.Marshal(s.needsListOf(items))
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", "no-store")
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json")
	w.Write(b)
}

// etagMatches reports whether an If-None-Match header names etag (weak or
// strong) or is "*".
func etagMatches(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimPrefix(strings.TrimSpace(t), "W/")
		if t == etag || t == "*" {
			return true
		}
	}
	return false
}

// needsClosedAPI is GET /api/needs/closed?days=N: the items closed in the
// last N days (1 to 90, default 7), the last closed first.
func (s *Server) needsClosedAPI(w http.ResponseWriter, r *http.Request) {
	c, _, ok := s.needsAuth(w, r)
	if !ok {
		return
	}
	days := needsClosedDays
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > needsClosedMax {
			writeNeedsError(w, http.StatusBadRequest, "bad_days", "days must be a whole number from 1 to 90.")
			return
		}
		days = n
	}
	items, err := s.store.ClosedNeeds(c.team(), s.now().Add(-time.Duration(days)*24*time.Hour))
	if err != nil {
		s.needsFailed(w, r, err)
		return
	}
	writeNeedsJSON(w, http.StatusOK, s.needsListOf(items))
}

// needsGetAPI is GET /api/needs/{id}: one item of the caller's team, open
// or closed. A source reads an approval's decision here before it acts.
func (s *Server) needsGetAPI(w http.ResponseWriter, r *http.Request) {
	c, _, ok := s.needsAuth(w, r)
	if !ok {
		return
	}
	id, ok := needID(r)
	if !ok {
		s.needsFailed(w, r, ErrNotFound)
		return
	}
	it, err := s.store.NeedByID(c.team(), id)
	if err != nil {
		s.needsFailed(w, r, err)
		return
	}
	it = s.syncBindNeeds(r.Context(), c.team(), []needItem{it})[0]
	writeNeedsJSON(w, http.StatusOK, s.needView(it))
}

// needsCreateBody is POST /api/needs's body. There is no source field: the
// source is the caller's client.
type needsCreateBody struct {
	Kind      string   `json:"kind"`
	Title     string   `json:"title"`
	Link      string   `json:"link"`
	Assignee  string   `json:"assignee"`
	Approvers []string `json:"approvers"`
	SourceRef string   `json:"source_ref"`
}

// needsCreateAPI is POST /api/needs: 201 with a new item, or 200 with the
// one the caller's source already made with that source_ref.
func (s *Server) needsCreateAPI(w http.ResponseWriter, r *http.Request) {
	c, body, ok := s.needsAuth(w, r)
	if !ok {
		return
	}
	var in needsCreateBody
	if err := decodeNeedsBody(r, body, &in, false); err != nil {
		s.needsFailed(w, r, err)
		return
	}
	it, err := s.checkCreate(c, in)
	if err != nil {
		s.needsFailed(w, r, err)
		return
	}
	got, created, err := s.store.CreateNeed(it, assistantOpenMax, s.now())
	if errors.Is(err, errAssistantLimit) {
		writeNeedsError(w, http.StatusConflict, "assistant_limit",
			"The assistant already has 5 open items in this team. Ask in the chat instead, or close one first.")
		return
	}
	if err != nil {
		s.needsFailed(w, r, err)
		return
	}
	// A repeat must ask for the same kind of item as the first: a ref
	// taken by a task never stands in for an approval.
	if !created && (got.Kind != it.Kind || got.CreatedByAssistant) {
		writeNeedsError(w, http.StatusConflict, "source_ref_taken", "Another item already uses this source_ref. Use a different one.")
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeNeedsJSON(w, status, s.needView(got))
}

// checkCreate checks a create against the rules and gives the item to
// store.
func (s *Server) checkCreate(c needsCaller, in needsCreateBody) (needItem, error) {
	it := needItem{TeamID: c.team(), Kind: in.Kind, Link: in.Link, Source: c.client, SourceRef: in.SourceRef,
		CreatedBy: c.account(), CreatedByAssistant: c.assistant}
	switch in.Kind {
	case needTask:
	case needQuestion:
		if !c.assistant && !c.isSource() {
			return needItem{}, refuse(http.StatusForbidden, "not_allowed", "Only the assistant or an app that adds questions can add a question. Add a task instead.")
		}
	case needApproval:
		if c.assistant {
			return needItem{}, refuse(http.StatusForbidden, "assistant_not_allowed", "The assistant cannot ask for an approval.")
		}
		if !c.isSource() {
			return needItem{}, refuse(http.StatusForbidden, "not_a_source", "Only an app registered as a source can ask for an approval.")
		}
	default:
		return needItem{}, refuse(http.StatusBadRequest, "bad_kind", "kind must be task, question or approval.")
	}
	var err error
	if it.Title, err = checkTitle(in.Title); err != nil {
		return needItem{}, err
	}
	if err := checkLink(in.Link); err != nil {
		return needItem{}, err
	}
	if in.SourceRef != "" {
		if c.assistant {
			return needItem{}, refuse(http.StatusForbidden, "assistant_not_allowed", "The assistant cannot set source_ref.")
		}
		if !c.isSource() {
			return needItem{}, refuse(http.StatusForbidden, "not_a_source", "Only an app registered as a source can set source_ref.")
		}
		if !visibleASCII(in.SourceRef, 1, maxNeedRef) {
			return needItem{}, refuse(http.StatusBadRequest, "bad_source_ref", "source_ref must be 1 to 200 visible characters with no spaces.")
		}
	}
	if len(in.Approvers) > 0 && !c.isSource() {
		return needItem{}, refuse(http.StatusForbidden, "not_a_source", "Only an app registered as a source can set approvers.")
	}
	if in.Kind == needApproval {
		if len(in.Approvers) == 0 || len(in.Approvers) > maxNeedApprovers {
			return needItem{}, refuse(http.StatusBadRequest, "bad_approvers", "An approval needs 1 to 20 approvers, each a member of your team.")
		}
		for _, a := range in.Approvers {
			id, err := s.teamMemberID(c.team(), a, "bad_approvers", "Each approver")
			if err != nil {
				return needItem{}, err
			}
			if !slices.Contains(it.Approvers, id) {
				it.Approvers = append(it.Approvers, id)
			}
		}
	} else if len(in.Approvers) > 0 {
		return needItem{}, refuse(http.StatusBadRequest, "bad_approvers", "Only an approval has approvers.")
	}
	if in.Assignee != "" {
		if c.assistant {
			return needItem{}, refuse(http.StatusForbidden, "assistant_not_allowed", "The assistant cannot assign items. Leave assignee empty.")
		}
		if it.Assignee, err = s.teamMemberID(c.team(), in.Assignee, "bad_assignee", "The assignee"); err != nil {
			return needItem{}, err
		}
	}
	return it, nil
}

// needsReasonBody is the optional body of done and dismiss.
type needsReasonBody struct {
	Reason string `json:"reason"`
}

// needsDoneAPI is POST /api/needs/{id}/done.
func (s *Server) needsDoneAPI(w http.ResponseWriter, r *http.Request) { s.needsClose(w, r, needDone) }

// needsDismissAPI is POST /api/needs/{id}/dismiss.
func (s *Server) needsDismissAPI(w http.ResponseWriter, r *http.Request) {
	s.needsClose(w, r, needDismissed)
}

func (s *Server) needsClose(w http.ResponseWriter, r *http.Request, state string) {
	c, body, ok := s.needsAuth(w, r)
	if !ok {
		return
	}
	var in needsReasonBody
	if err := decodeNeedsBody(r, body, &in, true); err != nil {
		s.needsFailed(w, r, err)
		return
	}
	reason, err := checkReason(in.Reason)
	if err != nil {
		s.needsFailed(w, r, err)
		return
	}
	s.needsChange(w, r, c, func(it *needItem) (needEvent, error) {
		if err := closeRule(c, *it, state, reason); err != nil {
			return needEvent{}, err
		}
		closeNeed(it, state, c.account(), c.assistant, reason, s.now())
		return needEvent{Action: needEventClose, Actor: c.account(), Assistant: c.assistant, Detail: state}, nil
	})
}

// closeRule says whether c may close it as state (done or dismissed) with
// reason.
func closeRule(c needsCaller, it needItem, state, reason string) error {
	if it.State != needOpen {
		return errNeedNotOpen
	}
	if it.Kind == needApproval {
		if c.assistant {
			return errAssistantNot
		}
		if state != needDismissed || !c.owns(it.Source) {
			return refuse(http.StatusForbidden, "approval_not_closable", "An approval is approved or declined by its approvers. Only the app that asked for it can withdraw it.")
		}
		if reason == "" {
			return errReasonRequired
		}
		return nil
	}
	if c.assistant {
		if !it.CreatedByAssistant || it.CreatedBy != c.account() {
			return refuse(http.StatusForbidden, "not_your_item", "The assistant can close only items it added. Ask a person on the team to close this one.")
		}
		if reason == "" {
			return errReasonRequired
		}
	}
	return nil
}

// needsReopenAPI is POST /api/needs/{id}/reopen: a closed task or question
// is open again. A person only.
func (s *Server) needsReopenAPI(w http.ResponseWriter, r *http.Request) {
	c, body, ok := s.needsAuth(w, r)
	if !ok {
		return
	}
	if err := decodeNeedsBody(r, body, &struct{}{}, true); err != nil {
		s.needsFailed(w, r, err)
		return
	}
	s.needsChange(w, r, c, func(it *needItem) (needEvent, error) {
		switch {
		case c.assistant:
			return needEvent{}, errAssistantNot
		case it.Kind == needApproval:
			return needEvent{}, refuse(http.StatusConflict, "cannot_reopen", "An approval cannot be reopened. Ask for it again.")
		case it.State == needOpen:
			return needEvent{}, refuse(http.StatusConflict, "already_open", "This item is already open.")
		}
		was := it.State
		reopenNeed(it)
		return needEvent{Action: needEventReopen, Actor: c.account(), Detail: was}, nil
	})
}

// needsAssignBody is the body of assign: a member id, or "" for anyone.
type needsAssignBody struct {
	Assignee *string `json:"assignee"`
}

// needsAssignAPI is POST /api/needs/{id}/assign: an open task or question
// gets an assignee, or none. A person only.
func (s *Server) needsAssignAPI(w http.ResponseWriter, r *http.Request) {
	c, body, ok := s.needsAuth(w, r)
	if !ok {
		return
	}
	var in needsAssignBody
	if err := decodeNeedsBody(r, body, &in, false); err != nil {
		s.needsFailed(w, r, err)
		return
	}
	if c.assistant {
		s.needsFailed(w, r, errAssistantNot)
		return
	}
	if in.Assignee == nil {
		s.needsFailed(w, r, refuse(http.StatusBadRequest, "bad_assignee", `Give assignee: a member id, or "" for anyone.`))
		return
	}
	var to int64
	if *in.Assignee != "" {
		var err error
		if to, err = s.teamMemberID(c.team(), *in.Assignee, "bad_assignee", "The assignee"); err != nil {
			s.needsFailed(w, r, err)
			return
		}
	}
	s.needsChange(w, r, c, func(it *needItem) (needEvent, error) {
		switch {
		case it.Kind == needApproval:
			return needEvent{}, refuse(http.StatusConflict, "cannot_assign", "An approval goes to its approvers and cannot be assigned.")
		case it.State != needOpen:
			return needEvent{}, errNeedNotOpen
		}
		it.Assignee = to
		detail := "anyone"
		if to != 0 {
			detail = subjectOf(to)
		}
		return needEvent{Action: needEventAssign, Actor: c.account(), Detail: detail}, nil
	})
}

// needsChange runs a change of the path's item and answers the item.
func (s *Server) needsChange(w http.ResponseWriter, r *http.Request, c needsCaller, f func(it *needItem) (needEvent, error)) {
	id, ok := needID(r)
	if !ok {
		s.needsFailed(w, r, ErrNotFound)
		return
	}
	it, err := s.store.ChangeNeed(c.team(), id, s.now(), f)
	if err != nil {
		s.needsFailed(w, r, err)
		return
	}
	writeNeedsJSON(w, http.StatusOK, s.needView(it))
}

// needsDecideBody is the body of decide.
type needsDecideBody struct {
	Decision string `json:"decision"`
	// Reason is why a change is declined (needs_changes.go), which its
	// requester reads; other approvals take none.
	Reason string `json:"reason,omitempty"`
}

// decideRule says whether c may decide it.
func decideRule(c needsCaller, it needItem) error {
	switch {
	case c.assistant:
		return refuse(http.StatusForbidden, "assistant_cannot_decide", "The assistant cannot approve or decline. A person must decide.")
	case it.Kind != needApproval:
		return refuse(http.StatusConflict, "not_an_approval", "Only an approval is decided. Mark this item done or dismiss it.")
	case it.State != needOpen:
		return errNeedNotOpen
	case !slices.Contains(it.Approvers, c.account()):
		return refuse(http.StatusForbidden, "not_an_approver", "You are not one of the people who can decide this approval.")
	}
	return nil
}

// needsDecideAPI is POST /api/needs/{id}/decide {decision: approve|decline}:
// an approver approves or declines an open approval. Never the assistant.
// A credential approval the console made is decided in the vault first,
// so the queue and the Credentials page never disagree.
func (s *Server) needsDecideAPI(w http.ResponseWriter, r *http.Request) {
	c, body, ok := s.needsAuth(w, r)
	if !ok {
		return
	}
	if c.assistant {
		s.needsFailed(w, r, decideRule(c, needItem{}))
		return
	}
	var in needsDecideBody
	if err := decodeNeedsBody(r, body, &in, false); err != nil {
		s.needsFailed(w, r, err)
		return
	}
	state := map[string]string{"approve": needApproved, "decline": needDeclined}[in.Decision]
	if state == "" {
		s.needsFailed(w, r, refuse(http.StatusBadRequest, "bad_decision", "decision must be approve or decline."))
		return
	}
	id, ok := needID(r)
	if !ok {
		s.needsFailed(w, r, ErrNotFound)
		return
	}
	it, err := s.store.NeedByID(c.team(), id)
	if err != nil {
		s.needsFailed(w, r, err)
		return
	}
	if err := decideRule(c, it); err != nil {
		s.needsFailed(w, r, err)
		return
	}
	if in.Reason != "" && !strings.HasPrefix(it.SourceRef, changeNeedPrefix) {
		s.needsFailed(w, r, refuse(http.StatusBadRequest, "bad_body", "Only a change's approval takes a reason."))
		return
	}
	if it.Source == sourceHatchyard && strings.HasPrefix(it.SourceRef, changeNeedPrefix) {
		if err := s.decideChangeNeed(r, c, it, state, strings.TrimSpace(in.Reason)); err != nil {
			s.needsFailed(w, r, err)
			return
		}
	} else if it.Source == sourceHatchyard {
		if err := s.decideBind(r, c, it, state); err != nil {
			s.needsFailed(w, r, err)
			return
		}
	}
	s.needsChange(w, r, c, func(it *needItem) (needEvent, error) {
		if err := decideRule(c, *it); err != nil {
			return needEvent{}, err
		}
		closeNeed(it, state, c.account(), false, "", s.now())
		return needEvent{Action: needEventDecide, Actor: c.account(), Detail: in.Decision}, nil
	})
}
