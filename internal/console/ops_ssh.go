package console

// Support shells (docs/specs/2026-12-12-operations-panel.md, Phase 2).
// The console is an SSH certificate authority: an ed25519 key made on
// first use, sealed with the console's sealer. Servers the console created
// trust it for one principal each, hatchyard-<gateway install id>, which
// they map to root; the key and the principal travel in the answer to the
// server's check-in (sshAnswer). A site admin's command line signs in with
// a device code (ops_device.go) and asks POST /api/ops/ssh-cert for a
// certificate for one server, good for 15 minutes. Each certificate is
// audited, and the server's team sees "Hatchyard support opened a shell on
// your server" in its activity. A server someone added by hand never
// trusts the key, and no certificate is issued for it.

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

const (
	// sshCertLife is how long a certificate is good for.
	sshCertLife = 15 * time.Minute
	// sshCertSkew is how far before now a certificate starts, for a
	// server's clock a little behind.
	sshCertSkew = time.Minute
	// sshCertsPerHour caps the certificates one admin may get.
	sshCertsPerHour = 20
	// sshCAAAD binds the sealed CA key to its use.
	sshCAAAD = "ssh-ca"
)

// sshCAState is the CA key once loaded, and the lock that makes it once.
type sshCAState struct {
	mu     sync.Mutex
	signer ssh.Signer
	certs  *rateLimit
}

// --- the store ---

func (s *Store) sshCAKey() ([]byte, error) {
	var sealed []byte
	err := s.db.QueryRow(`SELECT sealed FROM ssh_ca WHERE only = 1`).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sealed, err
}

// putSSHCAKey stores the sealed CA key unless one is there already; the
// caller then reads whichever was stored.
func (s *Store) putSSHCAKey(sealed []byte, public string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ssh_ca (only, sealed, public, created_at) VALUES (1, ?, ?, ?) ON CONFLICT DO NOTHING`, sealed, public, ts(at))
	return err
}

// liveOrderOn is the newest order the console made for in's gateway (its
// install id and address), not stopped or deleted, or ErrNotFound.
func (s *Store) liveOrderOn(in Install) (Order, error) {
	return scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE state NOT IN (?, ?, ?, ?)
		AND install_row IN (SELECT id FROM installs WHERE install_id = ? AND url = ?)
		ORDER BY created_at DESC, id LIMIT 1`,
		orderDeleted, orderDeleting, orderStopped, orderStopping, in.InstallID, in.URL))
}

// teamsOn is every team with a workspace on in's gateway.
func (s *Store) teamsOn(in Install) ([]int64, error) {
	rows, err := s.db.Query(`SELECT DISTINCT team_id FROM installs WHERE install_id = ? AND url = ? ORDER BY team_id`, in.InstallID, in.URL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// --- the key ---

// sshSigner is the console's CA key, made and stored on first use.
func (s *Server) sshSigner() (ssh.Signer, error) {
	s.sshCA.mu.Lock()
	defer s.sshCA.mu.Unlock()
	if s.sshCA.signer != nil {
		return s.sshCA.signer, nil
	}
	sealed, err := s.store.sshCAKey()
	if errors.Is(err, ErrNotFound) {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		sig, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			return nil, err
		}
		box, err := s.sealer.Seal(sshCAAAD, priv.Seed())
		if err != nil {
			return nil, err
		}
		if err := s.store.putSSHCAKey(box, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sig.PublicKey()))), s.now()); err != nil {
			return nil, err
		}
		s.audit(0, "ssh_ca_created", "")
		sealed, err = s.store.sshCAKey()
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	seed, err := s.sealer.Open(sshCAAAD, sealed)
	if err != nil {
		return nil, fmt.Errorf("the SSH certificate key could not be opened: %w", err)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("the stored SSH certificate key is not an ed25519 key")
	}
	signer, err := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(seed))
	if err != nil {
		return nil, err
	}
	s.sshCA.signer = signer
	return signer, nil
}

// sshServer reports whether install row in is on a server the console
// looks after: its gateway (install id and address) is one the console
// created, whose order is live. Only those trust the key. It returns the
// order and its own install row, the server's.
func (s *Server) sshServer(in *Install) (Order, Install, bool) {
	o, err := s.store.liveOrderOn(*in)
	if err != nil {
		return Order{}, Install{}, false
	}
	server, err := s.store.installByRow(o.InstallRow)
	if err != nil || server.PinIP == "" {
		return Order{}, Install{}, false
	}
	return o, server, true
}

// sshAnswer is the check-in answer for in: the key and principal for a
// server the console created, nil otherwise.
func (s *Server) sshAnswer(in *Install) *gateway.CheckinAnswer {
	if _, _, ok := s.sshServer(in); !ok {
		return nil
	}
	signer, err := s.sshSigner()
	if err != nil {
		s.log.Error("the SSH certificate key could not be read, so servers are not told it", "err", err)
		return nil
	}
	return &gateway.CheckinAnswer{
		SSHCA:        strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))),
		SSHPrincipal: gateway.SSHPrincipalFor(in.InstallID),
	}
}

// writeCheckinAnswer answers a taken check-in: 200 with the answer, or
// 204 when there is nothing to say.
func writeCheckinAnswer(w http.ResponseWriter, a *gateway.CheckinAnswer) {
	if a == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(a)
}

// --- certificates ---

type sshCertRequest struct {
	Server    string `json:"server"`
	PublicKey string `json:"public_key"`
}

type sshCertAnswer struct {
	Certificate string `json:"certificate"`
	// Address is where to connect; the command line never prints it.
	Address string `json:"address"`
	// HostAlias names the server in ssh's known hosts; Name is the
	// workspace's name, for messages.
	HostAlias string    `json:"host_alias"`
	Name      string    `json:"name"`
	User      string    `json:"user"`
	ExpiresAt time.Time `json:"expires_at"`
}

// apiSSHCert gives a site admin's command line a certificate for one
// server.
func (s *Server) apiSSHCert(w http.ResponseWriter, r *http.Request) {
	acct, ok := s.opsAccount(w, r)
	if !ok {
		return
	}
	var req sshCertRequest
	if !s.apiBody(w, r, &req) {
		return
	}
	pub, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(req.PublicKey))
	if err != nil || len(strings.TrimSpace(string(rest))) != 0 || pub.Type() != ssh.KeyAlgoED25519 {
		apiError(w, http.StatusBadRequest, "public_key must be one ed25519 public key in authorized_keys form")
		return
	}
	// The certificate works only from the address that asked for it.
	from, err := netip.ParseAddr(clientIP(r, s.proxyHops))
	if err != nil {
		apiError(w, http.StatusBadRequest, "the console could not tell which address you are asking from")
		return
	}
	in, msg := s.sshTarget(req.Server)
	if msg != "" {
		apiError(w, http.StatusNotFound, msg)
		return
	}
	o, server, ok := s.sshServer(&in)
	if !ok {
		apiError(w, http.StatusForbidden, "Support shells are only for servers Hatchyard created and runs. This one was added by hand or is stopped.")
		return
	}
	now := s.now()
	if at, _, _, _ := s.store.gatewayCheckin(server); at.IsZero() || now.Sub(at) > checkinFresh {
		apiError(w, http.StatusConflict, "This server has not checked in for 15 minutes, so it may not trust the console's key yet. Check it on the Servers page.")
		return
	}
	if !s.sshCA.certs.take(fmt.Sprint(acct.ID), now) {
		w.Header().Set("Retry-After", "600")
		apiError(w, http.StatusTooManyRequests, "You asked for 20 shells in the last hour; try again later.")
		return
	}
	signer, err := s.sshSigner()
	if err != nil {
		panic(err)
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	serial := binary.BigEndian.Uint64(b[:]) >> 1
	until := now.Add(sshCertLife)
	cert := &ssh.Certificate{
		Key:             pub,
		Serial:          serial,
		CertType:        ssh.UserCert,
		KeyId:           fmt.Sprintf("hatchyard account %d install %s", acct.ID, server.ID),
		ValidPrincipals: []string{gateway.SSHPrincipalFor(server.InstallID)},
		ValidAfter:      uint64(now.Add(-sshCertSkew).Unix()),
		ValidBefore:     uint64(until.Unix()),
		Permissions: ssh.Permissions{
			CriticalOptions: map[string]string{"source-address": from.Unmap().String()},
			Extensions:      map[string]string{"permit-pty": ""},
		},
	}
	if err := cert.SignCert(rand.Reader, signer); err != nil {
		panic(err)
	}
	s.audit(acct.ID, "ssh_cert_issued", fmt.Sprintf("install %s order %s serial %d from %s", server.ID, o.ID, serial, from.Unmap()))
	// Every team with a workspace on the server sees it.
	teams, err := s.store.teamsOn(server)
	if err != nil {
		s.log.ErrorContext(r.Context(), "the teams on the server could not be listed, so their activity does not note the shell", "err", err)
	}
	for _, team := range teams {
		if err := s.store.noteSupport(team, "shell", "install "+server.ID, now); err != nil {
			s.log.ErrorContext(r.Context(), "a team's activity could not note the shell", "err", err)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(sshCertAnswer{
		Certificate: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(cert))),
		Address:     server.PinIP, HostAlias: "hatchyard-" + server.ID, Name: server.Name, User: "root", ExpiresAt: until,
	})
}

// sshTarget finds the server asked for: an install row id, or a
// workspace's name when only one has it.
func (s *Server) sshTarget(name string) (Install, string) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return Install{}, "Name a server: its workspace's name or its id from the Servers page."
	}
	all, err := s.store.AllInstalls()
	if err != nil {
		panic(err)
	}
	var found []Install
	for _, ai := range all {
		if ai.ID == name {
			return ai.Install, ""
		}
		if strings.EqualFold(ai.Name, name) {
			found = append(found, ai.Install)
		}
	}
	switch len(found) {
	case 0:
		return Install{}, "No server has that name or id."
	case 1:
		return found[0], ""
	}
	return Install{}, "More than one workspace has that name; use the server's id from the Servers page."
}
