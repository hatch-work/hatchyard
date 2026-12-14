package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ErrAppTaken is a second app with the same name (or namespace).
var ErrAppTaken = errors.New("an app with that name exists")

const appColumns = `id, name, recipe, recipe_version, recipe_revision, recipe_sha256, namespace, size, config_json, state, message, hosts_json, hash_key, created_by, created_at, updated_at, placed, data_kept, extra_hosts_json, template, upgrade_version, upgrade_revision, upgrade_sha256, wires_json, deps_json, sleep_override, last_request, asleep_json, prefixes_json, stopped_json, allow_json, access_json`

// scanApp reads one app row. The hash key is returned beside the app, never
// inside it, so an App can be written to any answer without leaking it.
func scanApp(row interface{ Scan(...any) error }) (model.App, string, error) {
	var a model.App
	var cfg, hosts, extra, created, updated, hashKey, wires, deps, lastReq, asleep, prefixes, stopped, allow, access string
	var placed, kept int
	var up model.AppRevision
	if err := row.Scan(&a.ID, &a.Name, &a.Recipe, &a.RecipeVersion, &a.RecipeRevision, &a.RecipeSHA256, &a.Namespace, &a.Size,
		&cfg, &a.State, &a.Message, &hosts, &hashKey, &a.CreatedBy, &created, &updated, &placed, &kept, &extra, &a.Template,
		&up.Version, &up.Revision, &up.SHA256, &wires, &deps, &a.SleepOverride, &lastReq, &asleep, &prefixes, &stopped, &allow, &access); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return a, "", ErrNotFound
		}
		return a, "", err
	}
	if up.SHA256 != "" {
		a.UpgradeTo = &up
	}
	a.Config = map[string]string{}
	if err := json.Unmarshal([]byte(cfg), &a.Config); err != nil {
		return a, "", fmt.Errorf("app %s config: %w", a.ID, err)
	}
	a.Hosts = []string{}
	if err := json.Unmarshal([]byte(hosts), &a.Hosts); err != nil {
		return a, "", fmt.Errorf("app %s hosts: %w", a.ID, err)
	}
	a.ExtraHosts = []string{}
	if err := json.Unmarshal([]byte(extra), &a.ExtraHosts); err != nil {
		return a, "", fmt.Errorf("app %s extra hosts: %w", a.ID, err)
	}
	if err := json.Unmarshal([]byte(prefixes), &a.Prefixes); err != nil {
		return a, "", fmt.Errorf("app %s host prefixes: %w", a.ID, err)
	}
	if len(a.Prefixes) == 0 {
		a.Prefixes = nil
	}
	if err := json.Unmarshal([]byte(wires), &a.Wires); err != nil {
		return a, "", fmt.Errorf("app %s wires: %w", a.ID, err)
	}
	if len(a.Wires) == 0 {
		a.Wires = nil
	}
	if err := json.Unmarshal([]byte(deps), &a.Dependencies); err != nil {
		return a, "", fmt.Errorf("app %s dependencies: %w", a.ID, err)
	}
	if len(a.Dependencies) == 0 {
		a.Dependencies = nil
	}
	if asleep != "" {
		a.Asleep = &model.AppAsleep{}
		if err := json.Unmarshal([]byte(asleep), a.Asleep); err != nil {
			return a, "", fmt.Errorf("app %s sleep record: %w", a.ID, err)
		}
	}
	if stopped != "" {
		a.Stopped = &model.AppStopped{}
		if err := json.Unmarshal([]byte(stopped), a.Stopped); err != nil {
			return a, "", fmt.Errorf("app %s stop record: %w", a.ID, err)
		}
		a.StoppedAt = a.Stopped.Since
	}
	if err := readAllow(&a, allow); err != nil {
		return a, "", err
	}
	if err := readAccess(&a, access); err != nil {
		return a, "", err
	}
	a.DeployPending = deployPending(a)
	if lastReq != "" {
		a.LastRequest, _ = time.Parse(timeLayout, lastReq)
	}
	a.CreatedAt, _ = time.Parse(timeLayout, created)
	a.UpdatedAt, _ = time.Parse(timeLayout, updated)
	a.Placed, a.DataKept = placed == 1, kept == 1
	a.Credentials = []string{}
	return a, hashKey, nil
}

// HostTakenError is a host another app has claimed already.
type HostTakenError struct {
	Host string
	// App is the name of the app that holds the claim.
	App string
}

func (e *HostTakenError) Error() string {
	return fmt.Sprintf("the host %s is claimed by app %s", e.Host, e.App)
}

// InsertApp stores a new app. A name or namespace in use is ErrAppTaken.
func (s *Store) InsertApp(a model.App, hashKey string) error {
	return s.InsertAppClaiming(a, hashKey, nil)
}

// InsertAppClaiming stores a new app and claims hosts for it, in one
// transaction: a host another app has claimed is a *HostTakenError and
// nothing is stored. A name or namespace in use is ErrAppTaken. The claims
// go when the app's record does.
func (s *Store) InsertAppClaiming(a model.App, hashKey string, hosts []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertApp(tx, a, hashKey); err != nil {
		return err
	}
	for _, h := range hosts {
		if _, err := tx.Exec(`INSERT INTO app_host_claims (host, app_id) VALUES (?, ?)`, h, a.ID); err != nil {
			if !strings.Contains(err.Error(), "UNIQUE constraint failed: app_host_claims.") {
				return err
			}
			taken := &HostTakenError{Host: h}
			if err := tx.QueryRow(`SELECT a.name FROM app_host_claims c JOIN apps a ON a.id = c.app_id WHERE c.host = ?`, h).Scan(&taken.App); err != nil {
				return fmt.Errorf("the host %s is claimed, by an app that could not be read: %w", h, err)
			}
			return taken
		}
	}
	return tx.Commit()
}

// HostClaims maps each claimed host to the name of the app that holds it.
func (s *Store) HostClaims() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT c.host, a.name FROM app_host_claims c JOIN apps a ON a.id = c.app_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var h, name string
		if err := rows.Scan(&h, &name); err != nil {
			return nil, err
		}
		out[h] = name
	}
	return out, rows.Err()
}

func insertApp(tx *sql.Tx, a model.App, hashKey string) error {
	cfg := a.Config
	if cfg == nil {
		cfg = map[string]string{}
	}
	cj, _ := json.Marshal(cfg)
	hosts := a.Hosts
	if hosts == nil {
		hosts = []string{}
	}
	hj, _ := json.Marshal(hosts)
	extra := a.ExtraHosts
	if extra == nil {
		extra = []string{}
	}
	ej, _ := json.Marshal(extra)
	wires := a.Wires
	if wires == nil {
		wires = []model.AppWire{}
	}
	wj, _ := json.Marshal(wires)
	deps := a.Dependencies
	if deps == nil {
		deps = []model.AppDependency{}
	}
	dj, _ := json.Marshal(deps)
	prefixes := a.Prefixes
	if prefixes == nil {
		prefixes = map[string]string{}
	}
	pj, _ := json.Marshal(prefixes)
	up := upgradeOf(a)
	_, err := tx.Exec(`INSERT INTO apps (`+appColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Name, a.Recipe, a.RecipeVersion, a.RecipeRevision, a.RecipeSHA256, a.Namespace, a.Size, string(cj),
		a.State, a.Message, string(hj), hashKey, a.CreatedBy, fmtTime(a.CreatedAt), fmtTime(a.UpdatedAt), boolInt(a.Placed), boolInt(a.DataKept), string(ej), a.Template,
		up.Version, up.Revision, up.SHA256, string(wj), string(dj), a.SleepOverride, optTime(a.LastRequest), asleepJSON(a.Asleep), string(pj), stoppedJSON(a.Stopped), allowJSON(a), accessJSON(a))
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: apps.") {
		return ErrAppTaken
	}
	return err
}

// GetApp reads an app by id, with its hash key.
func (s *Store) GetApp(id string) (model.App, string, error) {
	a, key, err := scanApp(s.db.QueryRow(`SELECT `+appColumns+` FROM apps WHERE id = ?`, id))
	if err != nil {
		return a, "", err
	}
	err = s.fillFacts(&a)
	return a, key, err
}

// AppByName reads an app by name.
func (s *Store) AppByName(name string) (model.App, error) {
	a, _, err := scanApp(s.db.QueryRow(`SELECT `+appColumns+` FROM apps WHERE name = ?`, name))
	if err != nil {
		return a, err
	}
	err = s.fillFacts(&a)
	return a, err
}

// ListApps returns every app, by name.
func (s *Store) ListApps() ([]model.App, error) {
	rows, err := s.db.Query(`SELECT ` + appColumns + ` FROM apps ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []model.App
	for rows.Next() {
		a, _, err := scanApp(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err = s.fillFacts(&out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// optTime is t as stored, or an empty string for the zero time.
func optTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return fmtTime(t)
}

// asleepJSON is the sleep record as stored: an empty string while the
// app runs.
func asleepJSON(s *model.AppAsleep) string {
	if s == nil {
		return ""
	}
	c := *s
	if c.Replicas == nil {
		c.Replicas = map[string]int32{}
	}
	b, _ := json.Marshal(c)
	return string(b)
}

// stoppedJSON is the stop record as stored: an empty string unless a
// person stopped the app.
// deployPending says a change waits for a stopped app's start.
func deployPending(a model.App) bool {
	return (a.Stopped != nil && a.Stopped.DeployBy != "") || (a.Asleep != nil && a.Asleep.DeployAfter != "")
}

func stoppedJSON(s *model.AppStopped) string {
	if s == nil {
		return ""
	}
	c := *s
	if c.Replicas == nil {
		c.Replicas = map[string]int32{}
	}
	b, _ := json.Marshal(c)
	return string(b)
}

// allowStored is who can reach an app, as stored in allow_json.
type allowStored struct {
	Mode string             `json:"mode"`
	From []model.AllowEntry `json:"from"`
}

// allowJSON is who can reach the app as stored: an empty string for
// anyone, so a record from before the choice reads the same.
func allowJSON(a model.App) string {
	if !model.Restricted(a.AllowMode) {
		return ""
	}
	from := a.AllowFrom
	if from == nil || a.AllowMode == model.AllowTunnel {
		from = []model.AllowEntry{}
	}
	b, _ := json.Marshal(allowStored{Mode: a.AllowMode, From: from})
	return string(b)
}

// readAllow fills the app's AllowMode and AllowFrom from allow_json,
// always with one of the modes and a list that is not nil. A stored mode
// it does not know reads as networks with no list: nobody, never anyone.
func readAllow(a *model.App, s string) error {
	a.AllowMode, a.AllowFrom = model.AllowAnyone, []model.AllowEntry{}
	if s == "" {
		return nil
	}
	var v allowStored
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return fmt.Errorf("app %s networks: %w", a.ID, err)
	}
	switch v.Mode {
	case model.AllowAnyone, "":
		// Never written so; kept public as before.
	case model.AllowTunnel:
		a.AllowMode = model.AllowTunnel
	case model.AllowNetworks:
		a.AllowMode = model.AllowNetworks
		if v.From != nil {
			a.AllowFrom = v.From
		}
	default:
		a.AllowMode = model.AllowNetworks
	}
	return nil
}

// accessStored is who may open an app, as stored in access_json.
type accessStored struct {
	Access      string  `json:"access"`
	MemberScope string  `json:"member_scope,omitempty"`
	Members     []int64 `json:"members"`
	// Roles are the people's roles on the app that differ from their
	// team role, by email (model.App.Roles).
	Roles map[string]string `json:"roles,omitempty"`
}

// accessJSON is who may open the app as stored: an empty string for
// anyone with no people listed, the team's scope and no roles, so a
// record from before the door reads the same. The scope is always
// written out.
func accessJSON(a model.App) string {
	listed := a.MemberScope == model.MemberScopeListed
	if a.Access != model.AccessMembers && len(a.Members) == 0 && !listed && len(a.Roles) == 0 {
		return ""
	}
	v := accessStored{Access: model.AccessAnyone, MemberScope: model.MemberScopeTeam, Members: a.Members, Roles: a.Roles}
	if listed {
		v.MemberScope = model.MemberScopeListed
	}
	if a.Access == model.AccessMembers {
		v.Access = model.AccessMembers
	}
	if v.Members == nil {
		v.Members = []int64{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// readAccess fills the app's Access, MemberScope and Members from
// access_json, always with one of the choices and a list that is not nil.
func readAccess(a *model.App, s string) error {
	a.Access, a.MemberScope, a.Members, a.Roles = model.AccessAnyone, model.MemberScopeTeam, []int64{}, map[string]string{}
	if s == "" {
		return nil
	}
	var v accessStored
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return fmt.Errorf("app %s access: %w", a.ID, err)
	}
	if v.Access == model.AccessMembers {
		a.Access = model.AccessMembers
	}
	switch v.MemberScope {
	case model.MemberScopeTeam:
	case model.MemberScopeListed:
		a.MemberScope = model.MemberScopeListed
	default:
		// No scope or one not known: people are listed, so only they may
		// open it, never the whole team.
		if v.Access == model.AccessMembers && len(v.Members) > 0 || v.MemberScope != "" {
			a.MemberScope = model.MemberScopeListed
		}
	}
	if v.Members != nil {
		a.Members = v.Members
	}
	for k, r := range v.Roles {
		a.Roles[k] = r
	}
	return nil
}

// upgradeOf is the app's open upgrade, or the zero revision.
func upgradeOf(a model.App) model.AppRevision {
	if a.UpgradeTo == nil {
		return model.AppRevision{}
	}
	return *a.UpgradeTo
}

// UpdateApp reads an app, lets change edit it, and writes back what may
// change after creation: size, config, state, message, hosts, extra
// hosts, the recipe revision, the open upgrade, the app's sleep (its
// own value, its last request and its sleep record), its stop record and
// who can reach it. An error from change
// is returned unchanged and nothing is written.
func (s *Store) UpdateApp(id string, change func(*model.App) error) (model.App, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return model.App{}, err
	}
	defer tx.Rollback()
	a, _, err := scanApp(tx.QueryRow(`SELECT `+appColumns+` FROM apps WHERE id = ?`, id))
	if err != nil {
		return a, err
	}
	if err := change(&a); err != nil {
		return a, err
	}
	cj, _ := json.Marshal(a.Config)
	if a.Hosts == nil {
		a.Hosts = []string{}
	}
	hj, _ := json.Marshal(a.Hosts)
	if a.ExtraHosts == nil {
		a.ExtraHosts = []string{}
	}
	ej, _ := json.Marshal(a.ExtraHosts)
	up := upgradeOf(a)
	if _, err := tx.Exec(`UPDATE apps SET size = ?, config_json = ?, state = ?, message = ?, hosts_json = ?, updated_at = ?, placed = ?, data_kept = ?, extra_hosts_json = ?,
		recipe_version = ?, recipe_revision = ?, recipe_sha256 = ?, upgrade_version = ?, upgrade_revision = ?, upgrade_sha256 = ?,
		sleep_override = ?, last_request = ?, asleep_json = ?, stopped_json = ?, allow_json = ?, access_json = ? WHERE id = ?`,
		a.Size, string(cj), a.State, a.Message, string(hj), fmtTime(a.UpdatedAt), boolInt(a.Placed), boolInt(a.DataKept), string(ej),
		a.RecipeVersion, a.RecipeRevision, a.RecipeSHA256, up.Version, up.Revision, up.SHA256,
		a.SleepOverride, optTime(a.LastRequest), asleepJSON(a.Asleep), stoppedJSON(a.Stopped), allowJSON(a), accessJSON(a), a.ID); err != nil {
		return a, err
	}
	if err := tx.Commit(); err != nil {
		return a, err
	}
	a.StoppedAt = time.Time{}
	if a.Stopped != nil {
		a.StoppedAt = a.Stopped.Since
	}
	a.DeployPending = deployPending(a)
	err = s.fillFacts(&a)
	return a, err
}

// ClearAppDependencies records that an app runs every recipe it requires
// as an instance of its own, as for an app recorded before shared
// databases existed. The decision is otherwise never changed after the app
// is recorded; this mirrors an app an older Hatchyard recorded.
func (s *Store) ClearAppDependencies(id string) error {
	res, err := s.db.Exec(`UPDATE apps SET deps_json = '[]' WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteApp removes an app record and every secret kept under it.
func (s *Store) DeleteApp(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM apps WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`DELETE FROM secrets WHERE bundle = ?`, AppSecretScope(id)); err != nil {
		return err
	}
	return tx.Commit()
}

// AppSecretScope is the secrets "bundle" an app's values are kept under. A
// bundle name never holds a slash, so it cannot clash with a bundle's.
func AppSecretScope(id string) string { return "app/" + id }

// AppCredentialPrefix starts the name of a credential field kept for an
// app; AppGeneratedPrefix starts a value the agent generated.
const (
	AppCredentialPrefix = "cred."
	AppGeneratedPrefix  = "gen."
	// AppOutputPrefix starts a bootstrap output ("out.<app>.<output>").
	AppOutputPrefix = "out."
	// AppLoginRevealed marks an app whose admin login was shown once.
	AppLoginRevealed = "meta.login_revealed"
)

// SecretKeyNames lists "<bundle>-<name>" for every secret kept under a
// bundle (not an app's values): the names the gateway keys made for an
// installed bundle carry, since their value is kept as its secret.
func (s *Store) SecretKeyNames() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT bundle, name FROM secrets WHERE bundle NOT LIKE 'app/%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var b, n string
		if err := rows.Scan(&b, &n); err != nil {
			return nil, err
		}
		out[b+"-"+n] = true
	}
	return out, rows.Err()
}

// SecretNames lists the names of the secrets kept under bundle, sorted.
func (s *Store) SecretNames(bundle string) ([]string, error) {
	rows, err := s.db.Query(`SELECT name FROM secrets WHERE bundle = ? ORDER BY name`, bundle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DeleteSecretsWithPrefix removes the secrets under bundle whose names
// start with prefix ("" removes all).
func (s *Store) DeleteSecretsWithPrefix(bundle, prefix string) error {
	_, err := s.db.Exec(`DELETE FROM secrets WHERE bundle = ? AND substr(name, 1, ?) = ?`, bundle, len(prefix), prefix)
	return err
}

// fillFacts sets what the names of an app's stored values say: its
// credential fields, its bootstrap outputs and whether its login was shown.
func (s *Store) fillFacts(a *model.App) error {
	names, err := s.SecretNames(AppSecretScope(a.ID))
	if err != nil {
		return err
	}
	a.Credentials, a.Outputs, a.Login, a.Setup = []string{}, nil, "", ""
	revealed := false
	for _, n := range names {
		if rest, ok := strings.CutPrefix(n, AppCredentialPrefix); ok {
			a.Credentials = append(a.Credentials, rest)
		} else if rest, ok := strings.CutPrefix(n, AppOutputPrefix+a.Name+"."); ok {
			a.Outputs = append(a.Outputs, rest)
		} else if n == AppLoginRevealed {
			revealed = true
		} else if n == AppGeneratedPrefix+a.Name+".setup_legacy" {
			a.Setup = "legacy"
		}
	}
	has := func(n string) bool {
		for _, o := range a.Outputs {
			if o == n {
				return true
			}
		}
		return false
	}
	switch {
	case revealed:
		a.Login = "revealed"
	case has("admin_username") && has("admin_password"):
		a.Login = "ready"
	}
	return nil
}

// boolInt is 1 for true, 0 for false.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
