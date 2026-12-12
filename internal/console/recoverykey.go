package console

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/hatch-work/hatchyard/internal/setuprecord"
)

// A new server with a data disk gets a recovery key made by the console
// (docs/specs/2026-12-11-hatchyard-keep-disk.md, "Where the restore key
// lives"). The console keeps it sealed on the order, so it can bring the
// server back from its kept disk later. The key never goes in the
// droplet's user data, which the server's pods can read from the metadata
// service: the first-boot script fetches it over HTTPS with the order's
// registration token and pipes it straight into hatchyard up. It is never
// logged, audited, shown or put in an error.

// recoveryKeyOn reports whether a new server installing release version,
// with a data disk or not (disk), gets a recovery key. The same answer
// decides whether the key is made and whether the first-boot script asks
// for it, so the two always agree.
func recoveryKeyOn(disk bool, version string) bool {
	return disk && versionAtLeast(version, recoveryKeySince)
}

// recoveryKeyAAD binds a sealed recovery key to its order.
func recoveryKeyAAD(orderID string) string { return "order-recovery-key/" + orderID }

// keepRecoveryKey makes a recovery key for order orderID, seals it and
// stores it on the order, unless the order already has one: an order keeps
// its first key, so every try at creating its server and every re-run of
// the first-boot script hands over the same key.
func (s *Server) keepRecoveryKey(orderID string) error {
	k, err := setuprecord.NewKey()
	if err != nil {
		return err
	}
	sealed, err := s.sealer.Seal(recoveryKeyAAD(orderID), []byte(k.String()))
	if err != nil {
		return errors.New("the server's recovery key could not be sealed")
	}
	return s.store.SetOrderRecoveryKey(orderID, sealed)
}

// SetOrderRecoveryKey stores order id's sealed recovery key when it has
// none yet; an order's first key is kept for good.
func (s *Store) SetOrderRecoveryKey(id string, sealed []byte) error {
	if len(sealed) == 0 {
		return errors.New("no sealed recovery key was given")
	}
	_, err := s.db.Exec(`UPDATE orders SET recovery_key = ? WHERE id = ? AND recovery_key IS NULL`, sealed, id)
	return err
}

// OrderRecoveryKey is order id's sealed recovery key, ErrNotFound when it
// has none.
func (s *Store) OrderRecoveryKey(id string) ([]byte, error) {
	var sealed []byte
	err := s.db.QueryRow(`SELECT recovery_key FROM orders WHERE id = ?`, id).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) || err == nil && len(sealed) == 0 {
		return nil, ErrNotFound
	}
	return sealed, err
}

// NoteRecoveryKeyFetched records that order id's server fetched its
// recovery key at at.
func (s *Store) NoteRecoveryKeyFetched(id string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET recovery_key_fetched_at = ? WHERE id = ?`, ts(at), id))
}

type recoveryKeyBody struct {
	Token string `json:"token"`
}

// apiRecoveryKey hands an ordered server its recovery key, for its
// registration token, while the order waits for it to register. The
// first-boot script may fetch it again when it is run again after being
// cut off; once the server has registered, the token is void and the key
// is not handed out again.
func (s *Server) apiRecoveryKey(w http.ResponseWriter, r *http.Request) {
	var body recoveryKeyBody
	if !s.apiBody(w, r, &body) {
		return
	}
	o, ok := s.orderForToken(w, body.Token)
	if !ok {
		return
	}
	if o.InstallRow != "" {
		apiError(w, http.StatusConflict, "that server has already registered")
		return
	}
	sealed, err := s.store.OrderRecoveryKey(o.ID)
	if errors.Is(err, ErrNotFound) {
		apiError(w, http.StatusNotFound, "that order has no recovery key")
		return
	}
	if err != nil {
		panic(err)
	}
	plain, err := s.sealer.Open(recoveryKeyAAD(o.ID), sealed)
	var k setuprecord.Key
	if err == nil {
		k, err = setuprecord.ParseKey(string(plain))
	}
	if err != nil {
		// Neither error carries the key.
		s.log.ErrorContext(r.Context(), "order: the server's recovery key could not be opened", "order_id", o.ID, "err", err)
		apiError(w, http.StatusInternalServerError, "the console could not read this server's recovery key")
		return
	}
	if err := s.store.NoteRecoveryKeyFetched(o.ID, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
		panic(err)
	}
	s.audit(o.AccountID, "order_recovery_key_fetched", "order "+o.ID)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]string{"recovery_key": k.String()})
}
