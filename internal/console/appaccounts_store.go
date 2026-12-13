package console

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Per-member app accounts (design: app accounts, phase 1): each app or
// bundle on a server that turned on personal sign-in has its own sign-in
// client, and the console keeps the copy of each app's list of people the
// server last sent, which it checks at every sign-in and refresh.

// appAccountsMigration is migration 54. It comes after doorMigration.
const appAccountsMigration = `
-- App sign-in clients (appaccounts_*.go). Each row is the client of one app
-- (app: its 32-hex id) or one bundle (app: bundle:gitea or bundle:jenkins)
-- on the server whose gateway is gateway_id, the n of ?install=<n> its door
-- client calls with. client_id is the row in oauth_clients: a<n> for an
-- app, n taken from app_client_seq (never used twice, and from 10 on, as a
-- client id has at least 3 characters), and b<gateway_id>-<bundle> for a
-- bundle.
CREATE TABLE app_client_seq (n INTEGER PRIMARY KEY AUTOINCREMENT);
INSERT INTO sqlite_sequence (name, seq) VALUES ('app_client_seq', 9);
CREATE TABLE app_clients (
  client_id  TEXT PRIMARY KEY,
  gateway_id INTEGER NOT NULL REFERENCES mcp_gateways(id) ON DELETE CASCADE,
  app        TEXT NOT NULL,
  created_at TEXT NOT NULL,
  UNIQUE (gateway_id, app));
CREATE TRIGGER app_clients_gone AFTER DELETE ON app_clients
BEGIN DELETE FROM oauth_clients WHERE id = OLD.client_id; END;
-- The server's latest copy of who may sign in to each of its apps (PUT
-- /api/door/people). member_scope is team (every member) or listed (the
-- members in members_json, a JSON array of account ids, and the team's
-- admins). roles_json is a JSON object of account id to admin, developer
-- or reader: a person's role on this app when it is not their team role.
-- An app with no row here signs nobody in.
CREATE TABLE app_people (
  gateway_id   INTEGER NOT NULL REFERENCES mcp_gateways(id) ON DELETE CASCADE,
  app          TEXT NOT NULL,
  member_scope TEXT NOT NULL CHECK (member_scope IN ('team','listed')),
  members_json TEXT NOT NULL DEFAULT '[]',
  roles_json   TEXT NOT NULL DEFAULT '{}',
  PRIMARY KEY (gateway_id, app));
-- The version of the copy last taken from each server; an older one is
-- refused.
CREATE TABLE app_people_version (
  gateway_id INTEGER PRIMARY KEY REFERENCES mcp_gateways(id) ON DELETE CASCADE,
  version    INTEGER NOT NULL);
`

// appPeopleHashMigration is migration 55: the content of the copy last
// taken from each server, as peopleHash, so a copy sent again with the
// same version but other content is refused, not lost. Rows from before
// it have an empty one.
const appPeopleHashMigration = `
ALTER TABLE app_people_version ADD COLUMN content_hash TEXT NOT NULL DEFAULT '';
`

const (
	// bundlePrefix starts the app value of a bundle: bundle:gitea.
	bundlePrefix = "bundle:"
	// appClientName is the name an app's sign-in client is stored with.
	appClientName = "An app on your team's server"
)

// appBundles are the bundles that may have a sign-in client.
var appBundles = []string{"gitea", "jenkins"}

var (
	// appClientRE is an app's or a bundle's sign-in client id.
	appClientRE = regexp.MustCompile(`^(a[1-9][0-9]{0,17}|b[1-9][0-9]{0,17}-(gitea|jenkins))$`)
	// appIDRE is an app's id on its server.
	appIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// keptAppIDRE is every id `client add` may not take, as an app's or a
	// bundle's client might one day have it.
	keptAppIDRE = regexp.MustCompile(`^(a[0-9]+|b[0-9]+-.*)$`)
)

// isAppClientID says whether id is an app's or a bundle's sign-in client.
func isAppClientID(id string) bool { return appClientRE.MatchString(id) }

// isFirstPartyClientID says whether id is a client the console makes for
// a team's server: its front door, or one of its apps.
func isFirstPartyClientID(id string) bool { return isDoorClientID(id) || isAppClientID(id) }

// appValueOK says whether app names an app (32 lower-case hex) or a bundle
// that may have a sign-in client.
func appValueOK(app string) bool {
	if appIDRE.MatchString(app) {
		return true
	}
	b, ok := strings.CutPrefix(app, bundlePrefix)
	return ok && slices.Contains(appBundles, b)
}

// bundleClientID is the client id of bundle app (bundle:<name>) on gateway
// gatewayID, or "" for an app.
func bundleClientID(gatewayID int64, app string) string {
	b, ok := strings.CutPrefix(app, bundlePrefix)
	if !ok {
		return ""
	}
	return "b" + strconv.FormatInt(gatewayID, 10) + "-" + b
}

// maxAppClients is the most app clients one server may have: 200 apps,
// the most a people list names, and room for the bundles.
const maxAppClients = 220

// appIDTries is how many numbers an app's new client id may try when a
// hand-made client already holds one (from before such ids were kept).
const appIDTries = 5

var (
	// errBadAppClientID is an app client id that would not be one.
	errBadAppClientID = errors.New("the app's sign-in client id would not be valid")
	// errTooManyAppClients is a new client past maxAppClients.
	errTooManyAppClients = errors.New("the server has as many app sign-in clients as it may")
)

// appClientIDTaken is a new client's id that a hand-made client already
// holds.
type appClientIDTaken struct{ ID string }

func (e appClientIDTaken) Error() string {
	return "the sign-in client id " + e.ID + " is already taken by a client made by hand"
}

// putAppClient makes the sign-in client of app on gateway gatewayID with
// the secret whose hash is secretHash and the redirect addresses uris, or,
// when it already exists, sets its redirect addresses and turns it on,
// keeping its id and secret. It reports the id and whether it was made now.
//
// Asked again for a client the operator turned off by hand (`client
// disable`), it turns it back on, as the door client is: the server's call
// is the team's own choice. The operator's way to stop a server's sign-ins
// is to turn off its door client, without which the server can make no
// call here at all.
//
// A new client past maxAppClients is errTooManyAppClients. A new app's
// number that a hand-made client already holds moves on to the next, at
// most appIDTries times; a bundle's id that one holds is appClientIDTaken.
func (s *Store) putAppClient(gatewayID int64, app, secretHash string, uris []string, now time.Time) (string, bool, error) {
	b, err := json.Marshal(nonNil(uris))
	if err != nil {
		return "", false, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRow(`SELECT client_id FROM app_clients WHERE gateway_id = ? AND app = ?`, gatewayID, app).Scan(&id)
	switch {
	case err == nil:
		if err := oneRow(tx.Exec(`UPDATE oauth_clients SET redirect_uris = ?, disabled = 0 WHERE id = ?`, string(b), id)); err != nil {
			return "", false, err
		}
		return id, false, tx.Commit()
	case !errors.Is(err, sql.ErrNoRows):
		return "", false, err
	}
	var count int
	if err := tx.QueryRow(`SELECT count(*) FROM app_clients WHERE gateway_id = ?`, gatewayID).Scan(&count); err != nil {
		return "", false, err
	}
	if count >= maxAppClients {
		return "", false, errTooManyAppClients
	}
	free := func(id string) (bool, error) {
		var n int
		err := tx.QueryRow(`SELECT count(*) FROM oauth_clients WHERE id = ?`, id).Scan(&n)
		return n == 0, err
	}
	id = bundleClientID(gatewayID, app)
	if id != "" {
		ok, err := free(id)
		if err != nil {
			return "", false, err
		}
		if !ok {
			return "", false, appClientIDTaken{id}
		}
	} else {
		for try := 0; ; try++ {
			if try == appIDTries {
				return "", false, appClientIDTaken{id}
			}
			res, err := tx.Exec(`INSERT INTO app_client_seq DEFAULT VALUES`)
			if err != nil {
				return "", false, err
			}
			n, err := res.LastInsertId()
			if err != nil {
				return "", false, err
			}
			id = "a" + strconv.FormatInt(n, 10)
			ok, err := free(id)
			if err != nil {
				return "", false, err
			}
			if ok {
				break
			}
		}
	}
	if !isAppClientID(id) || !slugRE.MatchString(id) {
		return "", false, errBadAppClientID
	}
	if _, err := tx.Exec(`INSERT INTO oauth_clients (id, name, secret_hash, redirect_uris, logout_uris, after_signup_uri, dev, created_at)
		VALUES (?, ?, ?, ?, '[]', '', 0, ?)`, id, appClientName, secretHash, string(b), ts(now)); err != nil {
		return "", false, err
	}
	if _, err := tx.Exec(`INSERT INTO app_clients (client_id, gateway_id, app, created_at) VALUES (?, ?, ?, ?)`, id, gatewayID, app, ts(now)); err != nil {
		return "", false, err
	}
	return id, true, tx.Commit()
}

// endAppClient turns app's client on gateway gatewayID off, revoking every
// grant it holds with their tokens, and drops the app's people list, in
// one transaction. It reports the client id, "" when there was none.
func (s *Store) endAppClient(gatewayID int64, app string, at time.Time) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM app_people WHERE gateway_id = ? AND app = ?`, gatewayID, app); err != nil {
		return "", err
	}
	var id string
	err = tx.QueryRow(`SELECT client_id FROM app_clients WHERE gateway_id = ? AND app = ?`, gatewayID, app).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if id != "" {
		if _, err := tx.Exec(`UPDATE oauth_clients SET disabled = 1 WHERE id = ?`, id); err != nil {
			return "", err
		}
		if err := revokeClientGrants(tx, id, at); err != nil {
			return "", err
		}
	}
	return id, tx.Commit()
}

// errStalePeople is a people list older than the last one taken.
var errStalePeople = errors.New("the people list is older than the last one taken")

// replaceAppPeople makes apps the whole people list of gateway gatewayID,
// at version, in one transaction: every app not in apps loses its row. A
// version below the last one taken is errStalePeople, and the same version
// again changes nothing; both report the last version taken.
func (s *Store) replaceAppPeople(gatewayID, version int64, apps []appPeople) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var (
		have    int64
		hadHash string
	)
	err = tx.QueryRow(`SELECT version, content_hash FROM app_people_version WHERE gateway_id = ?`, gatewayID).Scan(&have, &hadHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	hash, err := peopleHash(apps)
	if err != nil {
		return 0, err
	}
	if version < have {
		return have, errStalePeople
	}
	if version == have {
		// The same copy again changes nothing. Other content under the same
		// version (a server restored from a backup, say) is refused like an
		// older one, so the server moves past it; a row from before the
		// hash has none, and is refused too.
		if hadHash != "" && hadHash == hash {
			return have, nil
		}
		return have, errStalePeople
	}
	if _, err := tx.Exec(`DELETE FROM app_people WHERE gateway_id = ?`, gatewayID); err != nil {
		return 0, err
	}
	for _, a := range apps {
		members, err := json.Marshal(nonNilInts(a.Members))
		if err != nil {
			return 0, err
		}
		roles := a.Roles
		if roles == nil {
			roles = map[string]string{}
		}
		rb, err := json.Marshal(roles)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`INSERT INTO app_people (gateway_id, app, member_scope, members_json, roles_json) VALUES (?, ?, ?, ?, ?)`,
			gatewayID, a.App, a.MemberScope, string(members), string(rb)); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(`INSERT INTO app_people_version (gateway_id, version, content_hash) VALUES (?, ?, ?)
		ON CONFLICT (gateway_id) DO UPDATE SET version = excluded.version, content_hash = excluded.content_hash`, gatewayID, version, hash); err != nil {
		return 0, err
	}
	return version, tx.Commit()
}

// peopleHash is the hex SHA-256 of apps in a canonical form: sorted by
// app, each app's members sorted, roles sorted by key (encoding/json
// sorts map keys), and no members or roles the same as empty ones.
func peopleHash(apps []appPeople) (string, error) {
	type canon struct {
		App     string            `json:"app"`
		Scope   string            `json:"member_scope"`
		Members []int64           `json:"members"`
		Roles   map[string]string `json:"roles"`
	}
	out := make([]canon, 0, len(apps))
	for _, a := range apps {
		members := slices.Clone(nonNilInts(a.Members))
		slices.Sort(members)
		roles := a.Roles
		if roles == nil {
			roles = map[string]string{}
		}
		out = append(out, canon{a.App, a.MemberScope, members, roles})
	}
	slices.SortFunc(out, func(x, y canon) int { return strings.Compare(x.App, y.App) })
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func nonNilInts(s []int64) []int64 {
	if s == nil {
		return []int64{}
	}
	return s
}

// appPeopleOf is app's people list on gateway gatewayID, or ErrNotFound.
func appPeopleOf(q queryRower, gatewayID int64, app string) (appPeople, error) {
	p := appPeople{App: app}
	var members, roles string
	err := q.QueryRow(`SELECT member_scope, members_json, roles_json FROM app_people WHERE gateway_id = ? AND app = ?`, gatewayID, app).
		Scan(&p.MemberScope, &members, &roles)
	if errors.Is(err, sql.ErrNoRows) {
		return appPeople{}, ErrNotFound
	}
	if err != nil {
		return appPeople{}, err
	}
	if err := json.Unmarshal([]byte(members), &p.Members); err != nil {
		return appPeople{}, err
	}
	if err := json.Unmarshal([]byte(roles), &p.Roles); err != nil {
		return appPeople{}, err
	}
	return p, nil
}
