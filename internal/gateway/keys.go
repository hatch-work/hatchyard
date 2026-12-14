package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

var (
	// ErrUnauthenticated is a missing or unknown key.
	ErrUnauthenticated = errors.New("unauthenticated")
	// ErrRevoked is a key that existed and was revoked.
	ErrRevoked = errors.New("this key was revoked")
)

// OperatorGrant is the grant that opens the operator API. It gives no tool access.
const OperatorGrant = "operator"

// ObserverGrant opens a read-only part of the operator API: the audit log,
// the latest scans, the apps, the installed bundles and the install id
// (observerRoutes). It changes nothing, reads no secret and gives no tool
// access; the console's overview key pairs it with bundle read scopes.
const ObserverGrant = "observer"

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// NewKey makes a fresh client key: the plain value shown once to the person,
// and the hash kept in the store.
func NewKey() (plain, hash string) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic("random source unavailable: " + err.Error())
	}
	plain = "hy_" + base64.RawURLEncoding.EncodeToString(raw)
	return plain, HashKey(plain)
}

// HashKey is the hex SHA-256 of a plain key.
func HashKey(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// ParseGrant splits "<bundle>:<scope>" or "operator". Both parts are lower-case
// names: letters, digits and dashes, starting with a letter.
func ParseGrant(s string) (bundle, scope string, err error) {
	if s == OperatorGrant || s == ObserverGrant {
		return "", s, nil
	}
	bundle, scope, ok := strings.Cut(s, ":")
	if !ok || !namePattern.MatchString(bundle) || !namePattern.MatchString(scope) {
		return "", "", fmt.Errorf("grant %q must look like <building block>:<scope>, lower-case letters, digits and dashes (or the word operator)", s)
	}
	return bundle, scope, nil
}

// CreateKey makes a key with the given grants and returns the plain value once.
// Every grant must name a registered bundle and one of its scopes.
func (g *Gateway) CreateKey(ctx context.Context, name string, grants []string) (string, Key, error) {
	if !namePattern.MatchString(name) {
		return "", Key{}, fmt.Errorf("the key name %q must be lower-case letters, digits and dashes, starting with a letter", name)
	}
	if name == AgentKeyName {
		return "", Key{}, fmt.Errorf("the key name %s is kept for the box's agent; pick another name", AgentKeyName)
	}
	g.mu.RLock()
	for _, gr := range grants {
		bundle, scope, err := ParseGrant(gr)
		if err != nil {
			g.mu.RUnlock()
			return "", Key{}, err
		}
		if bundle == "" { // operator or observer
			continue
		}
		valid, ok := g.scopesOf(bundle)
		if !ok {
			g.mu.RUnlock()
			return "", Key{}, fmt.Errorf("no building block named %q is installed", bundle)
		}
		if sort.SearchStrings(valid, scope) >= len(valid) || valid[sort.SearchStrings(valid, scope)] != scope {
			g.mu.RUnlock()
			return "", Key{}, fmt.Errorf("building block %s has no scope %q; valid scopes for %s: %s", bundle, scope, bundle, strings.Join(valid, ", "))
		}
	}
	g.mu.RUnlock()
	plain, hash := NewKey()
	key, err := g.store.InsertKey(name, hash, grants)
	if err != nil {
		if errors.Is(err, store.ErrNameTaken) {
			return "", Key{}, fmt.Errorf("a key named %q already exists; revoke it first or pick another name", name)
		}
		return "", Key{}, fmt.Errorf("the key could not be stored")
	}
	return plain, key, nil
}

// MaxKeyLifetime caps the lifetime asked of an expiring key.
const MaxKeyLifetime = 30 * 24 * time.Hour

// CreateKeyExpiring is CreateKey for a key that stops working after ttl;
// 0 is never. The key is revoked again when its expiry cannot be stored.
func (g *Gateway) CreateKeyExpiring(ctx context.Context, name string, grants []string, ttl time.Duration) (string, Key, error) {
	plain, key, err := g.CreateKey(ctx, name, grants)
	if err != nil || ttl <= 0 {
		return plain, key, err
	}
	at := g.now().Add(ttl)
	if err := g.store.SetKeyExpiry(name, at); err != nil {
		if rerr := g.store.RevokeKey(name); rerr != nil {
			// The key now works without an expiry: an operator must
			// revoke it by hand.
			slog.Default().ErrorContext(ctx, "a key whose expiry could not be stored could not be revoked either; revoke it by hand", "kind", "key", "name", name, "install", g.installID, "err", rerr.Error())
			return "", Key{}, fmt.Errorf("the key's expiry could not be stored, and the key could not be revoked either; revoke the key %s by hand", name)
		}
		return "", Key{}, fmt.Errorf("the key's expiry could not be stored, so the key was revoked")
	}
	key.ExpiresAt = at
	return plain, key, nil
}

// Authenticate resolves a bearer value to its key and records the use. A
// key past its expiry is refused as revoked. A bearer that is no key but a
// console-issued access token resolves to the token's principal, a key
// with no store row (tokens.go).
func (g *Gateway) Authenticate(ctx context.Context, bearer string) (Key, error) {
	bearer = strings.TrimSpace(bearer)
	if bearer == "" {
		return Key{}, ErrUnauthenticated
	}
	key, err := g.store.KeyByHash(HashKey(bearer))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if looksLikeJWT(bearer) {
				// A console-issued access token (tokens.go).
				return g.authenticateToken(ctx, bearer)
			}
			return Key{}, ErrUnauthenticated
		}
		return Key{}, err
	}
	if key.Revoked || (!key.ExpiresAt.IsZero() && !g.now().Before(key.ExpiresAt)) {
		return key, ErrRevoked
	}
	if err := g.store.TouchKey(key.ID); err != nil {
		// Only the key's last-used time is behind; the call goes on.
		slog.Default().WarnContext(ctx, "a key's last use could not be recorded", "kind", "key", "err", err.Error())
	}
	return key, nil
}

// ListKeys returns every key, without plain values.
func (g *Gateway) ListKeys(ctx context.Context) ([]Key, error) { return g.store.ListKeys() }

// RevokeKey revokes a key by name.
func (g *Gateway) RevokeKey(ctx context.Context, name string) error {
	if name == AgentKeyName {
		return refuse(http.StatusBadRequest, "%s is the box's agent key; it is replaced by running hatchyard up --rotate-agent-key on the box, not revoked here", AgentKeyName)
	}
	if err := g.store.RevokeKey(name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("no key named %q", name)
		}
		return err
	}
	return nil
}

// Allowed reports whether the key may call the tool: some grant's scope lists it.
func (g *Gateway) Allowed(key Key, tool string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.allowed(key, tool)
}

func (g *Gateway) allowed(key Key, tool string) bool {
	if tool == InstalledTool {
		return true
	}
	// hatchyard.where shows only what the key's grants already see, so
	// any grant lets it ask (where.go).
	if tool == WhereTool && g.hasAnyGrant(key) {
		return true
	}
	// A few tools serve another bundle's tool too (alsoAllowedWith): the
	// upload sessions are templates.install's as well as sites.upload's,
	// so a key that may call templates.install may call them.
	if other, ok := alsoAllowedWith[tool]; ok {
		if _, has := g.tools[tool]; has && g.allowed(key, other) {
			return true
		}
	}
	for _, gr := range key.Grants {
		bundle, scope, err := ParseGrant(gr)
		if err != nil || bundle == "" {
			continue
		}
		b, ok := g.bundles[bundle]
		if !ok {
			continue
		}
		for _, t := range b.Scopes[scope] {
			if t == tool {
				return true
			}
		}
	}
	return false
}

// VisibleTools lists the tools the key may call, sorted by name.
func (g *Gateway) VisibleTools(key Key) []Tool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var out []Tool
	for name, t := range g.tools {
		if g.allowed(key, name) {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// KeyChangePatch changes how a key's changes are decided (PATCH
// /api/keys/{name}); a field left out stays as it is.
type KeyChangePatch struct {
	// Owner is the console account that made the key; "" for none.
	Owner *string `json:"owner"`
	// ChangeMode is model.ChangeModeAdmin or model.ChangeModeRequest.
	ChangeMode *string `json:"change_mode"`
	// ChangeApps are the apps an admin-mode key has free rein on; empty
	// for all.
	ChangeApps *[]string `json:"change_apps"`
	// ChangeApproverSet is model.ChangeApproversAny or
	// model.ChangeApproversAdmins.
	ChangeApproverSet *string `json:"change_approver_set"`
	// MayApprove lets an admin's key approve others' changes.
	MayApprove *bool `json:"may_approve"`
}

// SetKeyChange changes how an active key's changes are decided.
func (g *Gateway) SetKeyChange(ctx context.Context, name string, p KeyChangePatch) (Key, error) {
	if name == AgentKeyName {
		return Key{}, refuse(http.StatusBadRequest, "%s is the box's agent key; it asks for no changes", AgentKeyName)
	}
	k, err := g.store.ActiveKey(name)
	if errors.Is(err, store.ErrNotFound) {
		return Key{}, refuse(http.StatusNotFound, "there is no active key named %.80q", name)
	}
	if err != nil {
		return Key{}, asServerError("the key could not be read", err)
	}
	c := store.KeyChange{Owner: k.Owner, Mode: k.ChangeMode, Apps: k.ChangeApps, ApproverSet: k.ChangeApproverSet, MayApprove: k.MayApprove}
	if p.Owner != nil {
		if *p.Owner != "" && !memberSubRe.MatchString(*p.Owner) {
			return Key{}, refuse(http.StatusBadRequest, "owner must be a console account id, or empty for none")
		}
		c.Owner = *p.Owner
	}
	if p.ChangeMode != nil {
		if *p.ChangeMode != model.ChangeModeAdmin && *p.ChangeMode != model.ChangeModeRequest {
			return Key{}, refuse(http.StatusBadRequest, "change_mode must be %s or %s", model.ChangeModeAdmin, model.ChangeModeRequest)
		}
		c.Mode = *p.ChangeMode
	}
	if p.ChangeApps != nil {
		apps := *p.ChangeApps
		if len(apps) > model.MaxChangeApps {
			return Key{}, refuse(http.StatusBadRequest, "change_apps may list at most %d apps", model.MaxChangeApps)
		}
		for i, a := range apps {
			if CheckAppName(a) != nil || slices.Contains(apps[:i], a) {
				return Key{}, refuse(http.StatusBadRequest, "change_apps must be different app names")
			}
		}
		c.Apps = apps
	}
	if p.ChangeApproverSet != nil {
		if *p.ChangeApproverSet != model.ChangeApproversAny && *p.ChangeApproverSet != model.ChangeApproversAdmins {
			return Key{}, refuse(http.StatusBadRequest, "change_approver_set must be %s or %s", model.ChangeApproversAny, model.ChangeApproversAdmins)
		}
		c.ApproverSet = *p.ChangeApproverSet
	}
	if p.MayApprove != nil {
		c.MayApprove = *p.MayApprove
	}
	out, err := g.store.SetKeyChange(name, c)
	if errors.Is(err, store.ErrNotFound) {
		return Key{}, refuse(http.StatusNotFound, "there is no active key named %.80q", name)
	}
	if err != nil {
		return Key{}, asServerError("the key could not be changed", err)
	}
	return out, nil
}
