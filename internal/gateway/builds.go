package gateway

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/hatch-work/hatchyard/internal/registryauth"
)

// What the build queue (internal/builds) uses of the gateway, in-process.
// None of it is reachable through the API.

// buildQueueSubject is the subject of the registry tokens the build queue
// mints, so the registry's log tells them from the CI pipeline's.
const buildQueueSubject = "queue"

// BundleSecret reads one stored building-block secret, such as the gitea
// building block's tokens, for an in-process user.
func (g *Gateway) BundleSecret(ctx context.Context, bundle, name string) ([]byte, error) {
	if g.secrets == nil {
		return nil, errors.New("this gateway has no secret store")
	}
	return g.secrets.Get(ctx, bundle, name)
}

// PutBundleSecret stores one secret for an in-process user (the build
// queue's webhook key).
func (g *Gateway) PutBundleSecret(ctx context.Context, bundle, name string, value []byte) error {
	if g.secrets == nil {
		return errors.New("this gateway has no secret store")
	}
	return g.secrets.Put(ctx, bundle, name, value)
}

// MintRegistryToken makes a registry token for one repository
// (<team>/<app>), pull or pull and push, for at most registryauth.MaxTTL.
func (g *Gateway) MintRegistryToken(ctx context.Context, repository string, actions []string, ttl time.Duration) (string, error) {
	if !registryauth.ValidRepository(repository) {
		return "", errors.New("repository must be <team>/<app> in lowercase")
	}
	for _, a := range actions {
		if a != "pull" && a != "push" {
			return "", errors.New("a registry token may grant pull and push only")
		}
	}
	if len(actions) == 0 || ttl <= 0 || ttl > registryauth.MaxTTL {
		return "", errors.New("a registry token needs actions and a lifetime of at most two hours")
	}
	seed, err := g.registrySeed(ctx)
	if err != nil {
		return "", err
	}
	acts := slices.Compact(slices.Sorted(slices.Values(actions)))
	return registryauth.Issue(seed, buildQueueSubject, []registryauth.Access{{Type: "repository", Name: repository, Actions: acts}}, ttl, time.Now())
}

// HasBundle reports whether a building block of that name is registered.
func (g *Gateway) HasBundle(name string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.bundles[name]
	return ok
}

// BuildHookPattern is where Gitea delivers pushes to the build queue. It
// is outside /api: no gateway key, every request is checked against the
// repository's webhook secret instead.
const BuildHookPattern = "POST /hooks/builds/{org}/{repo}"

// SetBuildHook mounts the build queue's webhook handler at
// BuildHookPattern. Call it before Handler.
func (g *Gateway) SetBuildHook(h http.Handler) { g.buildHook = h }

// SetToolDone has f told the name of every tool call that succeeds, after
// its outcome is recorded, so the build queue can give a repository made
// through gitea.create_org_repo its push webhook at once. f must return
// quickly: the caller waits for it. Call it before Handler.
func (g *Gateway) SetToolDone(f func(tool string)) { g.toolDone = f }
