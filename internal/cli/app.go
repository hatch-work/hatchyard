package cli

// hatchyard app: install, list and remove recipe apps from the box, for
// operators and tests. It goes the same way as the console: an app record
// in the gateway, then a request the agent runs.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

func init() {
	Register(Command{Name: "app", Summary: "Install, list and remove recipe apps (app install uptime-kuma --name status)", Run: runApp})
}

// appAPI is what hatchyard app needs from the gateway.
type appAPI interface {
	CreateApp(ctx context.Context, in gateway.AppInput) (gateway.App, error)
	ListApps(ctx context.Context) ([]gateway.App, error)
	QueueInstall(ctx context.Context, in gateway.InstallInput) (gateway.InstallRequest, error)
}

// newAppAPI makes the gateway client; tests replace it.
var newAppAPI = func(url, key string) appAPI { return client.New(url, key) }

const appTimeout = 60 * time.Second

func runApp(args []string, io IO) int {
	if len(args) == 0 {
		return fail2(io, "app needs a subcommand: install, list or remove")
	}
	switch args[0] {
	case "install":
		return appInstall(args[1:], io)
	case "list":
		return appList(args[1:], io)
	case "remove":
		return appRemove(args[1:], io)
	}
	return fail2(io, fmt.Sprintf("%q is not an app subcommand; use install, list or remove", args[0]))
}

// openAppAPI loads the install and the operator key from dir.
func openAppAPI(dir string) (appAPI, error) {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return nil, err
	}
	key, err := operatorKey(dir)
	if err != nil {
		return nil, err
	}
	return newAppAPI(cfg.Gateway.URL, key), nil
}

func appInstall(args []string, io IO) int {
	fs := newFlagSet("app install", io)
	var f installFlags
	f.bind(fs)
	name := fs.String("name", "", "the app's name: lower-case letters, digits and dashes (default: the recipe's name)")
	size := fs.String("size", "small", "small, medium or large")
	set := setFlag{}
	fs.Var(set, "set", "a setting of the recipe, as key=value (repeatable)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "app install needs the name of one recipe, for example: hatchyard app install uptime-kuma --name status")
	}
	if *name == "" {
		*name = pos[0]
	}
	api, err := openAppAPI(f.dir)
	if err != nil {
		return fail(io, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), appTimeout)
	defer cancel()
	a, err := api.CreateApp(ctx, gateway.AppInput{Name: *name, Recipe: pos[0], Size: *size, Config: set, CreatedBy: "cli"})
	if err != nil {
		return fail(io, err)
	}
	req, err := api.QueueInstall(ctx, gateway.InstallInput{Kind: "recipe", Action: "add", App: a.ID, RequestedBy: "cli"})
	if err != nil {
		return fail(io, fmt.Errorf("app %s was recorded, but its install could not be queued: %s", a.Name, sentence(err)))
	}
	fmt.Fprintf(io.Stdout, "Queued the install of %s (%s %s, %s) as request %s.\nThe agent on the box runs it; see where it stands with: hatchyard app list\n", a.Name, a.Recipe, a.RecipeVersion, a.Size, req.ID)
	return 0
}

func appList(args []string, io IO) int {
	fs := newFlagSet("app list", io)
	var f installFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	api, err := openAppAPI(f.dir)
	if err != nil {
		return fail(io, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), appTimeout)
	defer cancel()
	apps, err := api.ListApps(ctx)
	if err != nil {
		return fail(io, err)
	}
	if len(apps) == 0 {
		fmt.Fprintln(io.Stdout, "No apps yet. Install one with: hatchyard app install uptime-kuma --name status")
		return 0
	}
	w := tabwriter.NewWriter(io.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tRECIPE\tSIZE\tSTATE\tADDRESS")
	for _, a := range apps {
		addr := strings.Join(a.URLs(), " ")
		if addr == "" {
			addr = "-"
		}
		fmt.Fprintf(w, "%s\t%s %s\t%s\t%s\t%s\n", a.Name, a.Recipe, a.RecipeVersion, a.Size, a.State, addr)
	}
	w.Flush()
	return 0
}

func appRemove(args []string, io IO) int {
	fs := newFlagSet("app remove", io)
	var f installFlags
	f.bind(fs)
	purge := fs.Bool("purge", false, "delete the app's data at once instead of keeping it 7 days")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "app remove needs the name of one app, for example: hatchyard app remove status")
	}
	api, err := openAppAPI(f.dir)
	if err != nil {
		return fail(io, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), appTimeout)
	defer cancel()
	apps, err := api.ListApps(ctx)
	if err != nil {
		return fail(io, err)
	}
	var found *gateway.App
	for i := range apps {
		if apps[i].Name == pos[0] {
			found = &apps[i]
		}
	}
	if found == nil {
		return fail(io, errors.New("there is no app named "+pos[0]+"; see the apps with: hatchyard app list"))
	}
	req, err := api.QueueInstall(ctx, gateway.InstallInput{Kind: "recipe", Action: "remove", App: found.ID, Purge: *purge, RequestedBy: "cli"})
	if err != nil {
		return fail(io, err)
	}
	kept := fmt.Sprintf("its data is kept %d days", 7)
	if *purge {
		kept = "its data is deleted too"
	}
	fmt.Fprintf(io.Stdout, "Queued the removal of %s as request %s; %s.\n", found.Name, req.ID, kept)
	return 0
}
