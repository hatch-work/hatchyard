package gateway

// Bootstrap outputs: what an app's first-run setup made (an admin login, an
// API token). The agent stores them with its key; they are sealed under the
// app like its credentials.
//
//   - The admin login is given once, to an operator key (the console), which
//     shows it to the person who installed the app and saves it in their
//     vault. After that no route gives it out again but the agent's.
//   - An output the recipe's tools authenticate with (tools.openapi.auth.from:
//     output.<name>) is also kept as a secret of the app's tool bundle,
//     AppToolBundle(name), so the app's MCP tools can call it.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// AppToolBundlePrefix starts every app's tool bundle name; no bundle may be
// registered under it.
const AppToolBundlePrefix = "app-"

// AppToolBundle is the name of the tool bundle of the app called name.
func AppToolBundle(name string) string { return AppToolBundlePrefix + name }

// appRevealToken is where the hash of an app's one-time reveal token is kept.
const appRevealToken = "meta.reveal_token"

// mintRevealToken makes the app's one-time reveal token and keeps its
// SHA-256. Only the create answer carries the token itself.
func (g *Gateway) mintRevealToken(ctx context.Context, id string) (string, error) {
	if g.secrets == nil {
		return "", nil
	}
	tok := randomHex(32)
	sum := sha256.Sum256([]byte(tok))
	if err := g.secrets.Put(ctx, store.AppSecretScope(id), appRevealToken, []byte(hex.EncodeToString(sum[:]))); err != nil {
		return "", fmt.Errorf("the app's reveal token could not be stored")
	}
	return tok, nil
}

// appToolSecret is the output the app's tools authenticate with, or "".
func appToolSecret(r *recipes.Recipe) string {
	if o := r.Tools.OpenAPI; o != nil && o.Auth != nil {
		if name, ok := strings.CutPrefix(o.Auth.From, "output."); ok {
			return name
		}
	}
	return ""
}

// PutAppOutput keeps a bootstrap output the agent got from the app. name is
// "<app>.<output>": the app itself (a dependency has no bootstrap) and an
// output its recipe declares.
func (g *Gateway) PutAppOutput(ctx context.Context, keyName, id, name string, value []byte) error {
	if g.secrets == nil {
		return refuse(http.StatusServiceUnavailable, "this gateway has no secret store")
	}
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return err
	}
	r, err := g.recipe(a.Recipe)
	if err != nil {
		return err
	}
	app, out, ok := strings.Cut(name, ".")
	if !ok || app != a.Name || !r.Bootstrap.Automatic() || r.Bootstrap.Outputs[out] == "" {
		return refuse(http.StatusBadRequest, "%s is not an output of %s's bootstrap; it has %s", name, a.Name, strings.Join(r.Bootstrap.OutputNames(), ", "))
	}
	if len(value) == 0 || len(value) > maxAppValue {
		return refuse(http.StatusBadRequest, "an output must be 1 to %d bytes", maxAppValue)
	}
	names, err := g.store.SecretNames(store.AppSecretScope(id))
	if err != nil {
		return err
	}
	if len(names) >= maxAppValues && !contains(names, store.AppOutputPrefix+name) {
		return refuse(http.StatusBadRequest, "an app may hold at most %d values", maxAppValues)
	}
	if err := g.secrets.Put(ctx, store.AppSecretScope(id), store.AppOutputPrefix+name, value); err != nil {
		return fmt.Errorf("the output could not be stored")
	}
	if out == appToolSecret(r) {
		if err := g.secrets.Put(ctx, AppToolBundle(a.Name), out, value); err != nil {
			return fmt.Errorf("the output could not be kept for the app's tools")
		}
	}
	g.audit(ctx, keyName, "apps.output.put", fmt.Sprintf(`{"app":%q,"name":%q}`, id, name), StatusOK, "")
	return nil
}

// RevealAppLogin gives the app's admin login once, for the reveal token
// the app's create answer carried. A second call, a wrong token, or one
// for an app whose bootstrap made no login, is refused.
func (g *Gateway) RevealAppLogin(ctx context.Context, keyName, id, token string) (AppLogin, error) {
	if g.secrets == nil {
		return AppLogin{}, refuse(http.StatusServiceUnavailable, "this gateway has no secret store")
	}
	g.appsMu.Lock()
	defer g.appsMu.Unlock()
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return AppLogin{}, err
	}
	switch a.Login {
	case "revealed":
		g.audit(ctx, keyName, "apps.login.reveal", fmt.Sprintf(`{"app":%q}`, id), StatusRefused, "already shown")
		return AppLogin{}, refuse(http.StatusGone, "%s's admin login was already shown once; it is in the vault of the person who saw it", a.Name)
	case "ready":
	default:
		return AppLogin{}, refuse(http.StatusNotFound, "%s has no admin login to show", a.Name)
	}
	want, err := g.secrets.Get(ctx, store.AppSecretScope(id), appRevealToken)
	sum := sha256.Sum256([]byte(token))
	if err != nil || token == "" || subtle.ConstantTimeCompare(want, []byte(hex.EncodeToString(sum[:]))) != 1 {
		g.audit(ctx, keyName, "apps.login.reveal", fmt.Sprintf(`{"app":%q}`, id), StatusRefused, "wrong reveal token")
		return AppLogin{}, refuse(http.StatusForbidden, "only the console that installed %s can see its admin login", a.Name)
	}
	user, err := g.secrets.Get(ctx, store.AppSecretScope(id), store.AppOutputPrefix+a.Name+"."+recipes.OutputAdminUsername)
	if err != nil {
		return AppLogin{}, errors.New("the admin login could not be opened")
	}
	pass, err := g.secrets.Get(ctx, store.AppSecretScope(id), store.AppOutputPrefix+a.Name+"."+recipes.OutputAdminPassword)
	if err != nil {
		return AppLogin{}, errors.New("the admin login could not be opened")
	}
	// Marked first: a login that may have left is never given again.
	if err := g.secrets.Put(ctx, store.AppSecretScope(id), store.AppLoginRevealed, []byte(g.now().UTC().Format("2006-01-02T15:04:05Z"))); err != nil {
		return AppLogin{}, errors.New("the admin login could not be marked as shown, so it was not shown")
	}
	if err := g.store.DeleteSecret(store.AppSecretScope(id), appRevealToken); err != nil {
		return AppLogin{}, errors.New("the reveal token could not be dropped, so the login was not shown")
	}
	g.audit(ctx, keyName, "apps.login.reveal", fmt.Sprintf(`{"app":%q}`, id), StatusOK, "")
	return AppLogin{Username: string(user), Password: string(pass), URLs: a.URLs()}, nil
}
