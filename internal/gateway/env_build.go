package gateway

// The settings a build of an app's code is offered (internal/builds): the
// way docker build --build-arg is given them. The build queue passes only
// the plain ones its Dockerfile declares with ARG, never a secret.

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// BuildSetting is one setting of an app's built component, as a build sees
// it: a plain one with its value, a secret one by name only.
type BuildSetting struct {
	Name     string
	Secret   bool
	Value    string // plain only
	HasValue bool
}

// BuildSettings are the settings of the component of repo's app that a
// build of repo makes ("" for its only one), as the version put live has
// them, sorted by name. A repository no app uses, a component that is not
// one of the app's built parts, and a gateway that keeps no settings have
// none. A secret's value never leaves here.
func (g *Gateway) BuildSettings(ctx context.Context, repo, component string) ([]BuildSetting, error) {
	if g.secrets == nil {
		return nil, nil
	}
	a, ok := g.appForRepo(ctx, repo)
	if !ok {
		return nil, nil
	}
	t, err := g.envAppTarget(a, component)
	if err != nil {
		var qe *queueError
		if errors.As(err, &qe) {
			// Not a component with settings of its own.
			return nil, nil
		}
		return nil, err
	}
	st, err := g.store.GetEnvState(a.ID, t.component)
	if err != nil {
		return nil, fmt.Errorf("the settings of %s could not be read", a.Name)
	}
	set, _, err := g.envAt(t, st.ReleasedVersion)
	if err != nil {
		return nil, err
	}
	out := make([]BuildSetting, 0, len(set))
	for name, e := range set {
		s := BuildSetting{Name: name, Secret: e.Secret, HasValue: e.HasValue}
		if !e.Secret {
			s.Value = e.Value
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
