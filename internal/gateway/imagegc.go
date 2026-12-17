package gateway

// The image cleanup: the in-cluster registry keeps every image a build
// pushes, so without it the registry's disk only fills. Once a day, and
// at once for an app removed with its data, the gateway deletes the
// images nothing needs, through the registry's API (internal/registrygc).
//
// Kept, always (registrygc.Keep):
//   - every image a workload of the cluster names (pods, Deployments,
//     StatefulSets, DaemonSets, ReplicaSets old and new,
//     ReplicationControllers, Jobs, CronJobs, Rollouts), also one scaled to
//     zero (a sleeping or stopped app); when any kind cannot be read
//     nothing is deleted;
//   - every image of a change still waiting, scheduled or going live,
//     every image tagged with its commit, what a waiting rollback puts
//     back, and the newest image (by its own creation time) of each
//     repository its app builds, with the app's newest finished builds and
//     the builds its template run recorded: an install waiting for
//     approval names its image only at go-live;
//   - every image of a repository with a build queued or running;
//   - the registrygc.KeepReleases newest released versions of each app's
//     component: the live one and the one a rollback puts back among
//     them. An app removed without its data keeps them, so installing it
//     again under its name brings it back as it was;
//   - in a repository no release names, its registrygc.KeepReleases newest
//     images by their own creation time (nothing says which of them ran);
//     where a creation time cannot be read, the whole repository;
//   - anything the gateway first saw less than registrygc.Grace ago.
//
// What must stay is read once more right before deleting; only what both
// looks agree on goes. A finished build offered to a change again later
// is checked first: one whose image is gone fails its change, which says
// to build again.
//
// An app removed with its data (purge) loses the protection of its
// releases, and of the grace period for what was there before it was
// removed: those images are deleted once it is gone, unless another app's
// releases or changes name its repository, which is then left to the
// daily rules. An image that came at or after the removal (a build on its
// way) keeps its grace period. Each removal is in the audit log.
//
// Only manifests are deleted, while the registry keeps serving. The layers
// they leave unreferenced stay on disk until distribution's
// garbage-collect sweeps them, which must not run while anything pushes;
// that sweep is not run here (bundles/registry/README.md, "Disk").
//
// A failed cleanup is logged and tried again the next day; the operators'
// Health page shows a problem only once registrygc.FailuresBeforeProblem
// cleanups in a row failed. Customers never see it.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/registrygc"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// imageCleanupStart is how long after the gateway starts the first cleanup
// runs, so a start is not slowed by it.
const imageCleanupStart = 15 * time.Minute

// imageCheckTimeout bounds one look at whether the registry still holds
// an image.
const imageCheckTimeout = 5 * time.Second

// imagePurgeTimeout bounds the cleanup that follows a purge.
const imagePurgeTimeout = 10 * time.Minute

// imageCleanupKey is the key name the cleanup's audit rows carry.
const imageCleanupKey = "hatchyard-image-cleanup"

// ErrClusterRights is returned, wrapped, when the gateway may not read a
// kind of workload (an older server whose permissions predate the image
// cleanup): nothing is deleted.
var ErrClusterRights = errors.New("the gateway may not read this kind of workload")

// ImageCleanup is what the image cleanup reads and changes.
type ImageCleanup struct {
	// Registry is the registry's API; nil is the in-cluster registry,
	// with tokens the gateway signs itself.
	Registry registrygc.Registry
	// InUse lists the images the cluster's workloads name.
	InUse func(ctx context.Context) ([]string, error)
	// Installed reports whether the registry is installed and ready; when
	// it is not, the cleanup does nothing.
	Installed func(ctx context.Context) (bool, error)
}

// imageGCState is the image cleanup's memory.
type imageGCState struct {
	mu      sync.Mutex
	cfg     *ImageCleanup
	fails   int    // cleanups failed in a row
	lastErr string // the last one's error
	// noRights says the last one failed because the gateway may not read
	// what the cluster runs (ErrClusterRights).
	noRights bool
	// pass makes one cleanup run at a time.
	pass sync.Mutex
}

// SetImageCleanup turns the image cleanup on. Without it (tests, IP mode,
// the Docker edition) nothing is ever deleted from a registry.
func (g *Gateway) SetImageCleanup(c ImageCleanup) {
	if c.Registry == nil {
		c.Registry = registrygc.NewClient(g.registrySeed)
	}
	g.imageGC.mu.Lock()
	g.imageGC.cfg = &c
	g.imageGC.mu.Unlock()
}

func (g *Gateway) imageCleanup() *ImageCleanup {
	g.imageGC.mu.Lock()
	defer g.imageGC.mu.Unlock()
	return g.imageGC.cfg
}

// RunImageCleanup cleans the registry once a day until ctx ends.
func (g *Gateway) RunImageCleanup(ctx context.Context) {
	wait := imageCleanupStart
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		wait = registrygc.Every
		_, _ = g.CleanImages(ctx, false)
	}
}

// ImageCleanupResult is what one cleanup did.
type ImageCleanupResult struct {
	// Deleted counts the images deleted, Kept those left.
	Deleted, Kept int
	// Purged lists the apps removed with their data whose images went.
	Purged []string
}

// CleanImages runs one cleanup: the apps removed with their data first,
// then, unless purgesOnly, the daily rules over the whole registry. A
// failure is logged here, and counted for the Health page.
func (g *Gateway) CleanImages(ctx context.Context, purgesOnly bool) (ImageCleanupResult, error) {
	c := g.imageCleanup()
	if c == nil {
		return ImageCleanupResult{}, nil
	}
	g.imageGC.pass.Lock()
	defer g.imageGC.pass.Unlock()
	res, err := g.cleanImages(ctx, c, purgesOnly)
	g.imageGC.mu.Lock()
	if err != nil {
		g.imageGC.fails++
		g.imageGC.lastErr = err.Error()
		g.imageGC.noRights = errors.Is(err, ErrClusterRights)
	} else if !purgesOnly {
		g.imageGC.fails, g.imageGC.lastErr = 0, ""
	}
	g.imageGC.mu.Unlock()
	if err != nil {
		slog.Default().Warn("image cleanup: could not finish; trying again later", "kind", "image_cleanup", "deleted", res.Deleted, "err", err.Error())
		return res, err
	}
	if res.Deleted > 0 || !purgesOnly {
		slog.Default().Info(fmt.Sprintf("image cleanup: deleted %d old image(s), kept %d; the registry frees their layers at its next garbage collection", res.Deleted, res.Kept),
			"kind", "image_cleanup", "deleted", res.Deleted, "kept", res.Kept, "purged_apps", len(res.Purged))
	}
	return res, nil
}

func (g *Gateway) cleanImages(ctx context.Context, c *ImageCleanup, purgesOnly bool) (res ImageCleanupResult, err error) {
	if c.Installed != nil {
		ok, err := c.Installed(ctx)
		if err != nil {
			return res, err
		}
		if !ok {
			return res, nil // no registry: nothing to clean
		}
	}
	purges, err := g.store.RegistryPurges()
	if err != nil {
		return res, fmt.Errorf("the apps removed with their data could not be read: %w", err)
	}
	var pending []store.RegistryPurge
	for _, p := range purges {
		if p.Done.IsZero() {
			pending = append(pending, p)
		}
	}
	if purgesOnly && len(pending) == 0 {
		return res, nil
	}
	purged, err := g.purgedApps(purges)
	if err != nil {
		return res, err
	}
	if c.InUse == nil {
		return res, errors.New("the cluster's workloads cannot be read, so nothing is deleted")
	}
	keep, fams, err := g.imageKeep(ctx, c, purged)
	if err != nil {
		return res, err
	}
	// plan plans with the rules, then reads what must stay once more and
	// plans again: only what both plans delete goes, so an image a
	// change, a build or a workload came to need meanwhile stays.
	plan := func(all []registrygc.Manifest, r registrygc.Rules) ([]registrygc.Manifest, error) {
		r.Keep = keep
		del := registrygc.Plan(all, r)
		if len(del) == 0 {
			return nil, nil
		}
		again, _, err := g.imageKeep(ctx, c, purged)
		if err != nil {
			return nil, err
		}
		r.Keep = again
		return registrygc.Both(del, registrygc.Plan(all, r)), nil
	}
	repos, err := c.Registry.Repositories(ctx)
	if err != nil {
		return res, err
	}
	now := g.now()

	// The apps removed with their data.
	deleted := map[string]bool{}
	for _, p := range pending {
		if _, ok := purged[p.AppID]; !ok {
			// Installed again since: its images are its own again.
			if err := g.store.SetRegistryPurgeDone(p.AppID, now); err != nil {
				return res, err
			}
			continue
		}
		var mine []string
		for _, r := range repos {
			if f := familyOf(r); fams.of[p.AppID][f] && !fams.claimed[f] {
				mine = append(mine, r)
			}
		}
		if len(mine) == 0 {
			// Nothing of its own in the registry (an app from the
			// marketplace, say): nothing to delete or record.
			if err := g.store.SetRegistryPurgeDone(p.AppID, now); err != nil {
				return res, err
			}
			continue
		}
		all, err := registrygc.Inventory(ctx, c.Registry, mine)
		if err != nil {
			return res, err
		}
		if err := g.describeImages(ctx, c, all, now, false); err != nil {
			return res, err
		}
		del, err := plan(all, registrygc.Rules{Now: now, Grace: registrygc.Grace, Purge: true, PurgeAt: p.At})
		if err != nil {
			return res, err
		}
		n, err := g.deleteImages(ctx, c, del, deleted)
		res.Deleted += n
		status, errText := StatusOK, ""
		if err != nil {
			status, errText = StatusHandlerError, err.Error()
		}
		g.audit(ctx, imageCleanupKey, "registry.purge", fmt.Sprintf(`{"app":%q,"repositories":%q,"deleted":%d,"kept":%d}`, p.AppID, mine, n, len(all)-n), status, errText)
		if err != nil {
			return res, err
		}
		if err := g.store.SetRegistryPurgeDone(p.AppID, now); err != nil {
			return res, err
		}
		res.Purged = append(res.Purged, p.AppID)
	}
	if purgesOnly {
		return res, nil
	}

	// The daily rules, over the whole registry.
	all, err := registrygc.Inventory(ctx, c.Registry, repos)
	if err != nil {
		return res, err
	}
	if err := g.describeImages(ctx, c, all, now, true); err != nil {
		return res, err
	}
	var left []registrygc.Manifest
	for _, m := range all {
		if !deleted[m.Key()] {
			left = append(left, m)
		}
	}
	del, err := plan(left, registrygc.Rules{Now: now, Grace: registrygc.Grace})
	if err != nil {
		return res, err
	}
	n, err := g.deleteImages(ctx, c, del, deleted)
	res.Deleted += n
	res.Kept = len(left) - n
	return res, err
}

// describeImages fills in when the gateway first saw each image (noting
// the new ones now; prune, for a look at the whole registry, forgets the
// images gone) and each image's own creation time, read once from the
// registry. A creation time that cannot be read stays zero and is tried
// again next time; Plan then keeps the whole repository's images where
// it would order them.
func (g *Gateway) describeImages(ctx context.Context, c *ImageCleanup, all []registrygc.Manifest, now time.Time, prune bool) error {
	keys := make([]string, 0, len(all))
	for _, m := range all {
		keys = append(keys, m.Key())
	}
	known, err := g.store.RegistrySeen(keys, now, prune)
	if err != nil {
		return fmt.Errorf("when the images were first seen could not be recorded: %w", err)
	}
	for i := range all {
		k := known[all[i].Key()]
		all[i].FirstSeen, all[i].Created = k.FirstSeen, k.Created
		if !k.Created.IsZero() {
			continue
		}
		created, err := c.Registry.Created(ctx, all[i].Repository, all[i].Digest)
		if err != nil || created.IsZero() {
			continue
		}
		all[i].Created = created
		if err := g.store.SetRegistryCreated(all[i].Key(), created); err != nil {
			return err
		}
	}
	return nil
}

// deleteImages deletes del, noting each in deleted. A registry that does
// not allow deletes stops it at the first.
func (g *Gateway) deleteImages(ctx context.Context, c *ImageCleanup, del []registrygc.Manifest, deleted map[string]bool) (int, error) {
	n := 0
	for _, m := range del {
		if err := c.Registry.Delete(ctx, m.Repository, m.Digest); err != nil {
			return n, err
		}
		deleted[m.Key()] = true
		n++
	}
	return n, nil
}

// purgedApps are the apps removed with their data, by id, with when: not
// one installed again since (its record is there and not removed).
func (g *Gateway) purgedApps(purges []store.RegistryPurge) (map[string]time.Time, error) {
	if len(purges) == 0 {
		return map[string]time.Time{}, nil
	}
	apps, err := g.store.ListApps()
	if err != nil {
		return nil, fmt.Errorf("the apps could not be read: %w", err)
	}
	state := map[string]string{}
	for _, a := range apps {
		state[a.ID] = a.State
	}
	out := map[string]time.Time{}
	for _, p := range purges {
		if st, ok := state[p.AppID]; ok && st != "removed" {
			continue
		}
		out[p.AppID] = p.At
	}
	return out, nil
}

// familyOf is the repository family of a repository: <org>/<repo> without
// a component's --c-<component>.
func familyOf(repo string) string {
	f, _, _ := strings.Cut(repo, "--c-")
	return f
}

// familyOfRepo is the repository family a Gitea repository (org/name)
// builds into, or "".
func familyOfRepo(repo string) string {
	org, name, ok := strings.Cut(repo, "/")
	if !ok {
		return ""
	}
	img, err := templates.PipelineImage(org, name, "")
	if err != nil {
		return ""
	}
	return registrygc.Repository(img)
}

// imageFamilies are the repository families each app's releases and
// changes name (of), and those an app not removed with its data names
// (claimed): a purge leaves a claimed family to the daily rules.
type imageFamilies struct {
	of      map[string]map[string]bool
	claimed map[string]bool
}

func (f *imageFamilies) add(app, family string, purged bool) {
	if app == "" || family == "" {
		return
	}
	if f.of[app] == nil {
		f.of[app] = map[string]bool{}
	}
	f.of[app][family] = true
	if !purged {
		f.claimed[family] = true
	}
}

// imageKeep gathers what must stay (see the top of this file). Any record
// that cannot be read fails it: nothing is deleted on a partial view.
func (g *Gateway) imageKeep(ctx context.Context, c *ImageCleanup, purged map[string]time.Time) (*registrygc.Keep, *imageFamilies, error) {
	keep := registrygc.NewKeep()
	fams := &imageFamilies{of: map[string]map[string]bool{}, claimed: map[string]bool{}}
	isPurged := func(app string, at time.Time) bool {
		p, ok := purged[app]
		return ok && !at.After(p)
	}

	inUse, err := c.InUse(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("the cluster's workloads could not be read, so nothing is deleted: %w", err)
	}
	for _, im := range inUse {
		keep.AddImage(im)
	}

	releases, err := g.store.AllReleases() // newest first
	if err != nil {
		return nil, nil, fmt.Errorf("the releases could not be read: %w", err)
	}
	changes, err := g.store.ListChanges(store.ChangeFilter{})
	if err != nil {
		return nil, nil, fmt.Errorf("the changes could not be read: %w", err)
	}
	repoOf := map[int64]string{} // each change's repository, for its rollbacks
	for _, ch := range changes {
		repoOf[ch.Number] = ch.Repo
		fams.add(ch.AppID, familyOfRepo(ch.Repo), isPurged(ch.AppID, ch.OpenedAt))
	}
	for _, r := range releases {
		if repo := registrygc.Repository(r.Image); repo != "" {
			fams.add(r.AppID, familyOf(repo), isPurged(r.AppID, r.At))
		}
	}

	// What an open change may put live.
	var openApps []string
	for _, ch := range changes {
		if !ch.State.Open() {
			continue
		}
		fam := familyOfRepo(ch.Repo)
		keep.AddCommit(fam, ch.Commit)
		full, err := g.store.Change(ch.Number)
		if err != nil {
			return nil, nil, fmt.Errorf("change #%d could not be read: %w", ch.Number, err)
		}
		for _, cand := range full.Candidates {
			keep.AddImage(cand.Image)
			if registrygc.DigestOK(cand.Digest) {
				keep.AddImage(imageAt(cand.Image, cand.Digest))
			}
		}
		// A rollback puts back what an earlier change put live.
		if ch.RollbackOf > 0 {
			recs, err := g.store.Releases(ch.AppID, ch.RollbackOf)
			if err != nil {
				return nil, nil, fmt.Errorf("what change #%d put live could not be read: %w", ch.RollbackOf, err)
			}
			for _, r := range recs {
				keepRelease(keep, r, cmp.Or(fam, familyOfRepo(repoOf[ch.RollbackOf])))
			}
		}
		// Its app's newest image of each repository it builds: a template
		// install waiting for approval names its build only at go-live.
		if fam != "" {
			keep.Newest[fam] = true
		}
		if ch.AppID != "" {
			openApps = append(openApps, ch.AppID)
			for f := range fams.of[ch.AppID] {
				keep.Newest[f] = true
			}
		}
	}
	if err := g.keepRunBuilds(keep, openApps); err != nil {
		return nil, nil, err
	}

	for _, state := range []string{model.BuildQueued, model.BuildRunning} {
		builds, err := g.store.BuildsInState(state)
		if err != nil {
			return nil, nil, fmt.Errorf("the builds could not be read: %w", err)
		}
		for _, b := range builds {
			if r := registrygc.Repository(b.Image); r != "" {
				keep.Repositories[r] = true
			}
			keep.AddCommit(familyOfRepo(b.Repo), b.Commit)
		}
	}
	// The newest finished build of each repository an open change's app
	// builds.
	for f := range keep.Newest {
		builds, err := g.store.ListBuilds(cmp.Or(repoOfFamily(f, changes), f), 20)
		if err != nil {
			return nil, nil, fmt.Errorf("the builds could not be read: %w", err)
		}
		seen := map[string]bool{}
		for _, b := range builds { // newest first
			if b.State != model.BuildSucceeded || !registrygc.DigestOK(b.Digest) || seen[b.Component] {
				continue
			}
			seen[b.Component] = true
			keep.AddImage(imageAt(b.Image, b.Digest))
		}
	}

	count := map[string]int{}
	plans := map[string]string{}
	for _, r := range releases {
		repo := registrygc.Repository(r.Image)
		family := familyOf(repo)
		switch {
		case repo != "":
			keep.Released[repo] = true
		case r.Image != "":
			continue // an image of another registry
		default:
			// The manifests' own image at the commit (a build by Jenkins,
			// or a rollback to one): the family of the change's
			// repository, kept by the commit's tag.
			src, err := g.releaseSource(r, repoOf[r.Change], plans)
			if err != nil {
				return nil, nil, fmt.Errorf("the install plan of %s could not be read, so nothing is deleted: %w", r.AppID, err)
			}
			if family = familyOfRepo(src); family == "" || r.Commit == "" {
				continue
			}
		}
		if isPurged(r.AppID, r.At) {
			continue
		}
		if !registrygc.DigestOK(r.Digest) && r.Commit == "" {
			keep.AddImage(r.Image) // says nothing of a version: no slot
			continue
		}
		k := r.AppID + "\x00" + r.Component
		if count[k] >= registrygc.KeepReleases {
			continue
		}
		count[k]++
		keepRelease(keep, r, family)
	}
	return keep, fams, nil
}

// keepRelease keeps what release r put live: its image by digest, else
// the images of family tagged with its commit.
func keepRelease(keep *registrygc.Keep, r model.ReleaseRecord, family string) {
	switch repo := registrygc.Repository(r.Image); {
	case registrygc.DigestOK(r.Digest) && repo != "":
		keep.AddImage(imageAt(r.Image, r.Digest))
	case repo != "" && r.Commit != "":
		keep.Tags[repo+":"+r.Commit] = true
	case r.Image != "":
		keep.AddImage(r.Image)
	}
	if !registrygc.DigestOK(r.Digest) {
		keep.AddCommit(family, r.Commit)
	}
}

// repoOfFamily is the Gitea repository (org/name) a changes' repository
// builds into family, or "".
func repoOfFamily(family string, changes []model.Change) string {
	for _, ch := range changes {
		if ch.Repo != "" && familyOfRepo(ch.Repo) == family {
			return ch.Repo
		}
	}
	return ""
}

// keepRunBuilds keeps the builds the template runs of apps waiting on an
// open change recorded (a build step's "built:<commit>"): what their
// change deploys once it is approved.
func (g *Gateway) keepRunBuilds(keep *registrygc.Keep, apps []string) error {
	for _, id := range apps {
		run, err := g.loadRun(id)
		if err != nil {
			return fmt.Errorf("the template run of app %s could not be read: %w", id, err)
		}
		if run == nil {
			continue
		}
		for _, st := range run.Steps {
			commit, ok := strings.CutPrefix(st.Ref, "built:")
			if st.Kind != stepBuild || !ok {
				continue
			}
			if bs := planStep(run.Plan, templates.StepBuild, st.N); bs != nil && bs.Build != nil {
				keep.AddCommit(familyOfRepo(bs.Build.Repo), commit)
			}
		}
	}
	return nil
}

// releaseSource is the repository a release with no image of its own was
// built from: its change's (changeRepo), an app of a repository's own, or
// the install plan's (a template install's change names none). plans
// caches the plans read.
func (g *Gateway) releaseSource(r model.ReleaseRecord, changeRepo string, plans map[string]string) (string, error) {
	if changeRepo != "" {
		return changeRepo, nil
	}
	if strings.HasPrefix(r.AppID, model.ChangeRepoAppPrefix) {
		return strings.TrimPrefix(r.AppID, model.ChangeRepoAppPrefix), nil
	}
	if src, ok := plans[r.AppID]; ok {
		return src, nil
	}
	src, err := g.planRepo(r.AppID)
	if err != nil {
		return "", err
	}
	plans[r.AppID] = src
	return src, nil
}

// commitGone reports whether the registry says no repository of release
// r's family holds its commit's tag any more: a release named by commit
// only (a build by Jenkins). Anything not known never counts as gone.
func (g *Gateway) commitGone(ctx context.Context, r model.ReleaseRecord) bool {
	c := g.imageCleanup()
	if c == nil || r.Commit == "" {
		return false
	}
	family := familyOf(registrygc.Repository(r.Image))
	if r.Image == "" {
		var changeRepo string
		if ch, err := g.store.Change(r.Change); err == nil {
			changeRepo = ch.Repo
		} else if !errors.Is(err, store.ErrNotFound) {
			return false
		}
		src, err := g.releaseSource(r, changeRepo, map[string]string{})
		if err != nil {
			return false
		}
		family = familyOfRepo(src)
	}
	if family == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, imageCheckTimeout)
	defer cancel()
	repos, err := c.Registry.Repositories(ctx)
	if err != nil {
		return false
	}
	seen := false
	for _, repo := range repos {
		if !registrygc.InFamily(repo, family) {
			continue
		}
		seen = true
		d, err := c.Registry.Digest(ctx, repo, r.Commit)
		if err != nil || d != "" {
			return false
		}
	}
	// No repository of the family at all says nothing certain (a
	// family read wrong): never blocks.
	return seen
}

// imageGone reports whether the registry says it no longer holds image
// (with or without a tag) at digest. Without the image cleanup, or when
// the registry cannot answer, it is not known to be gone.
func (g *Gateway) imageGone(ctx context.Context, image, digest string) bool {
	c := g.imageCleanup()
	repo := registrygc.Repository(image)
	if c == nil || repo == "" || !registrygc.DigestOK(digest) {
		return false
	}
	// A registry that hangs never holds up the caller (the change queue).
	ctx, cancel := context.WithTimeout(ctx, imageCheckTimeout)
	defer cancel()
	ok, err := c.Registry.Exists(ctx, repo, digest)
	return err == nil && !ok
}

// goneRelease is the first of change n's releases of app whose image the
// registry no longer holds, if any.
func (g *Gateway) goneRelease(ctx context.Context, app string, n int64) (model.ReleaseRecord, bool) {
	recs, err := g.store.Releases(app, n)
	if err != nil {
		return model.ReleaseRecord{}, false // not known: never blocks
	}
	for _, r := range recs {
		if registrygc.DigestOK(r.Digest) {
			if g.imageGone(ctx, r.Image, r.Digest) {
				return r, true
			}
		} else if g.commitGone(ctx, r) {
			return r, true
		}
	}
	return model.ReleaseRecord{}, false
}

// imageAt is image (with or without a tag) at digest.
func imageAt(image, digest string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	return image + "@" + digest
}

// purgeAppImages records that app id was removed with its data and cleans
// its images now, in the background; a cleanup that fails is tried again
// with the next day's.
func (g *Gateway) purgeAppImages(ctx context.Context, id string) {
	if err := g.store.AddRegistryPurge(id, g.now()); err != nil {
		slog.Default().Warn("image cleanup: could not record an app removed with its data", "kind", "image_cleanup", "app", id, "err", err.Error())
		return
	}
	if g.imageCleanup() == nil {
		return
	}
	g.goBackground(func() {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), imagePurgeTimeout)
		defer cancel()
		_, _ = g.CleanImages(pctx, true)
	})
}

// findImageCleanupProblems reports a cleanup that failed
// registrygc.FailuresBeforeProblem times in a row.
func (g *Gateway) findImageCleanupProblems(_ context.Context, _ time.Time, _ HealthCluster) (found []finding, unknown unknownSet) {
	g.imageGC.mu.Lock()
	fails, last, noRights := g.imageGC.fails, g.imageGC.lastErr, g.imageGC.noRights
	g.imageGC.mu.Unlock()
	if fails < registrygc.FailuresBeforeProblem {
		return nil, unknown
	}
	detail := fmt.Sprintf("The registry's image cleanup failed %d times in a row, so old app images stay and its disk keeps filling (builds stop when it is 80%% full). No app is affected yet. ", fails)
	switch {
	case noRights:
		detail += "The gateway may not read all of what the cluster runs, so it deletes nothing: its permissions need applying again. Upgrade the gateway (hatchyard upgrade on the server), which applies them. " + capText(last, 300)
	case strings.Contains(last, registrygc.ErrDeleteOff.Error()):
		detail += "The registry still runs with deletes off: run hatchyard add registry on the server, then restart the registry at a quiet time (kubectl -n registry rollout restart statefulset/registry); running apps keep running, new image pulls wait a few seconds."
	default:
		detail += "Check that the registry runs and that the gateway reaches it (run hatchyard add registry on the server to renew its network rule). " + capText(last, 300)
	}
	found = append(found, finding{base: "registry:cleanup", kind: model.ProblemImageCleanup, detail: detail})
	return found, unknown
}
