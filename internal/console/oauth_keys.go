package console

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidckeys"
)

// The OpenID provider's signing keys. Package oidckeys makes, seals, rotates
// and publishes them; the console only gives it a table (keyTable) and its
// master-key sealer (keySealer), runs its sweeps and serves the key set and
// the discovery document.

// keyTimeLayout is how oauth_keys stores times: RFC 3339, UTC, fixed width,
// to the microsecond (oidckeys' precision), so text order is time order.
const keyTimeLayout = "2006-01-02T15:04:05.000000Z"

func keyTimeText(t time.Time) string { return t.UTC().Format(keyTimeLayout) }

// keyTimeOrNull is a time for a nullable column: NULL when unset.
func keyTimeOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return keyTimeText(t)
}

func parseKeyTime(s sql.NullString) (time.Time, error) {
	if !s.Valid {
		return time.Time{}, nil
	}
	t, err := time.Parse(keyTimeLayout, s.String)
	if err != nil {
		return time.Time{}, errors.New("a signing key row has a time that is not valid")
	}
	if t.IsZero() {
		return time.Time{}, nil
	}
	return t, nil
}

// normKeyRow is the row as the table stores it: times in UTC, to the
// microsecond.
func normKeyRow(r oidckeys.Sealed) oidckeys.Sealed {
	norm := func(t time.Time) time.Time {
		if t.IsZero() {
			return t
		}
		return t.UTC().Truncate(time.Microsecond)
	}
	r.CreatedAt, r.ActivatedAt, r.RetiredAt, r.UnpublishAt = norm(r.CreatedAt), norm(r.ActivatedAt), norm(r.RetiredAt), norm(r.UnpublishAt)
	return r
}

// keyTable is the oidckeys.KeyStore on the console's database. Every write is
// one BEGIN IMMEDIATE transaction, so of two processes writing at once (the
// console and `hatchyard console oidc rotate --now`) one waits for the other
// and then sees what it wrote; each row it replaces must pass
// oidckeys.CheckUpdate. Rows are never deleted: Prune leaves tombstones.
type keyTable struct {
	st *Store
	// table is the table the keys live in: oauth_keys (the ID-token keys)
	// when empty, or oauth_at_keys (the gateway access-token keys,
	// mcp_keys.go). It is never taken from a request.
	table string
}

// name is the key table's name.
func (k keyTable) name() string {
	if k.table == "" {
		return "oauth_keys"
	}
	return k.table
}

var _ oidckeys.KeyStore = keyTable{}

const keyColumns = `kid, sealed_private, public_jwk, created_at, activated_at, retired_at, unpublish_at`

func scanKeyRow(sc rowScanner) (oidckeys.Sealed, error) {
	var (
		r                               oidckeys.Sealed
		pub                             string
		created                         string
		activated, retired, unpublishAt sql.NullString
	)
	if err := sc.Scan(&r.KID, &r.Sealed, &pub, &created, &activated, &retired, &unpublishAt); err != nil {
		return oidckeys.Sealed{}, err
	}
	r.PublicJWK = []byte(pub)
	var err error
	if r.CreatedAt, err = parseKeyTime(sql.NullString{String: created, Valid: true}); err != nil {
		return oidckeys.Sealed{}, err
	}
	if r.ActivatedAt, err = parseKeyTime(activated); err != nil {
		return oidckeys.Sealed{}, err
	}
	if r.RetiredAt, err = parseKeyTime(retired); err != nil {
		return oidckeys.Sealed{}, err
	}
	if r.UnpublishAt, err = parseKeyTime(unpublishAt); err != nil {
		return oidckeys.Sealed{}, err
	}
	return r, nil
}

// Load returns every row, tombstones included.
func (k keyTable) Load(ctx context.Context) ([]oidckeys.Sealed, error) {
	rows, err := k.st.db.QueryContext(ctx, `SELECT `+keyColumns+` FROM `+k.name())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []oidckeys.Sealed
	for rows.Next() {
		r, err := scanKeyRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Save is SaveAll of one row.
func (k keyTable) Save(ctx context.Context, r oidckeys.Sealed) error { return k.SaveAll(ctx, r) }

// SaveAll writes rows in one transaction: all of them or none.
func (k keyTable) SaveAll(ctx context.Context, rows ...oidckeys.Sealed) error {
	return k.writeLocked(ctx, func(conn *sql.Conn) error {
		for _, r := range rows {
			r = normKeyRow(r)
			prev, err := scanKeyRow(conn.QueryRowContext(ctx, `SELECT `+keyColumns+` FROM `+k.name()+` WHERE kid = ?`, r.KID))
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return err
			default:
				if err := oidckeys.CheckUpdate(prev, r); err != nil {
					return err
				}
			}
			sealed := r.Sealed
			if sealed == nil {
				sealed = []byte{}
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO `+k.name()+` (`+keyColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(kid) DO UPDATE SET sealed_private = excluded.sealed_private, public_jwk = excluded.public_jwk, created_at = excluded.created_at,
  activated_at = excluded.activated_at, retired_at = excluded.retired_at, unpublish_at = excluded.unpublish_at`,
				r.KID, sealed, string(r.PublicJWK), keyTimeText(r.CreatedAt), keyTimeOrNull(r.ActivatedAt), keyTimeOrNull(r.RetiredAt), keyTimeOrNull(r.UnpublishAt)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Prune turns rows no longer needed into tombstones (see oidckeys.KeyStore):
// retired rows unpublished at or before before, and pending rows made
// before it, which are also marked retired and unpublished at before. It
// clears the key columns and keeps the kid and times. It runs no
// CheckUpdate: clearing a key is the one change the contract gives Prune.
func (k keyTable) Prune(ctx context.Context, before time.Time) error {
	b := keyTimeText(before)
	return k.writeLocked(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `UPDATE `+k.name()+` SET sealed_private = x'', public_jwk = '', retired_at = ?, unpublish_at = ?
WHERE retired_at IS NULL AND activated_at IS NULL AND created_at < ?`, b, b, b); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE `+k.name()+` SET sealed_private = x'', public_jwk = ''
WHERE retired_at IS NOT NULL AND (unpublish_at IS NULL OR unpublish_at <= ?) AND (length(sealed_private) > 0 OR public_jwk != '')`, b)
		return err
	})
}

// writeLocked is Store.writeLocked.
func (k keyTable) writeLocked(ctx context.Context, f func(conn *sql.Conn) error) error {
	return k.st.writeLocked(ctx, f)
}

// writeLocked runs f inside BEGIN IMMEDIATE on one connection, so the
// write lock is taken before anything is read: a second writer waits (the
// busy timeout) rather than reading a row that is about to change. f's
// error rolls everything back.
func (s *Store) writeLocked(ctx context.Context, f func(conn *sql.Conn) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	done := false
	defer func() {
		if done {
			return
		}
		if _, rbErr := conn.ExecContext(context.Background(), "ROLLBACK"); rbErr != nil {
			// Never hand a connection with an open transaction back to
			// the pool: drop it.
			conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if err := f(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	done = true
	return nil
}

// keySealer is the oidckeys.Sealer over the master-key sealer. oidckeys
// passes the additional data itself ("oidc-key:<kid>"), so a sealed key
// copied onto another row does not open.
type keySealer struct{ s *Sealer }

var _ oidckeys.Sealer = keySealer{}

func (k keySealer) Seal(plaintext, aad []byte) ([]byte, error) { return k.s.raw().Seal(plaintext, aad) }

func (k keySealer) Open(sealed, aad []byte) ([]byte, error) {
	pt, err := k.s.raw().Open(sealed, aad)
	if err != nil {
		return nil, ErrUnseal
	}
	return pt, nil
}

// loadSigningKeys opens the signing keys at start. A key this master key
// cannot open is replaced (ReplaceUnopenable): the old key's public half
// stays published for a day, so it is retired, never treated as
// compromised. That is said once, at Error.
func (s *Server) loadSigningKeys(ctx context.Context) error {
	keys, err := oidckeys.New(ctx, keyTable{st: s.store}, keySealer{s: s.sealer}, oidckeys.Options{Now: s.now, ReplaceUnopenable: true})
	if err != nil {
		return fmt.Errorf("the sign-in keys could not be loaded: %w", err)
	}
	s.keys = keys
	if err := s.loadGatewayKeys(ctx); err != nil {
		return err
	}
	// One line for both key sets: they are sealed with the same master key.
	if w := append(keys.Warnings(), s.atKeys.Warnings()...); len(w) > 0 {
		s.log.ErrorContext(ctx, "a sign-in key could not be opened with this master key, or was damaged, and was replaced; people signed in to apps through Hatchyard may have to sign in again",
			"details", strings.Join(w, "; "))
	}
	return nil
}

// keySweepTimeout bounds one key sweep. A sweep that runs out of time
// changes nothing it had not committed, and runs again in the next hourly
// sweep.
const keySweepTimeout = 30 * time.Second

// RotateSigningKeys is the hourly key sweep: it makes the next key a day
// before it is due, lets it sign once it has been published for a day,
// then prunes keys no longer needed. Losing a race with another process
// (rotate --now on the command line) is not an error: it reloads and tries
// again.
//
// Lock order. The store has one database connection. A token exchange or
// refresh holds it for its transaction and, inside it, signs the ID token,
// which takes the signing keys' lock (oidckeys' k.mu) for reading. A key
// save does the reverse: oidckeys holds k.mu while it writes the table,
// which waits for the connection. Run at the same moment, each would wait
// for the other for ever, and every request after them would queue behind
// the connection. So both take s.keyOps first: token answers shared
// (tokenEndpoint's codeGrant and refreshGrant, before they touch the
// store), this sweep alone. The order is then always keyOps, connection,
// k.mu, on both sides. A lock around the whole sweep, rather than signing
// outside the transaction, keeps the rule that a signing failure stores
// nothing, and needs no change in oidckeys. ReloadSigningKeys needs no
// keyOps: it reads the table before it takes k.mu and holds no connection
// while it has it. The timeout is a backstop, so a sweep can never wait
// for the connection for ever.
func (s *Server) RotateSigningKeys(ctx context.Context) error {
	if s.keySweepStarted != nil {
		s.keySweepStarted()
	}
	ctx, cancel := context.WithTimeout(ctx, keySweepTimeout)
	defer cancel()
	s.keyOps.Lock()
	defer s.keyOps.Unlock()
	_, err := s.keys.RotateIfDue(ctx)
	if errors.Is(err, oidckeys.ErrStaleUpdate) {
		if err = s.keys.Reload(ctx); err == nil {
			_, err = s.keys.RotateIfDue(ctx)
		}
	}
	if err != nil {
		err = fmt.Errorf("the sign-in keys could not be rotated: %w", err)
	} else if perr := s.keys.Prune(ctx); perr != nil {
		err = fmt.Errorf("old sign-in keys could not be pruned: %w", perr)
	}
	// The gateway token keys rotate even when the sign-in keys failed.
	return errors.Join(err, s.rotateGatewayKeys(ctx))
}

// SweepSigningKeys is the hourly key sweep as the console's housekeeping
// runs it: a failure is logged at Error, so it reaches Health and Sentry.
func (s *Server) SweepSigningKeys(ctx context.Context) {
	if err := s.RotateSigningKeys(ctx); err != nil {
		s.log.ErrorContext(ctx, "the hourly sign-in key check failed; the console keeps signing with the current key and tries again in an hour",
			"err", err)
	}
}

// ReloadSigningKeys runs every minute, so a rotate --now from the command
// line reaches the running console. A failure is logged at Error once, when
// it starts or changes, not every minute; the return to normal once at Info.
func (s *Server) ReloadSigningKeys(ctx context.Context) {
	// Both key sets are sealed with the same master key, so one state and
	// one log line cover them: the gateway token keys' error counts when
	// the sign-in keys have none of their own.
	err := s.keys.Reload(ctx)
	if atErr := s.atKeys.Reload(ctx); err == nil && atErr != nil {
		err = fmt.Errorf("the gateway token keys: %w", atErr)
	}
	state := ""
	if err != nil {
		state = err.Error()
	}
	if w := s.keys.Warnings(); err == nil && len(w) > 0 {
		state = strings.Join(w, "; ")
	}
	s.keysMu.Lock()
	changed := state != s.keysState
	s.keysState = state
	s.keysMu.Unlock()
	if !changed {
		return
	}
	switch {
	case errors.Is(err, oidckeys.ErrOpenKey):
		s.log.ErrorContext(ctx, "the sign-in keys changed, but the new key could not be opened with this master key, so the console cannot sign anyone in to apps or give MCP clients tokens. Restart the console with the current master key.",
			"err", err)
	case err != nil:
		s.log.ErrorContext(ctx, "the sign-in keys could not be read", "err", err)
	case state != "":
		s.log.ErrorContext(ctx, "a sign-in key could not be opened with this master key, or was damaged; it is not used", "details", state)
	default:
		s.log.InfoContext(ctx, "the sign-in keys are readable again")
	}
}

// RotateSigningKeysNow is `hatchyard console oidc rotate --now`, for a key
// that may have been stolen: a new key signs at once and every old key
// leaves the key set at once, so every ID token signed so far stops
// verifying, and every app grant is revoked with its tokens. A key this
// master key cannot open is replaced first; repaired
// reports that, so the command can say to restart the console with the
// current master key.
func RotateSigningKeysNow(ctx context.Context, st *Store, sealer *Sealer) (repaired bool, err error) {
	return rotateSigningKeysNow(ctx, st, sealer, time.Now)
}

func rotateSigningKeysNow(ctx context.Context, st *Store, sealer *Sealer, now func() time.Time) (repaired bool, err error) {
	keys, err := oidckeys.New(ctx, keyTable{st: st}, keySealer{s: sealer}, oidckeys.Options{Now: now, ReplaceUnopenable: true})
	if err != nil {
		return false, fmt.Errorf("the sign-in keys could not be loaded: %w", err)
	}
	if err := keys.RetireNow(ctx); err != nil {
		return false, fmt.Errorf("a new sign-in key could not be made: %w", err)
	}
	// The access-token keys are sealed with the same master key: they go
	// too.
	if err := retireGatewayKeysNow(ctx, st, sealer, now); err != nil {
		return false, fmt.Errorf("a new gateway token key could not be made: %w", err)
	}
	// A stolen key could have signed anything, so every app sign-in ends
	// and everyone signs in again.
	if err := st.RevokeAllGrants(now()); err != nil {
		return false, fmt.Errorf("a new sign-in key was made, but app sign-ins could not be ended; run the command again: %w", err)
	}
	return len(keys.Warnings()) > 0, nil
}

// jwksHandler serves the public signing keys (GET /api/oauth/jwks).
func (s *Server) jwksHandler(w http.ResponseWriter, r *http.Request) {
	writePublicJSON(w, s.keys.JWKS())
}

// discovery serves the provider's metadata
// (GET /.well-known/openid-configuration).
func (s *Server) discovery(w http.ResponseWriter, r *http.Request) {
	writePublicJSON(w, s.discoveryDoc)
}

// writePublicJSON answers with a public document clients may cache for an
// hour, in place of the no-store every other answer gets.
func writePublicJSON(w http.ResponseWriter, body []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "public, max-age=3600")
	w.Write(body)
}
