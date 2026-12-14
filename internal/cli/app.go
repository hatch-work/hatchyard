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
	Register(Command{Name: "app", Summary: "Install, list, upgrade and remove recipe apps (app install uptime-kuma --name status)", Run: runApp})
}

// appAPI is what hatchyard app needs from the gateway.
type appAPI interface {
	CreateApp(ctx context.Context, in gateway.AppInput) (gateway.App, error)
	ListApps(ctx context.Context) ([]gateway.App, error)
	QueueInstall(ctx context.Context, in gateway.InstallInput) (gateway.InstallRequest, error)
	UpgradeApp(ctx context.Context, id string, in gateway.AppUpgradeInput) (gateway.AppUpgrade, error)
	ListInstalls(ctx context.Context, limit int) ([]gateway.InstallRequest, error)
}

// newAppAPI makes the gateway client; tests replace it.
var newAppAPI = func(url, key string) appAPI { return client.New(url, key, client.AsOperator()) }

const appTimeout = 60 * time.Second

func runApp(args []string, io IO) int {
	if len(args) == 0 {
		return fail2(io, "app needs a subcommand: install, list, upgrade or remove")
	}
	switch args[0] {
	case "install":
		return appInstall(args[1:], io)
	case "list":
		return appList(args[1:], io)
	case "upgrade":
		return appUpgrade(args[1:], io)
	case "remove":
		return appRemove(args[1:], io)
	}
	return fail2(io, fmt.Sprintf("%q is not an app subcommand; use install, list, upgrade or remove", args[0]))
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
	useKept := fs.Bool("use-kept-data", false, "install a removed app of this name again over the data it kept (hatchyard app list shows it as removed, data kept), with the settings it had")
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
	if *useKept && (len(set) > 0 || flagGiven(fs, "size")) {
		return fail2(io, "--use-kept-data installs the app with the settings and size it had; leave out --set and --size")
	}
	api, err := openAppAPI(f.dir)
	if err != nil {
		return fail(io, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), appTimeout)
	defer cancel()
	if *useKept {
		return appInstallKept(ctx, io, api, pos[0], *name)
	}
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

// appInstallKept installs the removed app called name again over the data
// it kept: the same app record, so the same volumes, settings and size.
func appInstallKept(ctx context.Context, io IO, api appAPI, recipe, name string) int {
	apps, err := api.ListApps(ctx)
	if err != nil {
		return fail(io, err)
	}
	var a *gateway.App
	for i := range apps {
		if apps[i].Name == name {
			a = &apps[i]
		}
	}
	switch {
	case a == nil:
		return fail(io, fmt.Errorf("there is no app named %s, so there is no kept data to install it over. Install it new without --use-kept-data; see the apps with: hatchyard app list", name))
	case a.State != "removed":
		return fail(io, fmt.Errorf("%s is %s, not removed, so there is no kept data to install it over. See it with: hatchyard app list", name, a.State))
	case !a.DataKept:
		return fail(io, fmt.Errorf("%s was removed with its data, so there is no kept data to install it over", name))
	case a.Template != "":
		return fail(io, fmt.Errorf("%s was installed from the template %s, which only the console can install again", name, a.Template))
	case a.Recipe != recipe:
		return fail(io, fmt.Errorf("%s was a %s app, so its kept data is %s's. Install it again with: hatchyard app install %s --name %s --use-kept-data", name, a.Recipe, a.Recipe, a.Recipe, name))
	}
	req, err := api.QueueInstall(ctx, gateway.InstallInput{Kind: "recipe", Action: "add", App: a.ID, RequestedBy: "cli"})
	if err != nil {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stdout, "Queued the install of %s (%s %s, %s) over its kept data as request %s.\nThe agent on the box runs it; see where it stands with: hatchyard app list\n", a.Name, a.Recipe, a.RecipeVersion, a.Size, req.ID)
	return 0
}

// appState is an app's state for app list: a removed app says whether
// its data is kept (it holds its name until it is removed again with
// --purge) or not.
func appState(a gateway.App) string {
	if a.State != "removed" {
		return a.State
	}
	if a.DataKept {
		return "removed, data kept"
	}
	return "removed, no data kept"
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
		recipe := fmt.Sprintf("%s %s r%d", a.Recipe, a.RecipeVersion, a.RecipeRevision)
		if a.Template != "" {
			recipe = "template " + a.Template
		}
		if a.UpgradeTo != nil {
			recipe += fmt.Sprintf(" (upgrading to %s r%d)", a.UpgradeTo.Version, a.UpgradeTo.Revision)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", a.Name, recipe, a.Size, appState(a), addr)
	}
	w.Flush()
	for _, a := range apps {
		if a.Withdrawn != nil {
			fmt.Fprintln(io.Stdout)
			fmt.Fprintln(io.Stdout, withdrawnWarning(a))
		}
		if a.NotInCatalog {
			fmt.Fprintln(io.Stdout)
			fmt.Fprintf(io.Stdout, "Note: %s (%s): %s Remove it with: hatchyard app remove %s\n", a.Name, a.Recipe, gateway.NotInCatalogNote, a.Name)
		}
	}
	return 0
}

// withdrawnWarning tells the person that app a runs a withdrawn revision:
// why, what to do, and the upgrade to take.
func withdrawnWarning(a gateway.App) string {
	w := a.Withdrawn
	s := fmt.Sprintf("WARNING: %s runs %s version %s revision %d, which was withdrawn on %s. Why: %s\nWhat to do: %s",
		a.Name, a.Recipe, w.Version, w.Revision, w.Date, sentenceEnd(w.Reason), sentenceEnd(w.Action))
	if a.UpgradeTo != nil {
		return s + fmt.Sprintf("\nThe upgrade to version %s revision %d is under way; see it with: hatchyard app list", a.UpgradeTo.Version, a.UpgradeTo.Revision)
	}
	return s + fmt.Sprintf("\nUpgrade it to version %s revision %d with: hatchyard app upgrade %s", w.UpgradeTo.Version, w.UpgradeTo.Revision, a.Name)
}

// sentenceEnd is s trimmed, ending with a full stop.
func sentenceEnd(s string) string {
	s = strings.TrimSpace(s)
	if s != "" && !strings.ContainsAny(s[len(s)-1:], ".!?") {
		s += "."
	}
	return s
}

// appWaitPoll is how often app upgrade --wait asks how the request stands.
var appWaitPoll = 2 * time.Second

// appUpgrade upgrades an app to the newer revision of its recipe that the
// gateway carries (Gateway.UpgradeApp).
func appUpgrade(args []string, io IO) int {
	fs := newFlagSet("app upgrade", io)
	var f installFlags
	f.bind(fs)
	to := fs.String("to", "", "the version you expect to upgrade to; the upgrade is refused if the gateway carries another")
	wait := fs.Duration("wait", 0, "wait up to this long for the agent to finish (for example 15m), and say how it went")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "app upgrade needs the name of one app, for example: hatchyard app upgrade status")
	}
	if *wait < 0 {
		return fail2(io, "--wait must be a positive time, such as 15m")
	}
	api, err := openAppAPI(f.dir)
	if err != nil {
		return fail(io, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), appTimeout)
	defer cancel()
	found, err := findApp(ctx, api, pos[0])
	if err != nil {
		return fail(io, err)
	}
	u, err := api.UpgradeApp(ctx, found.ID, gateway.AppUpgradeInput{To: *to, RequestedBy: "cli"})
	if err != nil {
		return fail(io, err)
	}
	w := io.Stdout
	fmt.Fprintf(w, "Queued the upgrade of %s (%s) from version %s revision %d to version %s revision %d as request %s.\n",
		u.App.Name, u.App.Recipe, u.From.Version, u.From.Revision, u.To.Version, u.To.Revision, u.Request.ID)
	if u.Strategy == "bluegreen" {
		fmt.Fprintln(w, "How it rolls out: blue/green. The running version keeps serving until the new one is ready.")
	} else {
		fmt.Fprintln(w, "How it rolls out: the app stops, then starts on the new version, so it is down for a short while.")
	}
	if u.BackupRequired {
		fmt.Fprintf(w, "Backup first: the agent backs up %s, with the apps it requires, before it changes anything. If that backup fails, the upgrade stops and nothing changes.\n", u.App.Name)
	} else {
		fmt.Fprintf(w, "Backup first: if backups are set up, the agent backs up %s, with the apps it requires, before it changes anything. If that backup fails, the upgrade still goes on, since the data stays on the box.\n", u.App.Name)
	}
	if u.Notes != "" {
		fmt.Fprintf(w, "Upgrade notes: %s\n", strings.TrimSpace(u.Notes))
	}
	if wd := found.Withdrawn; wd != nil {
		fmt.Fprintf(w, "This moves %s off version %s revision %d, which was withdrawn: %s The upgrade alone may not be enough. What to do: %s\n",
			u.App.Name, wd.Version, wd.Revision, sentenceEnd(wd.Reason), sentenceEnd(wd.Action))
	}
	fmt.Fprintf(w, "%s stays recorded on version %s revision %d until the agent reports the upgrade done, and stays there if it fails.\n", u.App.Name, u.From.Version, u.From.Revision)
	if *wait == 0 {
		fmt.Fprintln(w, "See where it stands with: hatchyard app list")
		return 0
	}
	return waitAppUpgrade(io, api, u, *wait)
}

// waitAppUpgrade waits for the upgrade's request to end and says how it
// went, with what the agent wrote (the backups it took, for one).
func waitAppUpgrade(io IO, api appAPI, u gateway.AppUpgrade, wait time.Duration) int {
	fmt.Fprintf(io.Stdout, "Waiting up to %s for the agent…\n", wait)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		reqs, err := api.ListInstalls(ctx, 100)
		if err != nil && ctx.Err() == nil {
			return fail(io, err)
		}
		for _, r := range reqs {
			if r.ID != u.Request.ID {
				continue
			}
			said := strings.TrimSpace(r.Message)
			switch r.State {
			case "done":
				fmt.Fprintf(io.Stdout, "The upgrade is done: %s runs version %s revision %d.\n", u.App.Name, u.To.Version, u.To.Revision)
				if said != "" {
					fmt.Fprintf(io.Stdout, "What the agent wrote:\n%s\n", said)
				}
				return 0
			case "failed":
				return fail(io, fmt.Errorf("the upgrade failed, so %s stays recorded on version %s revision %d. What the agent wrote:\n%s", u.App.Name, u.From.Version, u.From.Revision, said))
			}
		}
		t := time.NewTimer(appWaitPoll)
		select {
		case <-ctx.Done():
			t.Stop()
			return fail(io, fmt.Errorf("the upgrade did not finish within %s; it goes on without you. See where it stands with: hatchyard app list", wait))
		case <-t.C:
		}
	}
}

// findApp finds the app called name.
func findApp(ctx context.Context, api appAPI, name string) (gateway.App, error) {
	apps, err := api.ListApps(ctx)
	if err != nil {
		return gateway.App{}, err
	}
	for _, a := range apps {
		if a.Name == name {
			return a, nil
		}
	}
	return gateway.App{}, errors.New("there is no app named " + name + "; see the apps with: hatchyard app list")
}

func appRemove(args []string, io IO) int {
	fs := newFlagSet("app remove", io)
	var f installFlags
	f.bind(fs)
	purge := fs.Bool("purge", false, "delete the app's data at once; without it the data is kept until the app is removed again with --purge")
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
	kept := "its data is kept until you remove it again with --purge"
	if *purge {
		kept = "its data is deleted too"
	}
	fmt.Fprintf(io.Stdout, "Queued the removal of %s as request %s; %s.\n", found.Name, req.ID, kept)
	return 0
}
