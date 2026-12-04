package vault

import (
	"context"
	"fmt"
)

// audit writes one row to the console's audit table: who, team, credential
// id and type, and the app when there is one. Never a value or a fragment
// of one. accountID 0 is the engine (nobody signed in). A failed write does
// not undo the action; like the console's own audit, it is best effort.
func (v *Vault) audit(ctx context.Context, accountID int64, action string, c *Credential, app string) {
	detail := fmt.Sprintf("team %d credential %s type %s version %d", c.TeamID, c.ID, c.Type, c.Version)
	if app != "" {
		detail += fmt.Sprintf(" app %q", app)
	}
	v.db.ExecContext(ctx, `INSERT INTO audit (at, account_id, action, detail) VALUES (?, ?, ?, ?)`, ts(v.now()), nullID(accountID), action, detail)
}
