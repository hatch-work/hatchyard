package console

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The overview's read-only keys. One per install, made with the operator
// key under a lock for that install, expiring on the gateway after
// overviewKeyLife and made again before then. A key it replaces, and the
// key of an install that is removed or whose owner left the team, is
// queued for revoking: tried at once on a context of its own, then every
// tick until the gateway says it is gone.
const (
	// overviewKeyLife is how long the gateway accepts an overview key.
	overviewKeyLife = gateway.MaxKeyLifetime
	// overviewKeyRenew is the age at which a key is made again.
	overviewKeyRenew = overviewKeyLife - 5*24*time.Hour
	// overviewRevokeTimeout bounds one revoke.
	overviewRevokeTimeout = 10 * time.Second
)

// overviewAAD is the sealing context of an install's overview key, so it
// can never be opened as the install's operator key or the other way round.
func overviewAAD(installID string) string { return installID + "/overview" }

// revokeAAD is the sealing context of the operator key kept to revoke one
// overview key.
func revokeAAD(keyName string) string { return "overview-revoke/" + keyName }

// overviewKeyTag is the part of an overview key's name that says which
// console install made it, so replacing one never touches another
// account's key on the same gateway.
func overviewKeyTag(in *Install) string {
	return overviewKeyPrefix + "-" + in.ID[:min(8, len(in.ID))] + "-"
}

// stackLock is the lock for one install's overview key.
func (s *Server) stackLock(installID string) *sync.Mutex {
	s.overviewMu.Lock()
	defer s.overviewMu.Unlock()
	if s.overviewLocks == nil {
		s.overviewLocks = map[string]*sync.Mutex{}
	}
	m, ok := s.overviewLocks[installID]
	if !ok {
		m = &sync.Mutex{}
		s.overviewLocks[installID] = m
	}
	return m
}

// mintOverviewKey makes the install's overview key with its operator key,
// stores it sealed, and queues every other overview key of this install on
// the gateway for revoking. The caller holds the install's stackLock.
func (s *Server) mintOverviewKey(ctx context.Context, in *Install) (string, overviewKey, error) {
	op, ok := s.installClient(in)
	if !ok {
		return "", overviewKey{}, problemNoKey
	}
	bundles, err := op.ListBundles(ctx)
	if err != nil {
		return "", overviewKey{}, err
	}
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", overviewKey{}, err
	}
	name := overviewKeyTag(in) + hex.EncodeToString(suffix[:])
	apps, err := s.store.AskBundles(in.ID)
	if err != nil {
		return "", overviewKey{}, err
	}
	grants := overviewGrants(bundles, apps)
	plain, _, err := op.CreateKeyExpiring(ctx, name, grants, overviewKeyLife)
	if client.StatusCode(err) == http.StatusBadRequest {
		if strings.Contains(err.Error(), gateway.ObserverGrant) || strings.Contains(err.Error(), "expires_in") {
			return "", overviewKey{}, problemOldGateway
		}
		return "", overviewKey{}, problemOdd
	}
	if err != nil {
		return "", overviewKey{}, err
	}
	sealed, err := s.sealer.Seal(overviewAAD(in.ID), []byte(plain))
	k := overviewKey{Name: name, Grants: grants, Sealed: sealed, Created: s.now()}
	if err == nil {
		err = s.store.PutOverviewKey(in.ID, k, k.Created)
	}
	if err != nil {
		// Not kept, so it must not stay live.
		s.revokeOverviewKeys(in, []string{name})
		return "", overviewKey{}, err
	}
	s.audit(in.AccountID, "overview_key_made", "install "+in.ID+" key "+name)
	// Every other key this install made: the one replaced, and any left by
	// an earlier failure.
	if keys, err := op.ListKeys(ctx); err == nil {
		var old []string
		for _, kk := range keys {
			if !kk.Revoked && kk.Name != name && strings.HasPrefix(kk.Name, overviewKeyTag(in)) {
				old = append(old, kk.Name)
			}
		}
		s.revokeOverviewKeys(in, old)
	}
	return plain, k, nil
}

// overviewReader is the install's read-only key, made (or made again when
// it is near its expiry or cannot be opened) when needed. The caller holds
// the install's stackLock.
func (s *Server) overviewReader(ctx context.Context, in *Install) (string, overviewKey, error) {
	k, err := s.store.OverviewKey(in.ID)
	if errors.Is(err, ErrNotFound) {
		return s.mintOverviewKey(ctx, in)
	}
	if err != nil {
		return "", overviewKey{}, err
	}
	plain, err := s.sealer.Open(overviewAAD(in.ID), k.Sealed)
	if err != nil || s.now().Sub(k.Created) > overviewKeyRenew {
		return s.mintOverviewKey(ctx, in)
	}
	return string(plain), k, nil
}

// revokeOverviewKeys queues the named keys of the install's gateway for
// revoking and tries each once now, on a context of its own.
func (s *Server) revokeOverviewKeys(in *Install, names []string) {
	if len(names) == 0 {
		return
	}
	op, err := s.sealer.Open(in.ID, in.SealedKey)
	if err != nil {
		return // no operator key: the keys expire on the gateway
	}
	for _, name := range names {
		sealed, err := s.sealer.Seal(revokeAAD(name), op)
		if err != nil {
			continue
		}
		r := overviewRevoke{KeyName: name, URL: in.URL, PinIP: in.PinIP, SealedOp: sealed, Expires: s.now().Add(overviewKeyLife)}
		if err := s.store.QueueOverviewRevoke(r); err != nil {
			s.log.ErrorContext(context.Background(), "an overview key could not be queued for revoking", "err", err)
			continue
		}
		s.tryOverviewRevoke(r)
	}
}

// tryOverviewRevoke revokes one queued key, and forgets it once the
// gateway says it is gone, the key has expired anyway, or the gateway no
// longer takes the operator key (the key then expires on its own).
func (s *Server) tryOverviewRevoke(r overviewRevoke) {
	ctx, cancel := context.WithTimeout(context.Background(), overviewRevokeTimeout)
	defer cancel()
	done := !s.now().Before(r.Expires)
	if !done {
		op, err := s.sealer.Open(revokeAAD(r.KeyName), r.SealedOp)
		if err != nil {
			done = true
		} else {
			var c *client.Client
			if ip, perr := netip.ParseAddr(r.PinIP); perr == nil {
				c = s.pinnedGatewayClient(r.URL, string(op), ip)
			} else {
				c = s.gatewayClient(r.URL, string(op))
			}
			err := c.RevokeKey(ctx, r.KeyName)
			switch client.StatusCode(err) {
			case 0:
				done = err == nil
			case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden, http.StatusOK, http.StatusNoContent:
				done = true
			default:
				// Any other refusal names a key the gateway has not revoked.
				done = strings.Contains(err.Error(), "no key named")
			}
		}
	}
	if done {
		_ = s.store.DoneOverviewRevoke(r.KeyName)
		return
	}
	_ = s.store.TriedOverviewRevoke(r.KeyName, s.now())
}

// RetryOverviewRevokes tries every overview key still to revoke. The
// console runs it every tick.
func (s *Server) RetryOverviewRevokes(ctx context.Context) {
	list, err := s.store.OverviewRevokes(100)
	if err != nil {
		s.log.ErrorContext(ctx, "overview keys to revoke could not be read", "err", err)
		return
	}
	for _, r := range list {
		if ctx.Err() != nil {
			return
		}
		s.tryOverviewRevoke(r)
	}
}

// dropOverview revokes an install's overview key and forgets its cache:
// the install is being removed, or its owner left the team.
func (s *Server) dropOverview(in *Install) {
	l := s.stackLock(in.ID)
	l.Lock()
	defer l.Unlock()
	if k, err := s.store.OverviewKey(in.ID); err == nil {
		s.revokeOverviewKeys(in, []string{k.Name})
	}
	if err := s.store.DeleteOverview(in.ID); err != nil {
		s.log.ErrorContext(context.Background(), "an install's overview could not be forgotten", "err", err)
	}
	s.bell.forget(0) // which teams saw the install is not known here
}
