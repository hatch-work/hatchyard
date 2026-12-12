package console

// The command line's sign-in for site admins (hatchyard ops). It had no
// way to sign in to the console, so this is a device sign-in, as a TV app
// does it: the command line asks POST /api/ops/device for a device code
// and a short user code, and tells the person to open /ops/device and
// enter the user code; a signed-in site admin enters it there and allows
// it (audited); the command line asks POST /api/ops/device/token until it
// gets an ops token, good for opsTokenLife, kept on the admin's machine.
// Codes live opsDeviceLife and are used once; only hashes of codes and
// tokens are stored. Every use of a token checks again that its account
// is an enabled site admin.

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	opsDeviceLife = 10 * time.Minute
	opsTokenLife  = 12 * time.Hour
	// opsDevicesPerHour caps the device codes one address may ask for.
	opsDevicesPerHour = 10
	// opsTokenPrefix starts every ops token, so a leaked one is easy to
	// recognise.
	opsTokenPrefix = "hyops_"
	// OpsDevicePath is where a site admin enters a user code.
	OpsDevicePath = "/ops/device"
	// userCodeAlphabet has no letters that read alike (no 0, O, 1, I).
	userCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

// --- the store ---

func (s *Store) newOpsDevice(deviceHash, userHash string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ops_devices (device_hash, user_hash, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		deviceHash, userHash, ts(at), ts(at.Add(opsDeviceLife)))
	return err
}

// approveOpsDevice lets account use the live, not yet allowed code whose
// user code hashes to userHash; false when there is none.
func (s *Store) approveOpsDevice(userHash string, account int64, now time.Time) (bool, error) {
	res, err := s.db.Exec(`UPDATE ops_devices SET account_id = ?, approved_at = ? WHERE user_hash = ? AND account_id IS NULL AND expires_at > ?`,
		account, ts(now), userHash, ts(now))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// takeOpsDevice reads the device code's state and, once it is allowed,
// deletes it: it gives one token. account is 0 while it waits.
func (s *Store) takeOpsDevice(deviceHash string, now time.Time) (account int64, expired bool, err error) {
	var acct sql.NullInt64
	var expires string
	err = s.db.QueryRow(`SELECT account_id, expires_at FROM ops_devices WHERE device_hash = ?`, deviceHash).Scan(&acct, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, true, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !now.Before(parseTS(expires)) {
		_, err := s.db.Exec(`DELETE FROM ops_devices WHERE device_hash = ?`, deviceHash)
		return 0, true, err
	}
	if !acct.Valid {
		return 0, false, nil
	}
	res, err := s.db.Exec(`DELETE FROM ops_devices WHERE device_hash = ?`, deviceHash)
	if err != nil {
		return 0, false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, true, nil // taken by a request at the same time
	}
	return acct.Int64, false, nil
}

func (s *Store) newOpsToken(tokenHash string, account int64, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ops_tokens (token_hash, account_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		tokenHash, account, ts(at), ts(at.Add(opsTokenLife)))
	return err
}

// opsTokenAccount is the account of a live ops token, or ErrNotFound.
func (s *Store) opsTokenAccount(tokenHash string, now time.Time) (int64, error) {
	var acct int64
	err := s.db.QueryRow(`SELECT account_id FROM ops_tokens WHERE token_hash = ? AND expires_at > ?`, tokenHash, ts(now)).Scan(&acct)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return acct, err
}

func (s *Store) deleteOpsToken(tokenHash string) error {
	_, err := s.db.Exec(`DELETE FROM ops_tokens WHERE token_hash = ?`, tokenHash)
	return err
}

// pruneOps deletes device codes and tokens past their time.
func (s *Store) pruneOps(now time.Time) error {
	if _, err := s.db.Exec(`DELETE FROM ops_devices WHERE expires_at <= ?`, ts(now)); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM ops_tokens WHERE expires_at <= ?`, ts(now))
	return err
}

// writeJSONTo writes v as the answer's JSON body.
func writeJSONTo(w http.ResponseWriter, v any) {
	json.NewEncoder(w).Encode(v)
}

// --- codes ---

// newUserCode is 8 characters from userCodeAlphabet, shown as XXXX-XXXX.
func newUserCode() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, 0, 9)
	for i, c := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, userCodeAlphabet[int(c)%len(userCodeAlphabet)])
	}
	return string(out), nil
}

// normalUserCode is a typed user code in the form it was hashed in.
func normalUserCode(s string) string {
	s = strings.ToUpper(strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, s))
	if len(s) != 8 {
		return ""
	}
	return s[:4] + "-" + s[4:]
}

// --- the API ---

type opsDeviceAnswer struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	VerifyURL  string `json:"verify_url"`
	Interval   int    `json:"interval"`
	ExpiresIn  int    `json:"expires_in"`
}

// apiOpsDevice starts a command line's sign-in.
func (s *Server) apiOpsDevice(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	if !s.opsDevices.take(clientIP(r, s.proxyHops), now) {
		w.Header().Set("Retry-After", "600")
		apiError(w, http.StatusTooManyRequests, "too many sign-ins from this address; try again later")
		return
	}
	var body struct{}
	if !s.apiBody(w, r, &body) {
		return
	}
	device, err := randomToken()
	if err != nil {
		panic(err)
	}
	user, err := newUserCode()
	if err != nil {
		panic(err)
	}
	if err := s.store.newOpsDevice(hashToken(device), hashToken(user), now); err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	writeJSONTo(w, opsDeviceAnswer{DeviceCode: device, UserCode: user, VerifyURL: s.publicURL + OpsDevicePath, Interval: 5, ExpiresIn: int(opsDeviceLife / time.Second)})
}

// apiOpsDeviceToken gives the command line its token once the code is
// allowed. Errors follow the device sign-in standard's words.
func (s *Server) apiOpsDeviceToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeviceCode string `json:"device_code"`
	}
	if !s.apiBody(w, r, &body) {
		return
	}
	if len(body.DeviceCode) != 43 {
		apiError(w, http.StatusBadRequest, "expired_token")
		return
	}
	now := s.now()
	acct, expired, err := s.store.takeOpsDevice(hashToken(body.DeviceCode), now)
	if err != nil {
		panic(err)
	}
	switch {
	case expired:
		apiError(w, http.StatusBadRequest, "expired_token")
		return
	case acct == 0:
		apiError(w, http.StatusBadRequest, "authorization_pending")
		return
	}
	tok, err := randomToken()
	if err != nil {
		panic(err)
	}
	tok = opsTokenPrefix + tok
	if err := s.store.newOpsToken(hashToken(tok), acct, now); err != nil {
		panic(err)
	}
	s.audit(acct, "ops_token_issued", "")
	w.Header().Set("Content-Type", "application/json")
	writeJSONTo(w, map[string]any{"token": tok, "expires_at": now.Add(opsTokenLife)})
}

// apiOpsLogout ends the token the request carries.
func (s *Server) apiOpsLogout(w http.ResponseWriter, r *http.Request) {
	acct, ok := s.opsAccount(w, r)
	if !ok {
		return
	}
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if err := s.store.deleteOpsToken(hashToken(tok)); err != nil {
		panic(err)
	}
	s.audit(acct.ID, "ops_token_ended", "")
	w.WriteHeader(http.StatusNoContent)
}

// opsAccount is the enabled site admin the request's ops token belongs
// to. Anything else gets the same 401.
func (s *Server) opsAccount(w http.ResponseWriter, r *http.Request) (Account, bool) {
	refuse := func() {
		w.Header().Set("WWW-Authenticate", `Bearer realm="hatchyard-ops"`)
		apiError(w, http.StatusUnauthorized, "sign in again with: hatchyard ops login")
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(tok, opsTokenPrefix) || len(tok) != len(opsTokenPrefix)+43 {
		refuse()
		return Account{}, false
	}
	id, err := s.store.opsTokenAccount(hashToken(tok), s.now())
	if errors.Is(err, ErrNotFound) {
		refuse()
		return Account{}, false
	}
	if err != nil {
		panic(err)
	}
	acct, err := s.store.AccountByID(id)
	if err != nil || acct.Disabled || !acct.Admin {
		refuse()
		return Account{}, false
	}
	return acct, true
}

// --- the page ---

// opsDevicePage is where a site admin enters a command line's user code.
func (s *Server) opsDevicePage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	s.render(w, http.StatusOK, "ops_device", page{Title: "Sign in the command line", Account: st.account, CSRF: st.session.CSRF})
}

func (s *Server) opsDeviceSubmit(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	code := normalUserCode(r.PostForm.Get("code"))
	ok := false
	if code != "" {
		var err error
		if ok, err = s.store.approveOpsDevice(hashToken(code), st.account.ID, s.now()); err != nil {
			panic(err)
		}
	}
	if !ok {
		s.render(w, http.StatusBadRequest, "ops_device", page{Title: "Sign in the command line", Account: st.account, CSRF: st.session.CSRF,
			Error: "That code is not one waiting to sign in. Codes work once and for 10 minutes; run the command again for a new one."})
		return
	}
	s.audit(st.account.ID, "ops_device_approved", "")
	s.render(w, http.StatusOK, "ops_device", page{Title: "Sign in the command line", Account: st.account, CSRF: st.session.CSRF,
		Notice: fmt.Sprintf("The command line is signed in as %s for 12 hours. You can close this page.", st.account.Email)})
}
