package cli

// hatchyard backup: set backups up on the box, take one now, list
// snapshots, restore, test-restore and show where they stand
// (docs/specs/2026-12-05-hatchyard-backups.md). The agent runs the same
// code every hour and for {kind: backup} requests from the console.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hatch-work/hatchyard/internal/backup"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

func init() {
	Register(Command{Name: "backup", Summary: "Back up the stack's data and put it back (backup setup --target <file>, now, list, restore, status)", Run: runBackup})
}

var _ backup.Cluster = (*cluster.Kube)(nil)

// backupGateway is what backups need from the gateway: the apps and tools
// on the stack (operator key) and the status and key handoff (agent key).
type backupGateway interface {
	ListApps(ctx context.Context) ([]gateway.App, error)
	ListBundles(ctx context.Context) ([]gateway.Bundle, error)
	ReportBackups(ctx context.Context, st gateway.BackupStatus) error
	PutBackupKey(ctx context.Context, k gateway.BackupKey) error
}

type backupClients struct{ op, agent *client.Client }

func (c backupClients) ListApps(ctx context.Context) ([]gateway.App, error) {
	return c.op.ListApps(ctx)
}
func (c backupClients) ListBundles(ctx context.Context) ([]gateway.Bundle, error) {
	return c.op.ListBundles(ctx)
}
func (c backupClients) ReportBackups(ctx context.Context, st gateway.BackupStatus) error {
	return c.agent.ReportBackups(ctx, st)
}
func (c backupClients) PutBackupKey(ctx context.Context, k gateway.BackupKey) error {
	return c.agent.PutBackupKey(ctx, k)
}

// backupEnv is one box's backups: its runner and its gateway.
type backupEnv struct {
	dir    string
	runner *backup.Runner
	gw     backupGateway
	sched  backup.Schedule
	now    func() time.Time
}

// newBackupEnv connects to the box's cluster and gateway. Tests replace it.
var newBackupEnv = func(dir string, log func(string)) (*backupEnv, error) {
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return nil, err
	}
	opKey, err := operatorKey(dir)
	if err != nil {
		return nil, err
	}
	ak := agentKey(dir)
	if ak == "" {
		return nil, fmt.Errorf("this box has no agent key (%s), which backups need to copy the gateway's database. Run hatchyard upgrade on the box to make one", filepath.Join(dir, agentKeyFile))
	}
	if cfg.Gateway.InstallID == "" {
		return nil, errors.New("this box does not know its install id yet; start the agent once (hatchyard agent) so it saves it")
	}
	kube, _, err := cluster.Connect(cfg.Kubeconfig)
	if err != nil {
		return nil, err
	}
	agentClient := client.New(cfg.Gateway.URL, ak)
	return &backupEnv{
		dir:    dir,
		runner: &backup.Runner{Cluster: kube, Gateway: agentClient, Host: cfg.Gateway.InstallID, Log: log},
		gw:     backupClients{op: client.New(cfg.Gateway.URL, opKey), agent: agentClient},
		sched:  backup.NewSchedule(cfg.Gateway.InstallID),
		now:    time.Now,
	}, nil
}

// plan lists what is backed up on this stack: the gateway, every installed
// platform tool that declares a backup, and every app on the box.
func (e *backupEnv) plan(ctx context.Context) ([]backup.Item, error) {
	items := []backup.Item{backup.GatewayItem()}
	cat, err := bundles.NewCatalog(catalogFS)
	if err != nil {
		return nil, err
	}
	installed, err := e.gw.ListBundles(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not ask the gateway which tools are installed: %w", err)
	}
	for _, b := range installed {
		m, _, err := cat.Get(b.Name)
		if err != nil {
			continue // a gateway bundle (apps, scans), not a tool
		}
		if it, ok := backup.ToolItem(m); ok {
			items = append(items, it)
		}
	}
	apps, err := e.gw.ListApps(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not ask the gateway for the stack's apps: %w", err)
	}
	all, err := recipes.LoadAll(recipeCatalogFS, recipes.BuiltinTypes)
	if err != nil {
		return nil, err
	}
	for _, a := range apps {
		if !a.Placed || a.State == "removed" {
			continue
		}
		its, err := backup.AppItems(a, all)
		if err != nil {
			return nil, err
		}
		items = append(items, its...)
	}
	return items, nil
}

// save keeps the status on the box and sends it to the gateway, for the
// console's Backups page.
func (e *backupEnv) save(ctx context.Context, st gateway.BackupStatus, log func(string)) {
	if err := backup.SaveStatus(e.dir, st); err != nil {
		log("could not save the backup status on the box: " + sentence(err))
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := e.gw.ReportBackups(rctx, st); err != nil {
		log("could not send the backup status to the gateway: " + sentence(err))
	}
}

// selectItems is every item, or the one named.
func selectItems(items []backup.Item, id string) ([]backup.Item, error) {
	if id == "" {
		return items, nil
	}
	if !backup.ValidItemID(id) {
		return nil, fmt.Errorf("%q is not a backup item; the items are: %s", id, backup.IDs(items))
	}
	it, ok := backup.Find(items, id)
	if !ok {
		return nil, fmt.Errorf("there is no backup item %s on this stack; the items are: %s", id, backup.IDs(items))
	}
	return []backup.Item{it}, nil
}

func runBackup(args []string, io IO) int {
	if len(args) == 0 {
		return fail2(io, "backup needs a subcommand: setup, now, list, restore, verify or status")
	}
	switch args[0] {
	case "setup":
		return backupSetup(args[1:], io)
	case "now":
		return backupNow(args[1:], io)
	case "list":
		return backupList(args[1:], io)
	case "restore":
		return backupRestore(args[1:], io)
	case "verify":
		return backupVerify(args[1:], io)
	case "status":
		return backupStatus(args[1:], io)
	}
	return fail2(io, fmt.Sprintf("%q is not a backup subcommand; use setup, now, list, restore, verify or status", args[0]))
}

// openBackup takes the installer lock (unless readOnly) and connects.
func openBackup(dir string, io IO, readOnly bool) (*backupEnv, func(), error) {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	unlock := func() {}
	if !readOnly {
		u, err := fileLock(dir)(bundles.InstallLock)
		if err != nil {
			return nil, nil, err
		}
		unlock = u
	}
	env, err := newBackupEnv(dir, func(s string) { fmt.Fprintln(io.Stdout, s) })
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return env, unlock, nil
}

const backupTimeout = 6 * time.Hour

func backupSetup(args []string, io IO) int {
	fs := newFlagSet("backup setup", io)
	var f installFlags
	f.bind(fs)
	targetFile := fs.String("target", "", "the target file: endpoint, bucket, path, region, access_key_id, secret_access_key (mode 0600)")
	keyFile := fs.String("key-file", "", "a file holding an existing repository key, to open backups made before (a new box, a move)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *targetFile == "" {
		return fail2(io, "backup setup needs --target <file>; see docs/specs/2026-12-05-hatchyard-backups.md section 3 for its fields")
	}
	t, err := backup.ReadTargetFile(*targetFile)
	if err != nil {
		return fail(io, err)
	}
	key, brought := "", *keyFile != ""
	if brought {
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return fail(io, fmt.Errorf("could not read the key file: %w", err))
		}
		key = strings.TrimSpace(string(b))
		if !backup.ValidRepoKey(key) {
			return fail(io, errors.New("the key file does not hold a repository key"))
		}
	} else if key, err = backup.NewRepoKey(); err != nil {
		return fail(io, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	fmt.Fprintf(io.Stdout, "Checking that %s takes a file…\n", t)
	if err := probeTarget(ctx, t); err != nil {
		return fail(io, err)
	}
	env, unlock, err := openBackup(f.dir, io, false)
	if err != nil {
		return fail(io, err)
	}
	defer unlock()
	created, err := env.runner.Setup(ctx, t, key)
	if err != nil {
		return fail(io, err)
	}
	fp := backup.Fingerprint(key)
	switch {
	case brought && created:
		fmt.Fprintf(io.Stdout, "Backups are set up in %s with the key you brought (fingerprint %s).\n", t, fp)
	case brought:
		fmt.Fprintf(io.Stdout, "Opened the backups already in %s with the key you brought (fingerprint %s).\n", t, fp)
	case !created:
		fmt.Fprintf(io.Stdout, "Opened the backups already in %s.\n", t)
	default:
		fmt.Fprintf(io.Stdout, "Backups are set up in %s.\n\nThis is the stack's backup key. Store it in your password manager now; it is shown only this once:\n\n    %s\n\n"+
			"Without it nobody, not you and not Hatchyard, can read these backups. Its fingerprint is %s.\n", t, key, fp)
	}
	if err := env.gw.PutBackupKey(ctx, gateway.BackupKey{Key: key, Fingerprint: fp}); err != nil {
		fmt.Fprintf(io.Stderr, "hatchyard: the key could not be left for the console to keep (%s); keep your own copy safe.\n", sentence(err))
	} else {
		fmt.Fprintln(io.Stdout, "A sealed copy goes to the console the next time an admin opens its Backups page. The box keeps one too, so backups run on their own.")
	}
	st, _ := backup.LoadStatus(env.dir)
	if items, err := env.plan(ctx); err == nil {
		backup.Sync(&st, items)
	}
	st.Configured, st.Target, st.KeyFingerprint = true, t.String(), fp
	st.NextRun = env.sched.Next(env.now())
	env.save(ctx, st, func(s string) { fmt.Fprintln(io.Stderr, "hatchyard: "+s) })
	fmt.Fprintf(io.Stdout, "The first backup runs at %s, then every hour. To take one now: hatchyard backup now\n", st.NextRun.UTC().Format("15:04 MST"))
	return 0
}

// probeTarget checks the target; tests replace it.
var probeTarget = func(ctx context.Context, t backup.Target) error { return backup.Probe(ctx, t, nil) }

// backupItems runs fn for the selected items and records each result.
func backupNow(args []string, io IO) int {
	fs := newFlagSet("backup now", io)
	var f installFlags
	f.bind(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) > 1 {
		return fail2(io, "backup now takes at most one item, for example: hatchyard backup now gitea")
	}
	env, unlock, err := openBackup(f.dir, io, false)
	if err != nil {
		return fail(io, err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), backupTimeout)
	defer cancel()
	if err := env.backupNow(ctx, strings.Join(pos, ""), func(s string) { fmt.Fprintln(io.Stdout, s) }); err != nil {
		return fail(io, err)
	}
	return 0
}

// backupNow backs the item (all of them when id is "") up and records it.
func (e *backupEnv) backupNow(ctx context.Context, id string, log func(string)) error {
	if err := e.runner.Load(ctx); err != nil {
		return notSetUp(err)
	}
	all, err := e.plan(ctx)
	if err != nil {
		return err
	}
	items, err := selectItems(all, id)
	if err != nil {
		return err
	}
	st, _ := backup.LoadStatus(e.dir)
	backup.Sync(&st, all)
	failed := 0
	for _, it := range items {
		log("Backing up " + it.Title + "…")
		snap, err := e.runner.Backup(ctx, it, "manual")
		backup.Record(&st, it.ID, snap, err, e.now())
		if err != nil {
			failed++
			log("The backup of " + it.Title + " failed: " + sentence(err))
			continue
		}
		log(fmt.Sprintf("Backed up %s as snapshot %s.", it.Title, shortID(snap.ID)))
	}
	e.save(ctx, st, log)
	if failed > 0 {
		return fmt.Errorf("%d of %d backups failed", failed, len(items))
	}
	return nil
}

func notSetUp(err error) error {
	if errors.Is(err, backup.ErrNotConfigured) {
		return errors.New("backups are not set up on this stack yet; run: hatchyard backup setup --target <file>")
	}
	return err
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func backupList(args []string, io IO) int {
	fs := newFlagSet("backup list", io)
	var f installFlags
	f.bind(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	env, unlock, err := openBackup(f.dir, io, true)
	if err != nil {
		return fail(io, err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := env.runner.Load(ctx); err != nil {
		return fail(io, notSetUp(err))
	}
	all, err := env.plan(ctx)
	if err != nil {
		return fail(io, err)
	}
	items, err := selectItems(all, strings.Join(pos, ""))
	if err != nil {
		return fail(io, err)
	}
	w := tabwriter.NewWriter(io.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ITEM\tSNAPSHOT\tTAKEN\tWHY\tSIZE")
	for _, it := range items {
		snaps, err := env.runner.Snapshots(ctx, it)
		if err != nil {
			fmt.Fprintf(w, "%s\t-\t-\t%s\t-\n", it.ID, sentence(err))
			continue
		}
		if len(snaps) == 0 {
			fmt.Fprintf(w, "%s\t-\tnone yet\t-\t-\n", it.ID)
		}
		for _, s := range snaps {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", it.ID, shortID(s.ID), s.Time.UTC().Format("2006-01-02 15:04 MST"), s.Reason, humanBytes(s.Bytes))
		}
	}
	w.Flush()
	return 0
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func backupRestore(args []string, io IO) int {
	fs := newFlagSet("backup restore", io)
	var f installFlags
	f.bind(fs)
	snap := fs.String("snapshot", "", "the snapshot to restore (default: the newest); see hatchyard backup list <item>")
	yes := fs.Bool("yes", false, "restore over what the item holds now (a snapshot of it is taken first)")
	toFile := fs.String("to-file", "", "write the snapshot to this new file on the box instead of restoring it")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "backup restore needs one item, for example: hatchyard backup restore app:<id> --yes")
	}
	if *toFile == "" && !*yes {
		return fail2(io, "a restore overwrites what "+pos[0]+" holds now (a snapshot of it is taken first). Add --yes to go ahead, or --to-file <path> to save the snapshot instead")
	}
	if *snap != "" && !backup.ValidSnapshotID(*snap) {
		return fail2(io, fmt.Sprintf("%q is not a snapshot id", *snap))
	}
	env, unlock, err := openBackup(f.dir, io, *toFile != "")
	if err != nil {
		return fail(io, err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), backupTimeout)
	defer cancel()
	if *toFile != "" {
		if err := env.saveToFile(ctx, pos[0], *snap, *toFile, func(s string) { fmt.Fprintln(io.Stdout, s) }); err != nil {
			return fail(io, err)
		}
		return 0
	}
	if err := env.restore(ctx, pos[0], *snap, func(s string) { fmt.Fprintln(io.Stdout, s) }); err != nil {
		return fail(io, err)
	}
	return 0
}

// restore puts one item back and records the pre-restore snapshot.
func (e *backupEnv) restore(ctx context.Context, id, snap string, log func(string)) error {
	if err := e.runner.Load(ctx); err != nil {
		return notSetUp(err)
	}
	all, err := e.plan(ctx)
	if err != nil {
		return err
	}
	items, err := selectItems(all, id)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("a restore names one item")
	}
	it := items[0]
	e.runner.Log = log
	undo, err := e.runner.Restore(ctx, it, snap)
	if err != nil {
		return err
	}
	st, _ := backup.LoadStatus(e.dir)
	backup.Sync(&st, all)
	backup.Record(&st, it.ID, undo, nil, e.now())
	e.save(ctx, st, log)
	log(fmt.Sprintf("Restored %s. To undo it, restore snapshot %s.", it.Title, shortID(undo.ID)))
	return nil
}

func (e *backupEnv) saveToFile(ctx context.Context, id, snap, path string, log func(string)) error {
	if err := e.runner.Load(ctx); err != nil {
		return notSetUp(err)
	}
	all, err := e.plan(ctx)
	if err != nil {
		return err
	}
	items, err := selectItems(all, id)
	if err != nil || id == "" {
		return errors.Join(err, errors.New("--to-file names one item"))
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("could not make %s (it must not exist yet): %w", path, err)
	}
	s, err := e.runner.SaveTo(ctx, items[0], snap, out)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return err
	}
	log(fmt.Sprintf("Saved snapshot %s of %s (%s) to %s. It is private to you (mode 600); keep it that way.", shortID(s.ID), items[0].Title, s.Time.UTC().Format("2006-01-02 15:04 MST"), path))
	return nil
}

func backupVerify(args []string, io IO) int {
	fs := newFlagSet("backup verify", io)
	var f installFlags
	f.bind(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	env, unlock, err := openBackup(f.dir, io, false)
	if err != nil {
		return fail(io, err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), backupTimeout)
	defer cancel()
	if err := env.runner.Load(ctx); err != nil {
		return fail(io, notSetUp(err))
	}
	all, err := env.plan(ctx)
	if err != nil {
		return fail(io, err)
	}
	items, err := selectItems(all, strings.Join(pos, ""))
	if err != nil {
		return fail(io, err)
	}
	st, _ := backup.LoadStatus(env.dir)
	backup.Sync(&st, all)
	failed := 0
	for _, it := range items {
		fmt.Fprintf(io.Stdout, "Test-restoring %s…\n", it.Title)
		snap, err := env.runner.Verify(ctx, it)
		backup.RecordVerify(&st, it.ID, err, env.now())
		switch {
		case errors.Is(err, backup.ErrTooBig):
			fmt.Fprintf(io.Stdout, "%s: %s\n", it.Title, sentence(err))
		case err != nil:
			failed++
			fmt.Fprintf(io.Stdout, "%s: %s\n", it.Title, sentence(err))
		default:
			fmt.Fprintf(io.Stdout, "%s: snapshot %s came back whole.\n", it.Title, shortID(snap.ID))
		}
	}
	env.save(ctx, st, func(s string) { fmt.Fprintln(io.Stderr, "hatchyard: "+s) })
	if failed > 0 {
		return fail(io, fmt.Errorf("%d of %d test restores failed", failed, len(items)))
	}
	return 0
}

func backupStatus(args []string, io IO) int {
	fs := newFlagSet("backup status", io)
	var f installFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	dir := f.dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	st, err := backup.LoadStatus(dir)
	if err != nil {
		return fail(io, err)
	}
	if !st.Configured {
		fmt.Fprintln(io.Stdout, "Backups are not set up on this stack. Run: hatchyard backup setup --target <file>")
		return 0
	}
	fmt.Fprintf(io.Stdout, "Backups go to %s (key fingerprint %s). Next run: %s.\n", st.Target, st.KeyFingerprint, whenOr(st.NextRun, "soon"))
	w := tabwriter.NewWriter(io.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ITEM\tWHAT\tHOW\tLAST GOOD\tLAST TEST RESTORE\tPROBLEM")
	for _, it := range st.Items {
		problem := it.LastError
		if problem == "" {
			problem = it.VerifyError
		}
		if problem == "" {
			problem = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", it.ID, it.Title, it.How, whenOr(it.LastGood, "never"), whenOr(it.LastVerified, "never"), problem)
	}
	w.Flush()
	return 0
}

func whenOr(t time.Time, none string) string {
	if t.IsZero() {
		return none
	}
	return t.UTC().Format("2006-01-02 15:04 MST")
}
