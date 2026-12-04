// Package vault is the credential vault core: a team's credentials, sealed
// under the console's master key, who may do what with them, and the one
// path a value takes out (to an app bound to it).
//
// The vault owns the credentials and credential_bindings tables (Schema) and
// writes audit rows to the console's audit table. It knows nothing about
// accounts or sessions: the console tells it who is acting (a Member) and
// answers its questions through Authorizer and Directory.
package vault

import (
	"context"
	"errors"
	"time"
)

// Role is what a member may do in their team.
type Role string

const (
	RoleAdmin       Role = "admin"
	RoleDeveloper   Role = "developer"
	RoleContributor Role = "contributor"
)

// Valid reports whether r is one of the three roles.
func (r Role) Valid() bool { return r == RoleAdmin || r == RoleDeveloper || r == RoleContributor }

// Member is someone acting in a team.
type Member struct {
	TeamID    int64
	AccountID int64
	Role      Role
	Expires   time.Time // zero: no end
}

// Expired reports whether the member's access has ended at now.
func (m Member) Expired(now time.Time) bool { return !m.Expires.IsZero() && !now.Before(m.Expires) }

// Action is something a member does to a credential.
type Action string

const (
	ActionView        Action = "view"    // see its label, type and owner; never its value
	ActionCreate      Action = "create"  // the credential passed is the one about to be made
	ActionReplace     Action = "replace" // new values or label
	ActionDelete      Action = "delete"
	ActionBind        Action = "bind"         // bind it to an app, or unbind it
	ActionRequestBind Action = "request_bind" // ask its owner to bind a personal credential
	ActionApproveBind Action = "approve_bind"
)

// Authorizer decides whether a member may act on a credential. The console
// implements it over its teams; Roles is the table of spec 3.2.
type Authorizer interface {
	Can(m Member, a Action, c *Credential) bool
}

// Directory looks up a team's members, so the vault can refuse a personal
// credential whose owner has left or whose access has ended.
type Directory interface {
	// Member returns the account's membership in the team, or ErrNotFound.
	Member(ctx context.Context, teamID, accountID int64) (Member, error)
}

// Credential is one stored credential, without its values: there is no
// exported field that holds one, so a page cannot show it by mistake.
type Credential struct {
	ID         string
	TeamID     int64
	Owner      int64 // 0: team-wide
	Type       string
	Label      string
	Version    int
	CreatedBy  int64
	CreatedAt  time.Time
	UpdatedAt  time.Time
	LastUsedAt time.Time // zero: never
	OrphanedAt time.Time // when the owner left the team; see Orphaned

	sealed   []byte
	orphaned bool
}

// Personal reports whether the credential belongs to one member.
func (c *Credential) Personal() bool { return c.Owner != 0 }

// Orphaned reports whether the credential's owner has left the team.
func (c *Credential) Orphaned() bool { return c.orphaned }

// BindingState is where a binding stands.
type BindingState string

const (
	BindingRequested BindingState = "requested" // waiting for the owner
	BindingActive    BindingState = "active"
)

// Binding is one app's use of a credential.
type Binding struct {
	CredentialID string
	AppRef       string
	State        BindingState
	RequestedBy  int64
	BoundBy      int64 // who made it active: the binder, or the owner who approved; 0 while requested
	CreatedAt    time.Time
}

// Ref names a credential for Resolve: by id, or by type and owner ("team",
// or an account id in decimal).
type Ref struct {
	CredentialID string
	Type         string
	Owner        string
}

var (
	// ErrNotFound is a credential that does not exist, belongs to another
	// team, or that the member may not see. All three look the same.
	ErrNotFound = errors.New("credential not found")
	// ErrForbidden is a credential the member may see but not act on so.
	ErrForbidden = errors.New("not allowed")
	// ErrInvalid is input the vault refuses; the error says which field,
	// never the value.
	ErrInvalid = errors.New("invalid credential")
	// ErrUnusable is a credential that cannot be resolved: orphaned, its
	// owner's access has ended, or not bound to the asking app.
	ErrUnusable = errors.New("the credential cannot be used")
	// ErrAmbiguous is a Ref by type and owner that matches more than one
	// credential; bind by id instead.
	ErrAmbiguous = errors.New("more than one credential matches; name it by id")
	// ErrConflict is a credential changed by someone else at the same time.
	ErrConflict = errors.New("the credential changed at the same time; try again")
	// ErrUnseal is a stored value the master key does not open.
	ErrUnseal = errors.New("the stored credential could not be opened with this master key")
)

// Roles is the role table of spec 3.2, without expiry (the console's
// Authorizer checks that first):
//
//	Admin:       sees every credential in the team; creates, replaces and
//	             deletes team credentials; deletes anyone's personal one;
//	             binds team credentials; asks owners to bind personal ones.
//	Developer:   sees team credentials and their own; creates, replaces and
//	             deletes their own; binds team credentials and their own;
//	             asks owners to bind personal ones.
//	Contributor: sees, creates, replaces and deletes their own only; no
//	             binding.
//
// Only the owner replaces, binds or approves a bind of a personal credential
// (Ruling E5). An orphaned credential can only be seen and deleted by an
// Admin.
type Roles struct{}

// Can implements Authorizer.
func (Roles) Can(m Member, a Action, c *Credential) bool {
	if c == nil || c.TeamID != m.TeamID || !m.Role.Valid() {
		return false
	}
	own := c.Personal() && c.Owner == m.AccountID
	admin := m.Role == RoleAdmin
	if c.Orphaned() {
		return admin && (a == ActionView || a == ActionDelete)
	}
	switch a {
	case ActionView:
		return admin || own || (!c.Personal() && m.Role == RoleDeveloper)
	case ActionCreate, ActionReplace:
		if c.Personal() {
			return own
		}
		return admin
	case ActionDelete:
		return admin || own
	case ActionBind:
		if m.Role == RoleContributor {
			return false
		}
		if c.Personal() {
			return own
		}
		return true
	case ActionRequestBind:
		return c.Personal() && !own && (admin || m.Role == RoleDeveloper)
	case ActionApproveBind:
		return own && m.Role != RoleContributor
	}
	return false
}
