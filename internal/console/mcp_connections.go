package console

import (
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

// The MCP clients signed in to a workspace, on its "Connect your AI" page:
// each member sees their own and may disconnect them; a team admin sees
// and may disconnect everyone's. Disconnecting revokes the grant: its
// refresh token stops at once, and its last access token within 10
// minutes.

// signInSection is the keys page's sign-in part.
type signInSection struct {
	// On says this server takes sign-in tokens: MCP clients may connect
	// with the address alone.
	On   bool
	Rows []connectionRow
	// All says the rows are the whole team's (a team admin).
	All bool
}

// connectionRow is one connected client.
type connectionRow struct {
	GrantID, Client, Member, Grants, Since, LastUsed string
}

var grantIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// signInSectionFor is the section for in, or nil when the server does not
// take sign-in tokens. A store error is logged and hides the section.
func (s *Server) signInSectionFor(r *http.Request, in *Install) *signInSection {
	st := stateOf(r)
	var set sql.NullString
	err := s.store.db.QueryRow(`SELECT issuer_set_at FROM mcp_gateways WHERE install_row = ?`, in.ID).Scan(&set)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !set.Valid) {
		return nil
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "the server's sign-in state could not be read", "err", err)
		return nil
	}
	sec := &signInSection{On: true, All: s.canAdmin(r)}
	who := st.account.ID
	if sec.All {
		who = 0
	}
	conns, err := s.store.mcpConnections(in.TeamID, in.ID, who)
	if err != nil {
		s.log.ErrorContext(r.Context(), "the connected MCP clients could not be read", "err", err)
		return sec
	}
	for _, c := range conns {
		sec.Rows = append(sec.Rows, connectionRow{GrantID: c.GrantID, Client: shorten(c.ClientName), Member: shorten(c.Email),
			Grants: shorten(strings.ReplaceAll(c.Scope, " ", ", ")), Since: day(c.CreatedAt), LastUsed: day(c.LastUsedAt)})
	}
	return sec
}

// revokeConnection is POST /installs/{id}/connections/{grant}/revoke.
func (s *Server) revokeConnection(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	id := r.PathValue("grant")
	who := st.account.ID
	if s.canAdmin(r) {
		who = 0
	}
	if !grantIDPattern.MatchString(id) {
		s.renderKeys(w, r, in, http.StatusNotFound, "That app is not connected to this workspace.", "", "", nil)
		return
	}
	g, err := s.store.revokeMCPConnection(in.TeamID, in.ID, id, who, s.now())
	if errors.Is(err, ErrNotFound) {
		s.renderKeys(w, r, in, http.StatusNotFound, "That app is not connected to this workspace.", "", "", nil)
		return
	}
	if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "mcp_grant_revoked", "client "+g.ClientID+" grant "+g.ID+": disconnected in the console")
	s.renderKeys(w, r, in, http.StatusOK, "", "Disconnected. The app must sign in again to use this workspace.", "", nil)
}
