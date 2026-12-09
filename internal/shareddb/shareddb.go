// Package shareddb is the server's shared database instances (lean
// servers): one PostgreSQL, and one MySQL when an app needs it, in the
// namespace hatchyard-data. An app that requires the plain postgres or
// mysql recipe gets a database and a login of its own there instead of an
// instance of its own, unless its requires entry says dedicated: true.
//
// This package holds the rules every side uses: which requirement is
// shared (Decide), the names of an app's database and login, the SQL that
// makes, locks and drops them, and the commands that run it, dump one
// database and restore it. Nothing here talks to the cluster; the engine
// runs the commands (internal/engine), and the backup plan uses the dump
// commands (internal/backup).
//
// Every name that goes into SQL is made here from the app's id, and every
// password is made by Hatchyard; both are checked against a strict
// pattern before they are put into a statement, so nothing a person types
// ever reaches the SQL.
package shareddb

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Namespace is where the shared instances run: one per server, made the
// first time an app needs a shared database, and never removed by
// Hatchyard while it holds a database.
const Namespace = "hatchyard-data"

// Instance is one shared database engine.
type Instance struct {
	// Name is the instance's name: its app name in Namespace, so its
	// Service is <Name>.hatchyard-data.svc, and the value of the
	// dependency's "instance" in the gateway's App JSON.
	Name string
	// Recipe is the recipe it runs, the one apps require.
	Recipe string
	// Major is the major version it is pinned to. The shared instance
	// never moves to another major version on its own: that needs a dump
	// and a restore of every database on it.
	Major string
	// Title is its name in plain words.
	Title string
	// Port is the port apps connect to.
	Port int
	// Size is the recipe size it runs at.
	Size string
	// Superuser is the instance's own administrator, used only from
	// inside its pod.
	Superuser string
	// DumpName is the dump's file name in a snapshot, the same as a
	// dedicated instance's, so a dump fits either.
	DumpName string
}

// The shared instances.
var (
	Postgres = Instance{Name: "postgres", Recipe: "postgres", Major: "17", Title: "PostgreSQL", Port: 5432, Size: "medium",
		Superuser: "postgres", DumpName: "postgres.dump"}
	MySQL = Instance{Name: "mysql", Recipe: "mysql", Major: "8.4", Title: "MySQL", Port: 3306, Size: "medium",
		Superuser: "root", DumpName: "mysql.sql"}
)

// Instances lists the shared instances.
var Instances = []Instance{Postgres, MySQL}

// ByName is the instance called name.
func ByName(name string) (Instance, bool) {
	for _, in := range Instances {
		if in.Name == name {
			return in, true
		}
	}
	return Instance{}, false
}

// ByRecipe is the instance that runs recipe.
func ByRecipe(recipe string) (Instance, bool) {
	for _, in := range Instances {
		if in.Recipe == recipe {
			return in, true
		}
	}
	return Instance{}, false
}

// Host is the instance's address inside the cluster.
func (in Instance) Host() string { return in.Name + "." + Namespace + ".svc" }

// MajorOf is the major line of a version: "17" of 17.12, "8.4" of
// 8.4.13 for MySQL, whose long-term lines are two numbers.
func (in Instance) MajorOf(version string) string {
	parts := strings.Split(version, ".")
	n := strings.Count(in.Major, ".") + 1
	if len(parts) < n {
		return version
	}
	return strings.Join(parts[:n], ".")
}

// CheckRecipe refuses to run the instance from a recipe of another major
// version than the one it is pinned to.
func (in Instance) CheckRecipe(r *recipes.Recipe) error {
	if r == nil || r.Name != in.Recipe {
		return fmt.Errorf("the shared %s needs the %s recipe", in.Title, in.Recipe)
	}
	if got := in.MajorOf(r.Version); got != in.Major {
		return fmt.Errorf("the shared %s stays on version %s, and the %s recipe built into this hatchyard is version %s; moving it needs a dump and a restore of every database on it, which Hatchyard does not do by itself", in.Title, in.Major, in.Recipe, r.Version)
	}
	return nil
}

// Choice is how one requirement of an app is met.
type Choice struct {
	// Shared says the app gets a database on Instance; otherwise it gets
	// an instance of its own.
	Shared   bool
	Instance string
	// Note says in plain words why a database requirement is not shared.
	Note string
}

// Decide says how requirement q is met, against the recipes built into
// this hatchyard. A requirement of postgres or mysql is shared unless its
// recipe says dedicated, or the shared instance's version does not meet
// its version range: then the app gets an instance of its own, as before
// lean servers, with a note that says why. The decision is made once, when
// the app is recorded, and kept with it.
func Decide(q recipes.Require, all map[string]*recipes.Recipe) Choice {
	in, ok := ByRecipe(q.Recipe)
	if !ok {
		return Choice{}
	}
	if q.Dedicated {
		return Choice{Note: fmt.Sprintf("Its recipe asks for a %s of its own.", in.Title)}
	}
	r := all[in.Recipe]
	if r == nil {
		return Choice{Note: fmt.Sprintf("This hatchyard has no %s recipe for the shared %s, so it gets one of its own.", in.Recipe, in.Title)}
	}
	if err := in.CheckRecipe(r); err != nil {
		return Choice{Note: fmt.Sprintf("The shared %s stays on version %s, so it gets one of its own.", in.Title, in.Major)}
	}
	if q.Version != "" && !recipes.Satisfies(r.Version, q.Version) {
		return Choice{Note: fmt.Sprintf("It needs %s %s, and the shared one is %s, so it gets one of its own.", in.Title, q.Version, r.Version)}
	}
	return Choice{Shared: true, Instance: in.Name}
}

// Database is one app's database on a shared instance: its name, the
// login that owns it (the same name) and that login's password.
type Database struct {
	Name     string
	Password string
}

var (
	appIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	aliasRe = regexp.MustCompile(`^[a-z][a-z0-9]{0,29}$`)
	// identRe is every database and login name: "hy" and 26 hex digits.
	// No underscore, which MySQL reads as a wildcard in a grant, no
	// capital, no quote: nothing that needs escaping in either engine.
	identRe = regexp.MustCompile(`^hy[0-9a-f]{26}$`)
	// passwordRe is a password Hatchyard made: letters and digits only
	// (recipes.NewSecrets), so it needs no escaping either.
	passwordRe = regexp.MustCompile(`^[A-Za-z0-9]{24,64}$`)
)

// PasswordLength is the length of a login's password.
const PasswordLength = 32

// DatabaseName is the name of the database (and of its login) of the
// requirement alias of the app with id appID: "hy" and the first 26 hex
// digits of a hash of both. It is made from the id, never the app's name,
// so a later app of the same name never gets an earlier one's data, and it
// fits MySQL's 32 characters for a login.
func DatabaseName(appID, alias string) (string, error) {
	if !appIDRe.MatchString(appID) {
		return "", fmt.Errorf("%q is not an app id", appID)
	}
	if !aliasRe.MatchString(alias) {
		return "", fmt.Errorf("%q is not a requirement name", alias)
	}
	sum := sha256.Sum256([]byte(appID + "/" + alias))
	return "hy" + hex.EncodeToString(sum[:])[:26], nil
}

// ValidName reports whether s is a database name DatabaseName makes.
func ValidName(s string) bool { return identRe.MatchString(s) }

// check refuses a database whose name or password is not one Hatchyard
// makes. Every statement goes through it.
func (d Database) check(withPassword bool) error {
	if !identRe.MatchString(d.Name) {
		return fmt.Errorf("%q is not a shared database name", d.Name)
	}
	if withPassword && !passwordRe.MatchString(d.Password) {
		return fmt.Errorf("the password of %s is not one Hatchyard made", d.Name)
	}
	return nil
}
