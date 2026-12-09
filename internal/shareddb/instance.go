package shareddb

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Admin is what the instance keeps of its own, made once on the server
// and kept in a Secret in Namespace: the administrator's password, and
// the key of its pods' config hash (recipes.Inputs.InstallID).
type Admin struct {
	Password string
	Key      string
}

// Resolve is the instance itself, ready for the generator: its recipe at
// the instance's size, in Namespace, signed in to by its administrator
// only from inside its pod. r must be the instance's recipe, of its
// pinned major version.
func (in Instance) Resolve(r *recipes.Recipe, admin Admin, domain string) (*recipes.Resolved, error) {
	if err := in.CheckRecipe(r); err != nil {
		return nil, err
	}
	if !passwordRe.MatchString(admin.Password) || admin.Key == "" {
		return nil, fmt.Errorf("the shared %s has no administrator password of its own yet", in.Title)
	}
	cfg := map[string]string{}
	if in.Name == Postgres.Name {
		cfg["user"], cfg["database"] = in.Superuser, "postgres"
	}
	res, err := recipes.Resolve(r, recipes.Inputs{
		App: in.Name, InstallID: admin.Key, Namespace: Namespace, Domain: domain, Size: in.Size,
		Config: cfg, Secrets: map[string]string{"password": admin.Password},
	})
	if err != nil {
		return nil, fmt.Errorf("the shared %s: %w", in.Title, err)
	}
	switch in.Name {
	case Postgres.Name:
		// More apps share it than use one of their own, each with a pool
		// of connections.
		res.Args = []string{"-c", "max_connections=" + strconv.Itoa(MaxConnections)}
	case MySQL.Name:
		// No app login of the recipe's own: each app gets one from
		// ProvisionSQL. root has a password Hatchyard keeps, and may sign
		// in only from inside the pod.
		res.Env = slices.DeleteFunc(res.Env, func(e recipes.EnvVar) bool {
			switch e.Name {
			case "MYSQL_USER", "MYSQL_PASSWORD", "MYSQL_DATABASE", "MYSQL_RANDOM_ROOT_PASSWORD", "MYSQL_ROOT_PASSWORD", "MYSQL_ROOT_HOST":
				return true
			}
			return false
		})
		res.Env = append(res.Env,
			recipes.EnvVar{Name: "MYSQL_ROOT_HOST", Value: "127.0.0.1"},
			recipes.EnvVar{Name: "MYSQL_ROOT_PASSWORD", Value: admin.Password, Secret: true})
		slices.SortFunc(res.Env, func(a, b recipes.EnvVar) int {
			switch {
			case a.Name < b.Name:
				return -1
			case a.Name > b.Name:
				return 1
			}
			return 0
		})
	}
	return res, nil
}

// Exports are the values an app's recipe reads from its requirement
// (${dep.<as>.host}, port, user, password, database, url), for database d
// on the instance: the same names a dedicated instance exports, made by
// the instance's own recipe, so an app's recipe does not change.
func (in Instance) Exports(r *recipes.Recipe, d Database, domain string) (map[string]recipes.Export, error) {
	if err := in.CheckRecipe(r); err != nil {
		return nil, err
	}
	if err := d.check(true); err != nil {
		return nil, err
	}
	res, err := recipes.Resolve(r, recipes.Inputs{
		App: in.Name, InstallID: "exports", Namespace: Namespace, Domain: domain, Size: in.Size,
		Config: map[string]string{"user": d.Name, "database": d.Name}, Secrets: map[string]string{"password": d.Password},
	})
	if err != nil {
		return nil, fmt.Errorf("the shared %s: %w", in.Title, err)
	}
	if res.Exports["host"].Value != in.Host() || res.Exports["port"].Value != strconv.Itoa(in.Port) {
		return nil, fmt.Errorf("the %s recipe exports another address than the shared %s's", in.Recipe, in.Title)
	}
	return res.Exports, nil
}
