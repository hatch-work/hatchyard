package console

// Team settings (design: site environment, 5.4 and 11): choices a team
// admin makes on the Team page that every server of the team enforces,
// such as "AI may set secret values". The console keeps them; each server
// gets the whole set (PUT /api/team-settings) when an admin changes one and
// again on every issuer sweep, so a server that missed a change, or came
// back from a backup, catches up. The names and their defaults are the
// gateway model's (gateway.TeamSettingDefaults): a server that never heard
// from the console keeps every setting at its default, which denies.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// teamSettingsMigration is migration 56. A team without a row has every
// setting at its default, at version 1.
const teamSettingsMigration = `
-- The team's settings its servers enforce (teamsettings.go): values_json is
-- a JSON object of setting name to true or false (a name missing has its
-- default); version goes up with every change, and past the version of a
-- server that already had a newer one.
CREATE TABLE team_settings (
  team_id     INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  version     INTEGER NOT NULL CHECK (version >= 1),
  values_json TEXT NOT NULL DEFAULT '{}',
  updated_at  TEXT NOT NULL
);
`

// teamSettingsFirstVersion is the version of a team's settings before any
// change.
const teamSettingsFirstVersion = 1

// teamSettingWords is what the Team page says for each setting: its label
// and one sentence. Every name in gateway.TeamSettingDefaults has one (a
// test checks).
var teamSettingWords = map[string]struct{ Label, Help string }{
	gateway.TeamSettingAISecretValues: {
		Label: "Let AI tools set secret values.",
		Help:  "When off, an AI can add a secret's name and a person pastes the value here.",
	},
}

// teamSettings is a team's settings: every setting in
// gateway.TeamSettingDefaults, with its version.
type teamSettings struct {
	Version int
	Values  map[string]bool
}

// wire is s as a server takes it, with its content hash.
func (s teamSettings) wire() gateway.TeamSettings {
	return gateway.TeamSettings{Version: s.Version, ContentHash: teamSettingsHash(s.Values), Settings: maps.Clone(s.Values)}
}

// teamSettingsHash is the hex SHA-256 of values as JSON (encoding/json
// sorts the keys).
func teamSettingsHash(values map[string]bool) string {
	b, err := json.Marshal(values)
	if err != nil {
		panic(err) // a map of strings to bools always encodes
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// withDefaults is stored as every known setting: its stored value, else
// its default. Names no longer known are dropped.
func withDefaults(stored map[string]bool) map[string]bool {
	out := maps.Clone(gateway.TeamSettingDefaults)
	for k := range out {
		if v, ok := stored[k]; ok {
			out[k] = v
		}
	}
	return out
}

// TeamSettings is team teamID's settings.
func (s *Store) TeamSettings(teamID int64) (teamSettings, error) {
	return teamSettingsIn(s.db, teamID)
}

func teamSettingsIn(q queryRower, teamID int64) (teamSettings, error) {
	var (
		version int
		raw     string
	)
	err := q.QueryRow(`SELECT version, values_json FROM team_settings WHERE team_id = ?`, teamID).Scan(&version, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return teamSettings{Version: teamSettingsFirstVersion, Values: withDefaults(nil)}, nil
	}
	if err != nil {
		return teamSettings{}, err
	}
	var stored map[string]bool
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return teamSettings{}, err
	}
	return teamSettings{Version: version, Values: withDefaults(stored)}, nil
}

// putTeamSettings stores values at version for teamID.
func putTeamSettings(ex execer, teamID int64, version int, values map[string]bool, at time.Time) error {
	b, err := json.Marshal(values)
	if err != nil {
		return err
	}
	_, err = ex.Exec(`INSERT INTO team_settings (team_id, version, values_json, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (team_id) DO UPDATE SET version = excluded.version, values_json = excluded.values_json, updated_at = excluded.updated_at`,
		teamID, version, string(b), ts(at))
	return err
}

// SetTeamSetting sets one of team teamID's settings to value for account
// accountID, in one transaction with its audit line (who, old and new).
// It reports whether anything changed; an unknown name is an error.
func (s *Store) SetTeamSetting(teamID, accountID int64, name string, value bool, at time.Time) (bool, error) {
	if _, known := gateway.TeamSettingDefaults[name]; !known {
		return false, errors.New("unknown team setting " + name)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	cur, err := teamSettingsIn(tx, teamID)
	if err != nil {
		return false, err
	}
	old := cur.Values[name]
	if old == value {
		return false, nil
	}
	cur.Values[name] = value
	if err := putTeamSettings(tx, teamID, cur.Version+1, cur.Values, at); err != nil {
		return false, err
	}
	detail := "team " + strconv.FormatInt(teamID, 10) + ": " + name + " " + onOff(old) + " → " + onOff(value)
	if err := auditTo(tx, accountID, "team_setting_changed", detail, at); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// onOff is a setting's value in the audit log.
func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// RaiseTeamSettingsVersion makes team teamID's settings version at least
// atLeast, keeping its values: a server already had a newer version than the
// console (the console's database came back from an older backup).
func (s *Store) RaiseTeamSettingsVersion(teamID int64, atLeast int, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cur, err := teamSettingsIn(tx, teamID)
	if err != nil {
		return err
	}
	if cur.Version >= atLeast {
		return nil
	}
	if err := putTeamSettings(tx, teamID, atLeast, cur.Values, at); err != nil {
		return err
	}
	return tx.Commit()
}

// allInstalls is every install of every team.
func (s *Store) allInstalls() ([]Install, error) {
	rows, err := s.db.Query(`SELECT ` + installColumns + ` FROM installs ORDER BY team_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Install
	for rows.Next() {
		in, err := scanInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// teamSettingsUnoffered remembers the servers whose gateway has no team
// settings route (404), so that is logged once per server, not at every
// sweep.
type teamSettingsUnoffered struct {
	mu   sync.Mutex
	seen map[string]bool
}

// first says whether install row id is noted now for the first time.
func (u *teamSettingsUnoffered) first(id string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.seen[id] {
		return false
	}
	if u.seen == nil {
		u.seen = map[string]bool{}
	}
	u.seen[id] = true
	return true
}

// forget drops install row id, so a server upgraded since is logged
// again should it lose the route.
func (u *teamSettingsUnoffered) forget(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.seen, id)
}

// pushTeamSettings sends in's server its team's settings. A server that
// already has a newer version (409 stale) has the console's version raised
// past it and is sent the settings once more. A server without the route
// (404) is logged once and left alone: it keeps every setting at its
// default.
func (s *Server) pushTeamSettings(ctx context.Context, in *Install) error {
	c, ok := s.installClient(in)
	if !ok {
		return errKeyUnopened
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	for try := 0; ; try++ {
		cur, err := s.store.TeamSettings(in.TeamID)
		if err != nil {
			return err
		}
		_, err = c.PutTeamSettings(ctx, cur.wire())
		if have, stale := client.StaleHave(err); stale && try == 0 {
			if err := s.store.RaiseTeamSettingsVersion(in.TeamID, have+1, s.now()); err != nil {
				return err
			}
			continue
		}
		switch {
		case err == nil:
			s.settingsUnoffered.forget(in.ID)
			return nil
		case client.StatusCode(err) == http.StatusNotFound:
			if s.settingsUnoffered.first(in.ID) {
				s.log.InfoContext(ctx, "a server takes no team settings yet, so it keeps every one at its default until it is upgraded", "install", in.ID)
			}
			return nil
		}
		return err
	}
}

// pushTeamSettingsAll sends every install of team teamID its settings.
// A failure is logged: the issuer sweep sends them again.
//
// missed says some server did not get them now; the issuer sweep sends
// them again.
func (s *Server) pushTeamSettingsAll(ctx context.Context, teamID int64) (missed bool) {
	ins, err := s.store.ListInstalls(teamID)
	if err != nil {
		s.log.ErrorContext(ctx, "the team's servers could not be listed to send its settings", "err", err)
		return true
	}
	for i := range ins {
		if !s.pushTeamSettingsLogged(ctx, &ins[i]) {
			missed = true
		}
	}
	return missed
}

// pushTeamSettingsLogged is pushTeamSettings with a failure logged; it
// says the server got them.
func (s *Server) pushTeamSettingsLogged(ctx context.Context, in *Install) bool {
	if err := s.pushTeamSettings(ctx, in); err != nil {
		s.log.WarnContext(ctx, "a server could not be sent its team's settings; the issuer sweep tries again", "install", in.ID, "err", err)
		return false
	}
	return true
}

// syncTeamSettings sends every server its team's settings: the periodic
// resync, run by the issuer sweep.
func (s *Server) syncTeamSettings(ctx context.Context) {
	ins, err := s.store.allInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "the servers could not be listed to send their teams' settings", "err", err)
		return
	}
	for i := range ins {
		if ctx.Err() != nil {
			return
		}
		s.pushTeamSettingsLogged(ctx, &ins[i])
	}
}

// teamSettingRow is one setting on the Team page.
type teamSettingRow struct {
	Name, Label, Help string
	On                bool
}

// teamSettingRows are team teamID's settings for the Team page, by name.
func (s *Server) teamSettingRows(teamID int64) ([]teamSettingRow, error) {
	cur, err := s.store.TeamSettings(teamID)
	if err != nil {
		return nil, err
	}
	var out []teamSettingRow
	for _, name := range slices.Sorted(maps.Keys(cur.Values)) {
		w := teamSettingWords[name]
		out = append(out, teamSettingRow{Name: name, Label: w.Label, Help: w.Help, On: cur.Values[name]})
	}
	return out, nil
}

// teamSettingsSubmit is POST /team/settings, for team admins (the route
// says so): every setting from its checkbox, an unticked box being off.
// Each change is saved and audited, then every server of the team is sent
// the settings.
func (s *Server) teamSettingsSubmit(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	me := st.member
	changed := false
	for _, name := range slices.Sorted(maps.Keys(gateway.TeamSettingDefaults)) {
		did, err := s.store.SetTeamSetting(me.TeamID, st.account.ID, name, r.PostForm.Get(name) == "on", s.now())
		if err != nil {
			panic(err)
		}
		changed = changed || did
	}
	notice := "Nothing changed."
	if changed {
		notice = "Saved. Your team's servers use it from now on."
		if s.pushTeamSettingsAll(r.Context(), me.TeamID) {
			notice = "Saved. A server that couldn't be reached right now gets it within " + plainMinutes(issuerSweepEvery.Minutes()) + "."
		}
	}
	s.renderTeam(w, r, http.StatusOK, "", notice, "")
}
