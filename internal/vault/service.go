package vault

import (
	"context"
	"fmt"
)

// ServiceTypes are credential types the console itself uses, never an app.
// The value names the one use: the app reference written to the audit log
// when the console reads it. A credential of such a type is used only when
// team wide (made by an Admin), cannot be bound to an app, and is read only
// through ServiceValues.
var ServiceTypes = map[string]string{
	"anthropic.ask_key": "console/ask",
}

// ServiceValues returns the values of the team's one team-wide credential
// of a service type, for the console's own use, with the credential (for
// its id and version). It refuses any other type. No credential is
// ErrNotFound; more than one is ErrAmbiguous. It marks the credential used.
func (v *Vault) ServiceValues(ctx context.Context, teamID int64, typ string) (map[string]string, *Credential, error) {
	use, ok := ServiceTypes[typ]
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s is not a credential type the console uses itself", ErrForbidden, typ)
	}
	c, err := v.find(ctx, teamID, Ref{Type: typ, Owner: "team"})
	if err != nil {
		return nil, nil, err
	}
	vals, err := v.openAll(c)
	if err != nil {
		return nil, nil, err
	}
	if _, err := v.db.ExecContext(ctx, `UPDATE credentials SET last_used_at = ? WHERE id = ? AND team_id = ?`, ts(v.now()), c.ID, teamID); err != nil {
		return nil, nil, err
	}
	v.audit(ctx, 0, "credential_used", c, use)
	return vals, c, nil
}

// ServiceFacts reports, without opening it, the team's one team-wide
// credential of a service type (for its id and version), or ErrNotFound or
// ErrAmbiguous.
func (v *Vault) ServiceFacts(ctx context.Context, teamID int64, typ string) (*Credential, error) {
	if _, ok := ServiceTypes[typ]; !ok {
		return nil, ErrForbidden
	}
	return v.find(ctx, teamID, Ref{Type: typ, Owner: "team"})
}

// serviceType reports whether a credential is of a service type.
func serviceType(c *Credential) bool {
	_, ok := ServiceTypes[c.Type]
	return ok
}
