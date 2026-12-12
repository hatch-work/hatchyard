package engine

// Shared databases (lean servers, internal/shareddb). A requirement the
// gateway recorded as shared is not installed into the app's namespace:
// the app gets a database and a login of its own on the server's shared
// instance, which is made the first time an app needs it. The app's
// recipe reads the same values (${dep.<as>.url} and the rest) either way.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// sharedUse is one database of the app on a shared instance.
type sharedUse struct {
	in shareddb.Instance
	db shareddb.Database
	// as is the requirement's name; consumer is the app whose pods
	// connect (the app itself).
	as, consumer string
}

// sharedInstance is the shared instance the gateway recorded for the
// app's requirement as, if it is shared.
func sharedInstance(app gateway.App, as string) (shareddb.Instance, bool, error) {
	for _, d := range app.Dependencies {
		if d.As != as || !d.Shared {
			continue
		}
		in, ok := shareddb.ByName(d.Instance)
		if !ok {
			return in, false, fmt.Errorf("app %s's %s is recorded on a shared instance %q that this hatchyard does not know", app.Name, as, d.Instance)
		}
		return in, true, nil
	}
	return shareddb.Instance{}, false, nil
}

// sharedDatabase plans the app's database for requirement q on instance
// in: its name, its login's password (made once and kept in the gateway
// like a dedicated instance's), and the values the app's recipe reads.
func (e *Engine) sharedDatabase(ctx context.Context, r *run, all map[string]*recipes.Recipe, app gateway.App, secrets gateway.AppSecrets,
	name string, q recipes.Require, in shareddb.Instance) (map[string]recipes.Export, error) {
	if q.Recipe != in.Recipe {
		return nil, fmt.Errorf("%s's %s is recorded on the shared %s, but the recipe now requires %s", app.Name, q.As, in.Title, q.Recipe)
	}
	rec := all[in.Recipe]
	if err := in.CheckRecipe(rec); err != nil {
		return nil, err
	}
	dbName, err := shareddb.DatabaseName(app.ID, q.As)
	if err != nil {
		return nil, err
	}
	// The same name a dedicated instance's password has: <app>-d-<as>.password.
	key := recipes.DependencyApp(name, q.As) + ".password"
	pw := secrets.Generated[key]
	if pw == "" {
		made, err := recipes.NewSecrets(&recipes.Recipe{Secrets: []recipes.SecretSpec{{Name: "password", Length: shareddb.PasswordLength}}}, nil)
		if err != nil {
			return nil, err
		}
		pw = made["password"]
		r.remember(pw)
		if err := e.Gateway.PutAppGenerated(ctx, app.ID, key, []byte(pw)); err != nil {
			return nil, fmt.Errorf("could not keep %s's database password in the gateway: %w", name, err)
		}
	}
	r.remember(pw)
	db := shareddb.Database{Name: dbName, Password: pw}
	exports, err := in.Exports(rec, db, e.Domain)
	if err != nil {
		return nil, err
	}
	for _, x := range exports {
		if x.Secret {
			r.remember(x.Value)
		}
	}
	r.shared = append(r.shared, sharedUse{in: in, db: db, as: q.As, consumer: name})
	return exports, nil
}

// sharedPeers are the shared instances the consumer's pods may reach.
func sharedPeers(uses []sharedUse, consumer string) []string {
	var out []string
	for _, u := range uses {
		if u.consumer == consumer && !contains(out, u.in.Name) {
			out = append(out, u.in.Name)
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// provisionShared makes sure each shared instance the app uses runs, then
// makes the app's database and login on it (or puts them right), and opens
// the instance's port to the app's pods only.
func (e *Engine) provisionShared(ctx context.Context, r *run, app gateway.App, all map[string]*recipes.Recipe, ips []string) error {
	if len(r.shared) == 0 {
		return nil
	}
	ready := map[string]bool{}
	for _, u := range r.shared {
		if !ready[u.in.Name] {
			if err := e.ensureInstance(ctx, r, u.in, all[u.in.Recipe], ips); err != nil {
				return err
			}
			ready[u.in.Name] = true
		}
		sql, err := u.in.ProvisionSQL(u.db)
		if err != nil {
			return err
		}
		r.logf("Making %s's database on the shared %s…", app.Name, u.in.Title)
		if err := e.Cluster.ExecShared(ctx, u.in.Name, u.in.ExecCommand(), strings.NewReader(sql)); err != nil {
			return fmt.Errorf("could not make %s's database on the shared %s: %w", app.Name, u.in.Title, err)
		}
		access, err := generate.SharedAccess(u.in.Name, app.ID, u.consumer)
		if err != nil {
			return err
		}
		manifests, err := generate.YAML([]generate.Object{access})
		if err != nil {
			return err
		}
		if err := e.Cluster.Apply(ctx, shareddb.Namespace, manifests); err != nil {
			return fmt.Errorf("could not open the shared %s to %s: %w", u.in.Title, app.Name, err)
		}
	}
	return nil
}

// ensureInstance makes the shared instance, or applies it again (the same
// objects change nothing), and waits until it is ready.
func (e *Engine) ensureInstance(ctx context.Context, r *run, in shareddb.Instance, rec *recipes.Recipe, ips []string) error {
	if err := e.Cluster.EnsureDataNamespace(ctx); err != nil {
		return err
	}
	admin, err := e.Cluster.SharedAdmin(ctx, in.Name)
	if err != nil {
		return err
	}
	r.remember(admin.Password, admin.Key)
	res, err := in.Resolve(rec, admin, e.Domain)
	if err != nil {
		return err
	}
	objs, err := generate.Generate(res, generate.App{Dependency: true, IngressClass: e.IngressClass, Wildcard: e.Wildcard, NodeIPs: ips})
	if err != nil {
		return fmt.Errorf("could not build the shared %s's objects: %w", in.Title, err)
	}
	manifests, err := generate.YAML(objs)
	if err != nil {
		return err
	}
	r.logf("Applying the shared %s (%s %s)…", in.Title, rec.Name, rec.Version)
	if err := e.Cluster.Apply(ctx, shareddb.Namespace, manifests); err != nil {
		return err
	}
	return e.wait(ctx, r, shareddb.Namespace, &node{recipe: rec, resolved: res, objects: objs})
}

// removeShared locks (plain remove) or drops (purge) the app's databases on
// the shared instances and takes away its way to them. kept says a
// database was kept.
func (e *Engine) removeShared(ctx context.Context, r *run, app gateway.App, purge bool) (kept bool, err error) {
	for _, d := range app.Dependencies {
		if !d.Shared {
			continue
		}
		in, ok := shareddb.ByName(d.Instance)
		if !ok {
			return kept, fmt.Errorf("app %s's %s is recorded on a shared instance %q that this hatchyard does not know", app.Name, d.As, d.Instance)
		}
		name, err := shareddb.DatabaseName(app.ID, d.As)
		if err != nil {
			return kept, err
		}
		db := shareddb.Database{Name: name}
		sql, err := in.LockSQL(db)
		if purge {
			sql, err = in.DropSQL(db)
		}
		if err != nil {
			return kept, err
		}
		err = e.sharedExec(ctx, in, sql)
		switch {
		case errors.Is(err, cluster.ErrNoSharedInstance):
			// Never made: there is no database to keep or delete.
		case err != nil && purge:
			return kept, fmt.Errorf("%s's database on the shared %s could not be deleted: %w. Choose delete data again", app.Name, in.Title, err)
		case err != nil:
			// The data stays either way; only its login stays open.
			r.logf("Could not lock %s's login on the shared %s (%v); its database is kept.", app.Name, in.Title, r.scrub(err.Error()))
			kept = true
		case purge:
			r.logf("Deleted %s's database on the shared %s.", app.Name, in.Title)
		default:
			r.logf("Kept %s's database on the shared %s, with its login locked, until you delete its data.", app.Name, in.Title)
			kept = true
		}
	}
	// On Docker the app's way to an instance was its network, which went
	// with the app.
	if e.Docker == nil {
		if err := e.Cluster.RemoveSharedAccess(ctx, app.ID); err != nil {
			return kept, err
		}
	}
	return kept, nil
}
