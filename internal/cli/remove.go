package cli

import (
	"bufio"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/config"
)

func init() {
	Register(Command{Name: "remove", Summary: "Uninstall a tool, keeping its data unless --purge: remove gitea", Run: runRemove})
}

func runRemove(args []string, io IO) int {
	fs := newFlagSet("remove", io)
	var f installFlags
	f.bind(fs)
	purge := fs.Bool("purge", false, "also delete the tool's data and secrets")
	yes := fs.Bool("yes", false, "with --purge, do not ask for confirmation")
	noBackup := fs.Bool("no-backup", false, "with --purge, delete without taking a backup first, even when backups cannot be checked")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "remove needs the name of one tool, for example: hatchyard remove gitea")
	}
	return exitCode(io, removeBundle(installContext, io, f.dir, pos[0], *purge, *yes, *noBackup))
}

// removeBundle uninstalls one bundle, keeping its data unless purge, and
// drops its record. With purge and not yes it asks the person to type the
// name. hatchyard remove and the agent (always yes) both run it.
func removeBundle(start ctxFunc, io IO, dir, name string, purge, yes, noBackup bool) error {
	env, err := openInstall(dir)
	if err != nil {
		return err
	}
	if _, ok := env.cfg.Bundles[name]; !ok {
		// --purge also cleans up after a plain remove, which dropped the
		// record but kept the data; it needs only a bundle hatchyard knows.
		if !purge {
			return fmt.Errorf("%s is not installed. See what is installed with: hatchyard status", name)
		}
		if _, _, err := env.catalog.Get(name); err != nil {
			return err
		}
	}
	// Check dependents before asking anything; the installer checks again.
	for _, o := range env.installed() {
		if m, _, err := env.catalog.Get(o); err == nil && o != name && slices.Contains(m.Requires, name) {
			return fmt.Errorf("%s uses %s. Remove %s first.", o, name, o)
		}
	}
	if purge && !yes {
		if !installDeps.isTerminal() {
			return usageError(fmt.Sprintf("--purge needs --yes when not run in a terminal. To delete %s and all its data, run: hatchyard remove %s --purge --yes", name, name))
		}
		fmt.Fprintf(io.Stdout, "This deletes %s and all its data. Type the name to confirm: ", name)
		answer, _ := bufio.NewReader(installDeps.stdin()).ReadString('\n')
		if strings.TrimSpace(answer) != name {
			return errors.New("The name did not match, so nothing was deleted.")
		}
	}

	// The saved install is read again under the installer lock, so a record
	// another command saved meanwhile is not written over.
	unlock, err := env.hold()
	if err != nil {
		return err
	}
	defer unlock()
	if err := env.reload(); err != nil {
		return err
	}
	if _, ok := env.cfg.Bundles[name]; !ok && !purge {
		return fmt.Errorf("%s is not installed. See what is installed with: hatchyard status", name)
	}
	for _, o := range env.installed() {
		if m, _, err := env.catalog.Get(o); err == nil && o != name && slices.Contains(m.Requires, name) {
			return fmt.Errorf("%s uses %s. Remove %s first.", o, name, o)
		}
	}
	// A purge backs the tool up first, once it is sure to go ahead.
	if purge && noBackup {
		fmt.Fprintf(io.Stdout, "No backup of %s is taken first (--no-backup): once it is deleted, its data is gone for good unless an older backup holds it.\n", name)
	} else if purge {
		ctx, stop := start()
		err := snapshotTool(ctx, dir, name, "pre-remove", true, func(s string) { fmt.Fprintln(io.Stdout, s) })
		stop()
		if err != nil {
			return err
		}
	}

	ops, err := env.installer(io, true)
	if err != nil {
		return fmt.Errorf("%s Check the kubeconfig at %s, then run again.", sentence(err), env.cfg.Kubeconfig)
	}
	ctx, stop := start()
	defer stop()
	if err := ops.Remove(ctx, name, purge, env.installed()); err != nil {
		return env.explain(err)
	}
	delete(env.cfg.Bundles, name)
	if err := config.SaveInstall(env.dir, env.cfg); err != nil {
		return fmt.Errorf("%s was removed, but %s Run the same command again to update the record.", name, sentence(err))
	}
	if purge {
		fmt.Fprintf(io.Stdout, "%s is removed, with all its data.\n", name)
	} else {
		fmt.Fprintf(io.Stdout, "%s is removed. Its data is kept; to delete it too, run: hatchyard remove %s --purge\n", name, name)
	}
	return nil
}
