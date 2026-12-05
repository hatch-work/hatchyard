package vault

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/console/credtypes"
	"github.com/hatch-work/hatchyard/internal/seal"
)

// MaxLabel is the longest label, in characters.
const MaxLabel = 100

// maxAppRef is the longest app reference.
const maxAppRef = 200

// Vault is the credential vault over the console's database.
type Vault struct {
	db    *sql.DB
	seal  *seal.Sealer
	types *credtypes.Registry
	auth  Authorizer
	dir   Directory
	now   func() time.Time
}

// Config is what a Vault needs.
type Config struct {
	DB     *sql.DB // with SchemaV1 applied and the console's audit table
	Sealer *seal.Sealer
	Types  *credtypes.Registry
	Auth   Authorizer
	Dir    Directory
	Now    func() time.Time // nil: time.Now
}

// New builds a Vault.
func New(cfg Config) (*Vault, error) {
	if cfg.DB == nil || cfg.Sealer == nil || cfg.Types == nil || cfg.Auth == nil || cfg.Dir == nil {
		return nil, errors.New("the vault needs its database, sealer, types, authorizer and directory")
	}
	v := &Vault{db: cfg.DB, seal: cfg.Sealer, types: cfg.Types, auth: cfg.Auth, dir: cfg.Dir, now: cfg.Now}
	if v.now == nil {
		v.now = time.Now
	}
	return v, nil
}

// Types is the catalog of credential types the vault accepts.
func (v *Vault) Types() *credtypes.Registry { return v.types }

// can asks the Authorizer, after refusing an ended membership itself.
func (v *Vault) can(m Member, a Action, c *Credential) bool {
	return !m.Expired(v.now()) && v.auth.Can(m, a, c)
}

// visible loads a credential the member may see, or ErrNotFound.
func (v *Vault) visible(m Member, id string) (*Credential, error) {
	c, err := v.load(m.TeamID, id)
	if err != nil {
		return nil, err
	}
	if !v.can(m, ActionView, c) {
		return nil, ErrNotFound
	}
	return c, nil
}

// aad binds one sealed field to its team, credential, version and name.
func aad(teamID int64, id string, version int, field string) []byte {
	return []byte(fmt.Sprintf("team/%d/credential/%s/version/%d/field/%s", teamID, id, version, field))
}

func (v *Vault) sealAll(teamID int64, id string, version int, values map[string]string) ([]byte, error) {
	out := map[string][]byte{}
	for k, val := range values {
		b, err := v.seal.Seal([]byte(val), aad(teamID, id, version, k))
		if err != nil {
			return nil, err
		}
		out[k] = b
	}
	return json.Marshal(out)
}

func (v *Vault) openAll(c *Credential) (map[string]string, error) {
	var sealed map[string][]byte
	if err := json.Unmarshal(c.sealed, &sealed); err != nil {
		return nil, ErrUnseal
	}
	out := map[string]string{}
	for k, b := range sealed {
		pt, err := v.seal.Open(b, aad(c.TeamID, c.ID, c.Version, k))
		if err != nil {
			return nil, ErrUnseal
		}
		out[k] = string(pt)
	}
	return out, nil
}

func newID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func checkLabel(l string) error {
	if l == "" || utf8.RuneCountInString(l) > MaxLabel || !utf8.ValidString(l) {
		return fmt.Errorf("%w: give it a name of 1 to %d characters", ErrInvalid, MaxLabel)
	}
	for _, r := range l {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: the name must be on one line", ErrInvalid)
		}
	}
	return nil
}

// NewCredential is what Create takes.
type NewCredential struct {
	Type     string
	Label    string
	Personal bool // false: a team credential
	Values   map[string]string
}

// Create stores a new credential for the member: personal (theirs) or for
// the whole team.
func (v *Vault) Create(ctx context.Context, m Member, in NewCredential) (*Credential, error) {
	t, ok := v.types.Get(in.Type)
	if !ok {
		return nil, fmt.Errorf("%w: unknown type", ErrInvalid)
	}
	label := strings.TrimSpace(in.Label)
	if err := checkLabel(label); err != nil {
		return nil, err
	}
	if err := t.Check(in.Values); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := v.now()
	c := &Credential{ID: id, TeamID: m.TeamID, Type: t.Name, Label: label, Version: 1, CreatedBy: m.AccountID, CreatedAt: now, UpdatedAt: now}
	if in.Personal {
		c.Owner = m.AccountID
	}
	if !v.can(m, ActionCreate, c) {
		return nil, ErrForbidden
	}
	if c.sealed, err = v.sealAll(c.TeamID, c.ID, c.Version, in.Values); err != nil {
		return nil, err
	}
	if _, err := v.db.ExecContext(ctx, `INSERT INTO credentials (`+credColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL)`,
		c.ID, c.TeamID, nullID(c.Owner), c.Type, c.Label, c.Version, c.sealed, nullID(c.CreatedBy), ts(now), ts(now)); err != nil {
		return nil, err
	}
	v.audit(ctx, m.AccountID, "credential_created", c, "")
	return c, nil
}

// Replace gives a credential a new label and new values, as a new version.
// An empty label keeps the old one; a field missing or empty in values keeps
// its old value.
func (v *Vault) Replace(ctx context.Context, m Member, id, label string, values map[string]string) (*Credential, error) {
	c, err := v.visible(m, id)
	if err != nil {
		return nil, err
	}
	if !v.can(m, ActionReplace, c) {
		return nil, ErrForbidden
	}
	t, ok := v.types.Get(c.Type)
	if !ok {
		return nil, fmt.Errorf("%w: unknown type", ErrInvalid)
	}
	if label = strings.TrimSpace(label); label == "" {
		label = c.Label
	}
	if err := checkLabel(label); err != nil {
		return nil, err
	}
	merged, err := v.openAll(c)
	if err != nil {
		return nil, err
	}
	for k, val := range values {
		if _, ok := t.Field(k); !ok {
			return nil, fmt.Errorf("%w: %s has no such field", ErrInvalid, t.Title)
		}
		if val != "" {
			merged[k] = val
		}
	}
	if err := t.Check(merged); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	next := c.Version + 1
	sealed, err := v.sealAll(c.TeamID, c.ID, next, merged)
	if err != nil {
		return nil, err
	}
	now := v.now()
	res, err := v.db.ExecContext(ctx, `UPDATE credentials SET label = ?, version = ?, sealed_fields = ?, updated_at = ?
		WHERE id = ? AND team_id = ? AND version = ?`, label, next, sealed, ts(now), c.ID, c.TeamID, c.Version)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrConflict
	}
	c.Label, c.Version, c.sealed, c.UpdatedAt = label, next, sealed, now
	v.audit(ctx, m.AccountID, "credential_replaced", c, "")
	return c, nil
}

// Delete removes a credential and its bindings.
func (v *Vault) Delete(ctx context.Context, m Member, id string) error {
	c, err := v.visible(m, id)
	if err != nil {
		return err
	}
	if !v.can(m, ActionDelete, c) {
		return ErrForbidden
	}
	res, err := v.db.ExecContext(ctx, `DELETE FROM credentials WHERE id = ? AND team_id = ?`, c.ID, c.TeamID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	v.audit(ctx, m.AccountID, "credential_deleted", c, "")
	return nil
}

// Get returns a credential the member may see.
func (v *Vault) Get(ctx context.Context, m Member, id string) (*Credential, error) {
	return v.visible(m, id)
}

// Can reports whether the member may act on the credential.
func (v *Vault) Can(m Member, a Action, c *Credential) bool { return v.can(m, a, c) }

// List returns the credentials of the member's team that they may see:
// team ones first, then by label.
func (v *Vault) List(ctx context.Context, m Member) ([]*Credential, error) {
	all, err := v.query(`SELECT `+credColumns+` FROM credentials WHERE team_id = ?
		ORDER BY owner_account_id IS NOT NULL, label, created_at`, m.TeamID)
	if err != nil {
		return nil, err
	}
	var out []*Credential
	for _, c := range all {
		if v.can(m, ActionView, c) {
			out = append(out, c)
		}
	}
	return out, nil
}

// FieldHint is what a page may show about a stored field: whether it is
// set and, for a field that is not secret, its last 4 characters.
type FieldHint struct {
	Name   string
	Title  string
	Secret bool
	Set    bool
	Last4  string
}

// Hints describes the stored fields of a credential the member may see.
func (v *Vault) Hints(ctx context.Context, m Member, id string) ([]FieldHint, error) {
	c, err := v.visible(m, id)
	if err != nil {
		return nil, err
	}
	t, ok := v.types.Get(c.Type)
	if !ok {
		return nil, nil
	}
	vals, err := v.openAll(c)
	if err != nil {
		return nil, err
	}
	var out []FieldHint
	for _, f := range t.Fields {
		h := FieldHint{Name: f.Name, Title: f.Title, Secret: f.Secret}
		val, ok := vals[f.Name]
		h.Set = ok && val != ""
		if h.Set && !f.Secret {
			r := []rune(val)
			if len(r) > 8 { // short values would be shown whole
				h.Last4 = string(r[len(r)-4:])
			}
		}
		out = append(out, h)
	}
	return out, nil
}

// --- binding ---

func checkAppRef(app string) error {
	if app == "" || len(app) > maxAppRef || strings.ContainsAny(app, "\x00\r\n") {
		return fmt.Errorf("%w: the app reference must be 1 to %d characters on one line", ErrInvalid, maxAppRef)
	}
	return nil
}

// Bind binds a credential to an app. Only the owner binds a personal one
// (Ruling E5); others ask with RequestBind.
func (v *Vault) Bind(ctx context.Context, m Member, id, app string) error {
	if err := checkAppRef(app); err != nil {
		return err
	}
	c, err := v.visible(m, id)
	if err != nil {
		return err
	}
	if !v.can(m, ActionBind, c) || serviceType(c) {
		return ErrForbidden
	}
	if _, err := v.db.ExecContext(ctx, `INSERT INTO credential_bindings (credential_id, app_ref, state, requested_by, bound_by, created_at) VALUES (?, ?, 'active', ?, ?, ?)
		ON CONFLICT(credential_id, app_ref) DO UPDATE SET state = 'active', bound_by = excluded.bound_by`, c.ID, app, m.AccountID, m.AccountID, ts(v.now())); err != nil {
		return err
	}
	v.audit(ctx, m.AccountID, "credential_bound", c, app)
	return nil
}

// Unbind removes an app's binding (active or requested).
func (v *Vault) Unbind(ctx context.Context, m Member, id, app string) error {
	c, err := v.visible(m, id)
	if err != nil {
		return err
	}
	if !v.can(m, ActionBind, c) && !(c.Personal() && v.can(m, ActionRequestBind, c)) {
		return ErrForbidden
	}
	res, err := v.db.ExecContext(ctx, `DELETE FROM credential_bindings WHERE credential_id = ? AND app_ref = ?`, c.ID, app)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	v.audit(ctx, m.AccountID, "credential_unbound", c, app)
	return nil
}

// Release removes a credential's binding to an app because the app stops
// using it: the app was changed to another credential, or deleted. Any
// member of the team who may change apps (not a Contributor) may release,
// even a binding they could not have made, since it only takes access
// away. It needs no sight of the credential and reveals nothing about it.
func (v *Vault) Release(ctx context.Context, m Member, id, app string) error {
	if m.Expired(v.now()) || (m.Role != RoleAdmin && m.Role != RoleDeveloper) {
		return ErrForbidden
	}
	c, err := v.load(m.TeamID, id)
	if err != nil {
		return err
	}
	res, err := v.db.ExecContext(ctx, `DELETE FROM credential_bindings WHERE credential_id = ? AND app_ref = ?`, c.ID, app)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	v.audit(ctx, m.AccountID, "credential_released", c, app)
	return nil
}

// ReleaseApp removes a binding because its app is gone (deleted on the
// stack, or its record forgotten). The console calls it with no member: it
// only takes access away. It is audited with no account.
func (v *Vault) ReleaseApp(ctx context.Context, teamID int64, id, app string) error {
	c, err := v.load(teamID, id)
	if err != nil {
		return err
	}
	res, err := v.db.ExecContext(ctx, `DELETE FROM credential_bindings WHERE credential_id = ? AND app_ref = ?`, c.ID, app)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	v.audit(ctx, 0, "credential_released", c, app)
	return nil
}

// Withdraw is the owner of a personal credential taking it back from an
// app: declining a request (state requested) or revoking an approval or
// their own bind (state active). want names the state the owner saw, so a
// decline never revokes. Any role may withdraw their own credential.
func (v *Vault) Withdraw(ctx context.Context, m Member, id, app string, want BindingState) error {
	if m.Expired(v.now()) {
		return ErrForbidden
	}
	c, err := v.load(m.TeamID, id)
	if err != nil {
		return err
	}
	if !c.Personal() || c.Owner != m.AccountID || c.Orphaned() {
		return ErrNotFound
	}
	res, err := v.db.ExecContext(ctx, `DELETE FROM credential_bindings WHERE credential_id = ? AND app_ref = ? AND state = ?`, c.ID, app, string(want))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	action := "credential_bind_declined"
	if want == BindingActive {
		action = "credential_revoked"
	}
	v.audit(ctx, m.AccountID, action, c, app)
	return nil
}

// InUse lists the active bindings of the member's own personal
// credentials, for the owner to revoke.
func (v *Vault) InUse(ctx context.Context, m Member) ([]Binding, error) {
	return v.bindings(ctx, `SELECT b.credential_id, b.app_ref, b.state, COALESCE(b.requested_by, 0), COALESCE(b.bound_by, 0), b.created_at
		FROM credential_bindings b JOIN credentials c ON c.id = b.credential_id
		WHERE c.team_id = ? AND c.owner_account_id = ? AND c.orphaned_at IS NULL AND b.state = 'active'
		ORDER BY b.app_ref, b.credential_id`, m.TeamID, m.AccountID)
}

// BindingsFor lists every binding (active or requested) of the team's
// credentials to one app.
func (v *Vault) BindingsFor(ctx context.Context, teamID int64, app string) ([]Binding, error) {
	return v.bindings(ctx, `SELECT b.credential_id, b.app_ref, b.state, COALESCE(b.requested_by, 0), COALESCE(b.bound_by, 0), b.created_at
		FROM credential_bindings b JOIN credentials c ON c.id = b.credential_id
		WHERE c.team_id = ? AND b.app_ref = ? ORDER BY b.credential_id`, teamID, app)
}

func (v *Vault) bindings(ctx context.Context, q string, args ...any) ([]Binding, error) {
	rows, err := v.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Binding
	for rows.Next() {
		var b Binding
		var state, created string
		if err := rows.Scan(&b.CredentialID, &b.AppRef, &state, &b.RequestedBy, &b.BoundBy, &created); err != nil {
			return nil, err
		}
		b.State, b.CreatedAt = BindingState(state), parseTS(created)
		out = append(out, b)
	}
	return out, rows.Err()
}

// Facts is what anyone in the team may know about a credential they cannot
// see: whose it is and its type. Never its label or a value.
type Facts struct {
	Owner    int64 // 0: team-wide
	Type     string
	Orphaned bool
}

// FactsOf returns the facts of one of the team's credentials.
func (v *Vault) FactsOf(ctx context.Context, teamID int64, id string) (Facts, error) {
	c, err := v.load(teamID, id)
	if err != nil {
		return Facts{}, err
	}
	return Facts{Owner: c.Owner, Type: c.Type, Orphaned: c.Orphaned()}, nil
}

// RequestBind asks the owner of a personal credential to bind it to an app.
// Nothing can use it until the owner approves. The asker need not be able
// to see the credential's label; they name it by id.
func (v *Vault) RequestBind(ctx context.Context, m Member, id, app string) error {
	if err := checkAppRef(app); err != nil {
		return err
	}
	c, err := v.load(m.TeamID, id)
	if err != nil {
		return err
	}
	if !v.can(m, ActionRequestBind, c) || serviceType(c) {
		return ErrNotFound
	}
	if _, err := v.db.ExecContext(ctx, `INSERT INTO credential_bindings (credential_id, app_ref, state, requested_by, created_at) VALUES (?, ?, 'requested', ?, ?)
		ON CONFLICT(credential_id, app_ref) DO NOTHING`, c.ID, app, m.AccountID, ts(v.now())); err != nil {
		return err
	}
	v.audit(ctx, m.AccountID, "credential_bind_requested", c, app)
	return nil
}

// ApproveBind is the owner turning a requested binding on.
func (v *Vault) ApproveBind(ctx context.Context, m Member, id, app string) error {
	c, err := v.visible(m, id)
	if err != nil {
		return err
	}
	if !v.can(m, ActionApproveBind, c) {
		return ErrForbidden
	}
	res, err := v.db.ExecContext(ctx, `UPDATE credential_bindings SET state = 'active', bound_by = ? WHERE credential_id = ? AND app_ref = ? AND state = 'requested'`, m.AccountID, c.ID, app)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	v.audit(ctx, m.AccountID, "credential_bind_approved", c, app)
	return nil
}

// Askable is another member's personal credential the member may ask to
// use (RequestBind). It carries no label: a Developer may not see the
// labels of others' personal credentials, only whose they are.
type Askable struct {
	ID    string
	Owner int64
	Type  string
}

// Askable lists the personal credentials of type typ owned by others in
// the member's team that the member may ask to use, by owner.
func (v *Vault) Askable(ctx context.Context, m Member, typ string) ([]Askable, error) {
	cs, err := v.query(`SELECT `+credColumns+` FROM credentials WHERE team_id = ? AND type = ? AND owner_account_id IS NOT NULL
		AND owner_account_id != ? AND orphaned_at IS NULL ORDER BY owner_account_id, created_at`, m.TeamID, typ, m.AccountID)
	if err != nil {
		return nil, err
	}
	var out []Askable
	for _, c := range cs {
		if v.can(m, ActionRequestBind, c) {
			out = append(out, Askable{ID: c.ID, Owner: c.Owner, Type: c.Type})
		}
	}
	return out, nil
}

// BindingOf returns the binding of a credential in the team to app, or
// ErrNotFound.
func (v *Vault) BindingOf(ctx context.Context, teamID int64, credID, app string) (Binding, error) {
	bs, err := v.UsersOf(ctx, teamID, credID)
	if err != nil {
		return Binding{}, err
	}
	for _, b := range bs {
		if b.AppRef == app {
			return b, nil
		}
	}
	return Binding{}, ErrNotFound
}

// Waiting lists the bind requests on the member's own credentials that
// wait for their approval, oldest first.
func (v *Vault) Waiting(ctx context.Context, m Member) ([]Binding, error) {
	rows, err := v.db.QueryContext(ctx, `SELECT b.credential_id, b.app_ref, b.state, COALESCE(b.requested_by, 0), COALESCE(b.bound_by, 0), b.created_at
		FROM credential_bindings b JOIN credentials c ON c.id = b.credential_id
		WHERE c.team_id = ? AND c.owner_account_id = ? AND c.orphaned_at IS NULL AND b.state = 'requested'
		ORDER BY b.created_at, b.app_ref`, m.TeamID, m.AccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Binding
	for rows.Next() {
		var b Binding
		var state, created string
		if err := rows.Scan(&b.CredentialID, &b.AppRef, &state, &b.RequestedBy, &b.BoundBy, &created); err != nil {
			return nil, err
		}
		b.State, b.CreatedAt = BindingState(state), parseTS(created)
		out = append(out, b)
	}
	return out, rows.Err()
}

// UsersOf lists the apps bound to one of the team's credentials (active and
// requested), for rotation fan-out. It returns references only, never values.
func (v *Vault) UsersOf(ctx context.Context, teamID int64, credID string) ([]Binding, error) {
	rows, err := v.db.QueryContext(ctx, `SELECT b.credential_id, b.app_ref, b.state, COALESCE(b.requested_by, 0), COALESCE(b.bound_by, 0), b.created_at
		FROM credential_bindings b JOIN credentials c ON c.id = b.credential_id
		WHERE b.credential_id = ? AND c.team_id = ? ORDER BY b.app_ref`, credID, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Binding
	for rows.Next() {
		var b Binding
		var state, created string
		if err := rows.Scan(&b.CredentialID, &b.AppRef, &state, &b.RequestedBy, &b.BoundBy, &created); err != nil {
			return nil, err
		}
		b.State, b.CreatedAt = BindingState(state), parseTS(created)
		out = append(out, b)
	}
	return out, rows.Err()
}

// --- the way out ---

// Resolve returns the values of the credential ref names, for the engine to
// deliver to app. It is the only method besides ForApp that returns values.
// The credential must be in the team, not orphaned, and actively bound to
// app: bound by an Admin or Developer for a team credential, by its owner
// (or approved by them) for a personal one. An empty app is refused. A
// personal credential also needs its owner still in the team, turned on,
// with access that has not ended. The engine passes only app references the
// console recorded at install. It marks the credential used.
func (v *Vault) Resolve(ctx context.Context, teamID int64, app string, ref Ref) (map[string]string, error) {
	if err := checkAppRef(app); err != nil {
		return nil, ErrUnusable
	}
	c, err := v.find(ctx, teamID, ref)
	if err != nil {
		return nil, err
	}
	if c.Orphaned() || serviceType(c) {
		return nil, ErrUnusable
	}
	if c.Personal() {
		owner, err := v.dir.Member(ctx, teamID, c.Owner)
		if err != nil || owner.TeamID != teamID || owner.Expired(v.now()) {
			return nil, ErrUnusable
		}
	}
	var n int
	if err := v.db.QueryRowContext(ctx, `SELECT count(*) FROM credential_bindings WHERE credential_id = ? AND app_ref = ? AND state = 'active'`,
		c.ID, app).Scan(&n); err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, ErrUnusable
	}
	vals, err := v.openAll(c)
	if err != nil {
		return nil, err
	}
	if _, err := v.db.ExecContext(ctx, `UPDATE credentials SET last_used_at = ? WHERE id = ? AND team_id = ?`, ts(v.now()), c.ID, teamID); err != nil {
		return nil, err
	}
	v.audit(ctx, 0, "credential_used", c, app)
	return vals, nil
}

func (v *Vault) find(ctx context.Context, teamID int64, ref Ref) (*Credential, error) {
	if ref.CredentialID != "" {
		return v.load(teamID, ref.CredentialID)
	}
	if ref.Type == "" || ref.Owner == "" {
		return nil, ErrNotFound
	}
	var cs []*Credential
	var err error
	if ref.Owner == "team" {
		cs, err = v.query(`SELECT `+credColumns+` FROM credentials WHERE team_id = ? AND type = ? AND owner_account_id IS NULL AND orphaned_at IS NULL`, teamID, ref.Type)
	} else {
		var owner int64
		if _, serr := fmt.Sscan(ref.Owner, &owner); serr != nil || owner <= 0 || itoa(owner) != ref.Owner {
			return nil, ErrNotFound
		}
		cs, err = v.query(`SELECT `+credColumns+` FROM credentials WHERE team_id = ? AND type = ? AND owner_account_id = ? AND orphaned_at IS NULL`, teamID, ref.Type, owner)
	}
	if err != nil {
		return nil, err
	}
	switch len(cs) {
	case 0:
		return nil, ErrNotFound
	case 1:
		return cs[0], nil
	}
	return nil, ErrAmbiguous
}

// ForApp returns the values of every credential actively bound to the app
// in the team, by credential id, for the push to its stack. A credential
// that cannot be used is left out and reported in the error.
func (v *Vault) ForApp(ctx context.Context, teamID int64, app string) (map[string]map[string]string, error) {
	rows, err := v.db.QueryContext(ctx, `SELECT b.credential_id FROM credential_bindings b JOIN credentials c ON c.id = b.credential_id
		WHERE c.team_id = ? AND b.app_ref = ? AND b.state = 'active' ORDER BY b.credential_id`, teamID, app)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := map[string]map[string]string{}
	var errs []error
	for _, id := range ids {
		vals, err := v.Resolve(ctx, teamID, app, Ref{CredentialID: id})
		if err != nil {
			errs = append(errs, fmt.Errorf("credential %s: %w", id, err))
			continue
		}
		out[id] = vals
	}
	return out, errors.Join(errs...)
}
