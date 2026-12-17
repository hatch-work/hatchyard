package console

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	// maxKeyName bounds a key name; the gateway sets no bound of its own.
	maxKeyName = 64
	// maxListedKeys is how many keys the keys page draws.
	maxListedKeys = 200
	// Each account may create at most keysPerHour keys in any hour, counting
	// every attempt that reaches the gateway.
	keyWindow   = time.Hour
	keysPerHour = 20
)

// keyNamePattern is the gateway's rule for a key name, and for each half of a
// grant: lower-case letters, digits and dashes, starting with a letter.
var keyNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

const keyNameRule = "Give the key a name of up to 64 characters: lower-case letters, digits and dashes, starting with a letter, such as claude-laptop."

type keyLimit struct {
	mu sync.Mutex
	w  *window
}

func newKeyLimit() *keyLimit { return &keyLimit{w: newWindow(keysPerHour, keyWindow)} }

// take counts one attempt for the account and reports whether it may go ahead.
func (l *keyLimit) take(accountID int64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := strconv.FormatInt(accountID, 10)
	if l.w.full(key, now) {
		return false
	}
	l.w.add(key, now)
	return true
}

type keyRow struct {
	Name string
	// Grants is what the key may do, each grant shortened.
	Grants []string
	// Created and LastUsed are how long ago, such as "3 days ago", and
	// CreatedAt and LastUsedAt the full times, for a title and datetime.
	Created, CreatedAt, CreatedISO    string
	LastUsed, LastUsedAt, LastUsedISO string
	Revoked                           bool
	Operator                          bool // never revoked from the console
	// Overview is the console's own read-only key for the team overview.
	Overview bool
	// UsedBy is a plain note, shown in place of Revoke, for a key the
	// platform itself depends on.
	UsedBy string
	// RevokeName is set only for a live key the console may revoke.
	RevokeName string
	// Changes is how the key's changes are decided, for a team admin on
	// a key made for an AI tool (changequeue_keys.go).
	Changes *keyChangeRow
}

type grantChoice struct {
	Value string
	// Label says in plain words what the grant allows, where its name
	// alone does not; else "".
	Label   string
	Checked bool
	// Scope is the part of Value after the colon, as a group lists it.
	Scope string
}

// grantGroup is one building block's grants on the keys page's form: its
// name, its title, and its scopes from least to most power. Notes are the
// labels of the scopes whose names alone don't say what they allow.
type grantGroup struct {
	Name, Title string
	Grants      []grantChoice
	Notes       []grantChoice
}

// grantGroupsOf groups grants, in grantChoices' order, by building block.
func grantGroupsOf(grants []grantChoice) []grantGroup {
	var out []grantGroup
	for _, g := range grants {
		name, scope, _ := strings.Cut(g.Value, ":")
		g.Scope = scope
		if len(out) == 0 || out[len(out)-1].Name != name {
			out = append(out, grantGroup{Name: name, Title: bundleTitle(name)})
		}
		last := &out[len(out)-1]
		last.Grants = append(last.Grants, g)
		if g.Label != "" {
			last.Notes = append(last.Notes, g)
		}
	}
	return out
}

// createdKey is what the one page that shows a new key draws.
type createdKey struct {
	Name   string
	Key    string
	Grants string
	MCPURL string
}

// grantChoices are the grants a key may be given on this gateway: every
// scope of every installed bundle, plus scans:report. The word operator is
// never among them.
func grantChoices(bundles []gateway.Bundle) []string {
	set := map[string]bool{gateway.ScansReportGrant: true}
	for _, b := range bundles {
		if !keyNamePattern.MatchString(b.Name) {
			continue
		}
		for scope := range b.Scopes {
			if keyNamePattern.MatchString(scope) && scope != gateway.OperatorGrant {
				set[b.Name+":"+scope] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for g := range set {
		out = append(out, g)
	}
	// By building block, then from least to most power: read, propose,
	// write, merge, admin.
	sort.Slice(out, func(i, j int) bool {
		bi, si, _ := strings.Cut(out[i], ":")
		bj, sj, _ := strings.Cut(out[j], ":")
		if bi != bj {
			return bi < bj
		}
		return scopeLess(si, sj)
	})
	return out
}

// platformKeyNote says what a key the platform depends on is used by, or ""
// for an ordinary client key. A building block's key is named
// "<building block>-<secret>" (see the installer); the console's overview
// keys carry overviewKeyPrefix and the observer grant.
func platformKeyNote(k gateway.Key, bundles []gateway.Bundle) string {
	if k.IsObserver() && strings.HasPrefix(k.Name, overviewKeyPrefix+"-") {
		return "Used by this console."
	}
	for _, b := range bundles {
		if b.Name != "" && strings.HasPrefix(k.Name, b.Name+"-") {
			return "Used by " + b.Name + ". It is replaced when that building block is upgraded."
		}
	}
	return ""
}

func mcpURL(gatewayURL string) string { return strings.TrimRight(gatewayURL, "/") + "/mcp" }

// mcpURLFor is the workspace's MCP address as the pages show it. An
// address made from the server's IP is never shown, to anyone, site admins
// included: the page says the address is being set up instead.
func mcpURLFor(in *Install) string {
	if _, ipBased := stackDomainOf(in.URL); ipBased {
		return ""
	}
	return mcpURL(in.URL)
}

// keysPage lists keys and offers the create form.
func (s *Server) keysPage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.renderKeys(w, r, in, http.StatusOK, "", "", "", nil)
}

func (s *Server) renderKeys(w http.ResponseWriter, r *http.Request, in *Install, status int, errMsg, notice, name string, checked map[string]bool) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Connect your AI", Account: st.account, CSRF: st.session.CSRF, Install: &row, Error: errMsg, Notice: notice, Name: name, MCPURL: mcpURLFor(in),
		TeamAdmin: s.canAdmin(r)}
	p.SignIn = s.signInSectionFor(r, in)
	c, ok := s.installClient(in)
	if !ok {
		p.Reach = s.keyUnreadableNote(r, in)
		s.render(w, status, "keys", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*gatewayTimeout)
	defer cancel()
	bundles, errB := c.ListBundles(ctx)
	keys, errK := c.ListKeys(ctx)
	if errB != nil || errK != nil {
		p.Reach = s.reachNoteOf(r, in, errB, errK)
	}
	if errB == nil {
		for _, g := range grantChoices(bundles) {
			p.Grants = append(p.Grants, grantChoice{Value: g, Label: grantLabelOf(g), Checked: checked[g]})
		}
		p.GrantGroups = grantGroupsOf(p.Grants)
	}
	var apps []string
	var members map[string]Membership
	if errK == nil && p.TeamAdmin {
		if got, err := c.ListApps(ctx); err == nil {
			apps = appNames(got)
		}
		members = s.membersByAccount(in.TeamID)
	}
	if errK == nil {
		p.KeysRead = true
		now := s.now()
		for _, k := range keys[:min(len(keys), maxListedKeys)] {
			kr := keyRow{Name: shorten(k.Name), Revoked: k.Revoked, Operator: k.IsOperator(),
				Overview: k.IsObserver() && strings.HasPrefix(k.Name, overviewKeyPrefix+"-")}
			for _, g := range k.Grants {
				kr.Grants = append(kr.Grants, shorten(g))
			}
			if !k.CreatedAt.IsZero() {
				kr.Created, kr.CreatedAt, kr.CreatedISO = agoText(now, k.CreatedAt), day(k.CreatedAt), k.CreatedAt.UTC().Format(time.RFC3339)
			}
			if !k.LastUsedAt.IsZero() {
				kr.LastUsed, kr.LastUsedAt, kr.LastUsedISO = agoText(now, k.LastUsedAt), day(k.LastUsedAt), k.LastUsedAt.UTC().Format(time.RFC3339)
			}
			if !k.Revoked && !k.IsOperator() {
				kr.UsedBy = platformKeyNote(k, bundles)
			}
			if !k.Revoked && !k.IsOperator() && kr.UsedBy == "" && keyNamePattern.MatchString(k.Name) {
				kr.RevokeName = k.Name
				if p.TeamAdmin && aiKey(k) {
					kr.Changes = s.keyChangeRowOf(r, in, k, apps, members)
				}
			}
			p.Keys = append(p.Keys, kr)
		}
	}
	s.render(w, status, "keys", p)
}

// createKey makes a client key on the gateway and shows it once. The key
// goes into the response page and nowhere else: not the log, not the audit
// table, not the console's database.
func (s *Server) createKey(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	st := stateOf(r)
	name := r.PostForm.Get("name")
	checked := map[string]bool{}
	for _, g := range r.PostForm["grant"] {
		checked[g] = true
	}
	again := func(status int, msg string) { s.renderKeys(w, r, in, status, msg, "", name, checked) }
	if !keyNamePattern.MatchString(name) || len(name) > maxKeyName {
		again(http.StatusBadRequest, keyNameRule)
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*gatewayTimeout)
	defer cancel()
	bundles, err := c.ListBundles(ctx)
	if err != nil {
		again(http.StatusBadGateway, s.problemText(r, in, err))
		return
	}
	// The allowed list is computed here, from what the gateway has installed,
	// not read from the form: operator and anything unknown is refused.
	allowed := map[string]bool{}
	for _, g := range grantChoices(bundles) {
		allowed[g] = true
	}
	var grants []string
	seen := map[string]bool{}
	for _, g := range r.PostForm["grant"] {
		if !allowed[g] {
			again(http.StatusBadRequest, "That key cannot have the grant "+shorten(g)+". Choose from the tools listed on this page. The operator key is only made on the box.")
			return
		}
		if !seen[g] {
			seen[g] = true
			grants = append(grants, g)
		}
	}
	if len(grants) == 0 {
		again(http.StatusBadRequest, "Tick at least one thing this key may do.")
		return
	}
	if !s.keyCreates.take(st.account.ID, s.now()) {
		again(http.StatusTooManyRequests, "You have made 20 keys an hour already. Wait a while, then try again.")
		return
	}
	plain, made, err := c.CreateKey(ctx, name, grants)
	if err != nil {
		if client.StatusCode(err) == http.StatusBadRequest {
			again(http.StatusBadRequest, "The gateway did not make the key: "+shorten(err.Error()))
			return
		}
		again(http.StatusBadGateway, s.problemText(r, in, err))
		return
	}
	s.audit(st.account.ID, "key_created", "install "+in.ID+" key "+name)
	s.setKeyOwner(ctx, c, in, made.Name, st.account.ID)
	row := rowOf(*in)
	p := page{Title: "Your new key", Account: st.account, CSRF: st.session.CSRF, Install: &row,
		NewKey: &createdKey{Name: shorten(made.Name), Key: plain, Grants: shorten(strings.Join(made.Grants, ", ")), MCPURL: mcpURLFor(in)}}
	s.render(w, http.StatusOK, "key_created", p)
}

// revokeKey asks first, then revokes: the first POST draws the question, a
// second POST with confirm=yes does it.
func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	st := stateOf(r)
	name := r.PathValue("name")
	again := func(status int, msg string) { s.renderKeys(w, r, in, status, msg, "", "", nil) }
	if !keyNamePattern.MatchString(name) || len(name) > maxKeyName {
		again(http.StatusBadRequest, "That is not a key name.")
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*gatewayTimeout)
	defer cancel()
	keys, err := c.ListKeys(ctx)
	if err != nil {
		again(http.StatusBadGateway, s.problemText(r, in, err))
		return
	}
	var target *gateway.Key
	for i := range keys {
		if keys[i].Name == name && !keys[i].Revoked {
			target = &keys[i]
			break
		}
	}
	if target == nil {
		again(http.StatusNotFound, "There is no live key called "+name+" on this gateway.")
		return
	}
	if target.IsOperator() {
		again(http.StatusBadRequest, "The operator key is not revoked from the console, because the console uses it. Revoke it on the box if you mean to.")
		return
	}
	bundles, err := c.ListBundles(ctx)
	if err != nil {
		again(http.StatusBadGateway, s.problemText(r, in, err))
		return
	}
	if note := platformKeyNote(*target, bundles); note != "" {
		again(http.StatusBadRequest, note)
		return
	}
	row := rowOf(*in)
	if r.PostForm.Get("confirm") != "yes" {
		p := page{Title: "Revoke " + name + "?", Account: st.account, CSRF: st.session.CSRF, Install: &row, Name: name}
		s.render(w, http.StatusOK, "key_revoke", p)
		return
	}
	if err := c.RevokeKey(ctx, name); err != nil {
		if client.StatusCode(err) == http.StatusNotFound {
			again(http.StatusNotFound, "There is no live key called "+name+" on this gateway.")
			return
		}
		again(http.StatusBadGateway, s.problemText(r, in, err))
		return
	}
	s.audit(st.account.ID, "key_revoked", "install "+in.ID+" key "+name)
	s.renderKeys(w, r, in, http.StatusOK, "", "The key "+name+" was revoked. Anything using it stops working now.", "", nil)
}
