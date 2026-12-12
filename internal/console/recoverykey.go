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

// carryRecoveryKey decides whether order o, about to take kept's kept data
// disk, may take it, and with which key. An order without a recovery key
// (pinned before recoveryKeySince) takes it as before, with nothing
// carried. One with a key takes it only when kept has a key too and the
// same workspace address: then carried is kept's key, sealed again for o,
// to replace o's own. why says, without any key material, why the disk is
// not taken; it is "" when it may be.
func (s *Server) carryRecoveryKey(o, kept *Order) (carried []byte, why string, err error) {
	if _, err := s.store.OrderRecoveryKey(o.ID); errors.Is(err, ErrNotFound) {
		return nil, "", nil
	} else if err != nil {
		return nil, "", err
	}
	if kept.Slug == "" || kept.Slug != o.Slug {
		return nil, "the kept disk belongs to another workspace address", nil
	}
	sealed, err := s.store.OrderRecoveryKey(kept.ID)
	if errors.Is(err, ErrNotFound) {
		return nil, "the kept disk's order has no recovery key", nil
	}
	if err != nil {
		return nil, "", err
	}
	plain, err := s.sealer.Open(recoveryKeyAAD(kept.ID), sealed)
	if err == nil {
		_, err = setuprecord.ParseKey(string(plain))
	}
	if err != nil {
		return nil, "", errors.New("the kept order's recovery key could not be opened")
	}
	carried, err = s.sealer.Seal(recoveryKeyAAD(o.ID), plain)
	if err != nil {
		return nil, "", errors.New("the recovery key could not be sealed for the new order")
	}
	return carried, "", nil
}

// SetOrderRecoveryKey stores order id's sealed recovery key when it has
// none yet; an order's first key is kept for good.
func (s *Store) SetOrderRecoveryKey(id string, sealed []byte) error {
	if len(sealed) == 0 {
		return errors.New("no sealed recovery key was given")
	}
	res, err := s.db.Exec(`UPDATE orders SET recovery_key = ? WHERE id = ? AND recovery_key IS NULL`, sealed, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	// Nothing changed: fine when the order already has its key, not when
	// there is no such order.
	_, err = s.OrderRecoveryKey(id)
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
// recovery key at at. first is true for the order's first fetch.
func (s *Store) NoteRecoveryKeyFetched(id string, at time.Time) (first bool, err error) {
	res, err := s.db.Exec(`UPDATE orders SET recovery_key_fetched_at = ? WHERE id = ? AND recovery_key_fetched_at IS NULL`, ts(at), id)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return true, nil
	}
	return false, oneRow(s.db.Exec(`UPDATE orders SET recovery_key_fetched_at = ? WHERE id = ?`, ts(at), id))
}

type recoveryKeyBody struct {
	Token string `json:"token"`
}

// apiRecoveryKey hands an ordered server its recovery key, for its
// registration token, while the order waits for it to register. The
// first-boot script may fetch it again when it is run again after being
// cut off (recovery_key_fetched_at is the last fetch; the audit log has
// the first); once the server has registered, the token is void and the key
// is not handed out again.
func (s *Server) apiRecoveryKey(w http.ResponseWriter, r *http.Request) {
	var body recoveryKeyBody
	if !s.apiBody(w, r, &body) {
		return
	}
	if run, ok := s.testRunForToken(body.Token); ok {
		s.testRunRecoveryKey(w, r, &run) // a test run's server (testrun.go)
		return
	}
	o, ok := s.orderForToken(w, body.Token)
	if !ok {
		return
	}
	// A stopped server started again keeps its workspace (its install
	// row) and fetches the same key while it waits to register again.
	if o.InstallRow != "" && !o.Restarting {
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
	// Only the first fetch is audited: anyone holding the token could
	// otherwise fill the audit log while the order waits.
	first, err := s.store.NoteRecoveryKeyFetched(o.ID, s.now())
	if err != nil && !errors.Is(err, ErrNotFound) {
		panic(err)
	}
	if first {
		s.audit(o.AccountID, "order_recovery_key_fetched", "order "+o.ID)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]string{"recovery_key": k.String()})
}
