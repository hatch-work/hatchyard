package console

import (
	"errors"
	"net/http"
	"strings"

	"github.com/hatch-work/hatchyard/internal/console/credtypes"
	"github.com/hatch-work/hatchyard/internal/vault"
)

// credRow is what the pages draw for a credential. It has no value field,
// so a template cannot show a value even by mistake.
type credRow struct {
	ID        string
	Label     string
	Type      string
	TypeTitle string
	Owner     string
	Updated   string
	LastUsed  string
	Orphaned  bool
	CanEdit   bool
	CanDelete bool
}

// credTypeRow is a credential type for the pick list and the form.
type credTypeRow struct {
	Name   string
	Title  string
	Help   string
	Note   string
	Fields []credFieldRow
}

type credFieldRow struct {
	Input  string // the form field: f_<name>
	Title  string
	Secret bool
	Set    bool
	Last4  string
}

func typeRow(t *credtypes.Type) *credTypeRow {
	row := &credTypeRow{Name: t.Name, Title: t.Title, Help: t.Help, Note: t.Note}
	for _, f := range t.Fields {
		row.Fields = append(row.Fields, credFieldRow{Input: "f_" + f.Name, Title: f.Title, Secret: f.Secret})
	}
	return row
}

// member is the signed-in account as the vault sees it.
func member(r *http.Request) vault.Member { return stateOf(r).member.vaultMember() }

// credHandler serves a route that takes a credential id. It only ever gets a
// credential withCredential loaded for the signed-in member: one of their
// team's that their role lets them see.
type credHandler func(w http.ResponseWriter, r *http.Request, c *vault.Credential)

type credRoute struct {
	pattern string
	h       credHandler
}

// credentialRoutes are every route that takes a credential id. Handler
// registers them only through withCredential, and the sweep walks them.
func credentialRoutes(s *Server) []credRoute {
	return []credRoute{
		{"GET /credentials/{id}/edit", s.credentialEditPage},
		{"POST /credentials/{id}/edit", s.credentialEdit},
		{"GET /credentials/{id}/delete", s.credentialDeletePage},
		{"POST /credentials/{id}/delete", s.credentialDelete},
		{"POST /credentials/{id}/approve", s.credentialApprove},
		{"POST /credentials/{id}/decline", s.credentialDecline},
		{"POST /credentials/{id}/revoke", s.credentialRevoke},
	}
}

func (s *Server) withCredential(h credHandler) http.HandlerFunc {
	return s.requireSession(func(w http.ResponseWriter, r *http.Request) {
		c, err := s.vault.Get(r.Context(), member(r), r.PathValue("id"))
		if errors.Is(err, vault.ErrNotFound) {
			s.credentialNotFound(w)
			return
		}
		if err != nil {
			panic(err)
		}
		h(w, r, c)
	})
}

func (s *Server) credentialNotFound(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "Credential not found",
		"There is no credential at this address that you can see. Go to the Credentials page to see yours.")
}

func (s *Server) credentialForbidden(w http.ResponseWriter, c *vault.Credential) {
	msg := "Only its owner can change this credential."
	if !c.Personal() {
		msg = "Only an admin of your team can change team credentials."
	}
	if c.Orphaned() {
		msg = "This credential's owner left the team. It is kept sealed and cannot be used or changed; a team admin can delete it."
	}
	s.message(w, http.StatusForbidden, "You cannot change this credential", msg)
}

// invalidMsg is a vault refusal as a plain sentence. Vault errors never hold
// a value.
func invalidMsg(err error) string {
	msg := strings.TrimPrefix(err.Error(), vault.ErrInvalid.Error()+": ")
	if msg == "" {
		return "That is not right."
	}
	return strings.ToUpper(msg[:1]) + msg[1:] + "."
}

// ownerName says who a credential belongs to: the team, you, or a member by
// email (names caches emails by account id).
func (s *Server) ownerName(c *vault.Credential, me int64, names map[int64]string) string {
	if !c.Personal() {
		return "the team"
	}
	if c.Owner == me {
		return "you"
	}
	name, ok := names[c.Owner]
	if !ok {
		if a, err := s.store.AccountByID(c.Owner); err == nil {
			name = a.Email
		} else {
			name = "a former member"
		}
		names[c.Owner] = name
	}
	if c.Orphaned() {
		name += " (left the team)"
	}
	return name
}

func (s *Server) credRowOf(r *http.Request, c *vault.Credential, names map[int64]string) credRow {
	m := member(r)
	row := credRow{ID: c.ID, Label: c.Label, Type: c.Type, TypeTitle: c.Type, Updated: day(c.UpdatedAt), LastUsed: "never",
		Orphaned: c.Orphaned(), CanEdit: s.vault.Can(m, vault.ActionReplace, c), CanDelete: s.vault.Can(m, vault.ActionDelete, c)}
	if t, ok := s.vault.Types().Get(c.Type); ok {
		row.TypeTitle = t.Title
	}
	if !c.LastUsedAt.IsZero() {
		row.LastUsed = day(c.LastUsedAt)
	}
	row.Owner = s.ownerName(c, m.AccountID, names)
	return row
}

func (s *Server) credentialsPage(w http.ResponseWriter, r *http.Request) {
	s.renderCredentials(w, r, http.StatusOK, "")
}

func (s *Server) renderCredentials(w http.ResponseWriter, r *http.Request, status int, notice string) {
	st := stateOf(r)
	cs, err := s.vault.List(r.Context(), member(r))
	if err != nil {
		panic(err)
	}
	members, err := s.store.TeamMembers(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	names := map[int64]string{}
	for _, m := range members {
		names[m.AccountID] = m.Email
	}
	p := page{Title: "Credentials", Account: st.account, CSRF: st.session.CSRF, Notice: notice, TeamAdmin: st.member.Role == RoleAdmin}
	orphans := 0
	for _, c := range cs {
		p.Creds = append(p.Creds, s.credRowOf(r, c, names))
		if c.Orphaned() {
			orphans++
		}
	}
	if orphans > 0 && p.TeamAdmin {
		p.OrphanCreds = orphans
	}
	waiting, err := s.vault.Waiting(r.Context(), member(r))
	if err != nil {
		panic(err)
	}
	inUse, err := s.vault.InUse(r.Context(), member(r))
	if err != nil {
		panic(err)
	}
	p.Waits, p.InUse = s.ownerRows(r, waiting), s.ownerRows(r, inUse)
	s.render(w, status, "credentials", p)
}

func (s *Server) credentialNewPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	p := page{Title: "Add a credential", Account: st.account, CSRF: st.session.CSRF, TeamAdmin: st.member.Role == RoleAdmin, Scope: "me"}
	if name := r.URL.Query().Get("type"); name != "" {
		t, ok := s.vault.Types().Get(name)
		if !ok {
			s.message(w, http.StatusNotFound, "Unknown credential type", "There is no credential type by that name. Go back and pick one from the list.")
			return
		}
		p.CredType = typeRow(t)
		p.Title = "Add a " + t.Title
	} else {
		for _, t := range s.vault.Types().All() {
			p.CredTypes = append(p.CredTypes, typeRow(t))
		}
	}
	s.render(w, http.StatusOK, "credential_new", p)
}

// fieldValues reads the f_<name> fields of a type from the form.
func fieldValues(r *http.Request, t *credtypes.Type) map[string]string {
	vals := map[string]string{}
	for _, f := range t.Fields {
		vals[f.Name] = strings.TrimSpace(r.PostForm.Get("f_" + f.Name))
	}
	return vals
}

func (s *Server) credentialCreate(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	t, ok := s.vault.Types().Get(r.PostForm.Get("type"))
	if !ok {
		s.message(w, http.StatusBadRequest, "Unknown credential type", "There is no credential type by that name. Go back and pick one from the list.")
		return
	}
	label := strings.TrimSpace(r.PostForm.Get("label"))
	scope := r.PostForm.Get("scope")
	again := func(status int, msg string) {
		// The values typed are never written back into the page.
		s.render(w, status, "credential_new", page{Title: "Add a " + t.Title, Account: st.account, CSRF: st.session.CSRF, Error: msg,
			TeamAdmin: st.member.Role == RoleAdmin, CredType: typeRow(t), Label: label, Scope: scope})
	}
	if scope != "team" && scope != "me" {
		scope = "me"
	}
	c, err := s.vault.Create(r.Context(), member(r), vault.NewCredential{Type: t.Name, Label: label, Personal: scope == "me", Values: fieldValues(r, t)})
	switch {
	case errors.Is(err, vault.ErrInvalid):
		again(http.StatusBadRequest, invalidMsg(err)+" Type the values again; they are not kept after an error.")
		return
	case errors.Is(err, vault.ErrForbidden):
		again(http.StatusForbidden, "Only an admin of your team can add team credentials. Add it for yourself instead.")
		return
	case err != nil:
		panic(err)
	}
	_ = c
	http.Redirect(w, r, "/credentials", http.StatusSeeOther)
}

func (s *Server) renderCredentialEdit(w http.ResponseWriter, r *http.Request, status int, c *vault.Credential, errMsg, notice string) {
	st := stateOf(r)
	hints, err := s.vault.Hints(r.Context(), member(r), c.ID)
	if err != nil {
		panic(err)
	}
	row := s.credRowOf(r, c, map[int64]string{})
	tr := &credTypeRow{Name: c.Type, Title: row.TypeTitle}
	if t, ok := s.vault.Types().Get(c.Type); ok {
		tr.Help, tr.Note = t.Help, t.Note
	}
	for _, h := range hints {
		tr.Fields = append(tr.Fields, credFieldRow{Input: "f_" + h.Name, Title: h.Title, Secret: h.Secret, Set: h.Set, Last4: h.Last4})
	}
	s.render(w, status, "credential_edit", page{Title: "Change " + c.Label, Account: st.account, CSRF: st.session.CSRF,
		Error: errMsg, Notice: notice, Cred: &row, CredType: tr})
}

func (s *Server) credentialEditPage(w http.ResponseWriter, r *http.Request, c *vault.Credential) {
	if !s.vault.Can(member(r), vault.ActionReplace, c) {
		s.credentialForbidden(w, c)
		return
	}
	s.renderCredentialEdit(w, r, http.StatusOK, c, "", "")
}

func (s *Server) credentialEdit(w http.ResponseWriter, r *http.Request, c *vault.Credential) {
	if !s.vault.Can(member(r), vault.ActionReplace, c) {
		s.credentialForbidden(w, c)
		return
	}
	var vals map[string]string
	if t, ok := s.vault.Types().Get(c.Type); ok {
		vals = fieldValues(r, t)
	}
	nc, err := s.vault.Replace(r.Context(), member(r), c.ID, r.PostForm.Get("label"), vals)
	switch {
	case errors.Is(err, vault.ErrInvalid):
		s.renderCredentialEdit(w, r, http.StatusBadRequest, c, invalidMsg(err)+" Nothing was changed.", "")
		return
	case errors.Is(err, vault.ErrConflict):
		s.renderCredentialEdit(w, r, http.StatusConflict, c, "Someone changed this credential at the same time, so nothing was changed. Try again.", "")
		return
	case errors.Is(err, vault.ErrForbidden):
		s.credentialForbidden(w, c)
		return
	case errors.Is(err, vault.ErrNotFound):
		s.credentialNotFound(w)
		return
	case err != nil:
		panic(err)
	}
	s.renderCredentialEdit(w, r, http.StatusOK, nc, "", "Saved. Apps that use it get the new values the next time they are deployed.")
}

func (s *Server) credentialDeletePage(w http.ResponseWriter, r *http.Request, c *vault.Credential) {
	if !s.vault.Can(member(r), vault.ActionDelete, c) {
		s.credentialForbidden(w, c)
		return
	}
	st := stateOf(r)
	row := s.credRowOf(r, c, map[int64]string{})
	s.render(w, http.StatusOK, "credential_delete", page{Title: "Delete " + c.Label, Account: st.account, CSRF: st.session.CSRF, Cred: &row})
}

func (s *Server) credentialDelete(w http.ResponseWriter, r *http.Request, c *vault.Credential) {
	st := stateOf(r)
	if !s.vault.Can(member(r), vault.ActionDelete, c) {
		s.credentialForbidden(w, c)
		return
	}
	if strings.TrimSpace(r.PostForm.Get("confirm")) != c.Label {
		row := s.credRowOf(r, c, map[int64]string{})
		s.render(w, http.StatusBadRequest, "credential_delete", page{Title: "Delete " + c.Label, Account: st.account, CSRF: st.session.CSRF, Cred: &row,
			Error: "Type the credential's name exactly to delete it. Nothing was deleted."})
		return
	}
	err := s.vault.Delete(r.Context(), member(r), c.ID)
	switch {
	case errors.Is(err, vault.ErrForbidden):
		s.credentialForbidden(w, c)
		return
	case errors.Is(err, vault.ErrNotFound):
		s.credentialNotFound(w)
		return
	case err != nil:
		panic(err)
	}
	s.renderCredentials(w, r, http.StatusOK, c.Label+" was deleted. Revoke it at the provider too: Hatchyard cannot do that.")
}
