package livetest

// This file has no build tag: the smoke test's lookup of a recipe's
// previous released revision is checked with go test ./..., on throwaway
// git repositories.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// releaseTagRe is a release tag: vX.Y.Z and nothing else (no -rc1).
var releaseTagRe = regexp.MustCompile(`^v(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$`)

// releasedRevision is a recipe file as one release tag shipped it.
type releasedRevision struct {
	Tag      string
	Data     []byte
	Version  string
	Revision int
}

// previousReleased finds the recipe file's newest revision shipped in a
// release before this one: it goes through the release tags (vX.Y.Z) in the
// history of base, newest first, and returns the first whose copy of file
// has a version or revision other than version and revision. A tag without
// the file, or with this very revision, is passed over. It returns nil, and
// no error, when no release shipped an earlier revision.
func previousReleased(ctx context.Context, root, base, file, version string, revision int) (*releasedRevision, error) {
	// A shallow clone lacks the older commits and most tags, so "none"
	// from it would be a guess.
	shallow, err := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--is-shallow-repository").Output()
	if err != nil {
		return nil, fmt.Errorf("could not read the git checkout at %s: %v", root, gitErr(err))
	}
	if strings.TrimSpace(string(shallow)) == "true" {
		return nil, fmt.Errorf("the git checkout is shallow, so its history and release tags are incomplete; check out with fetch-depth: 0 and fetch-tags: true")
	}
	out, err := exec.CommandContext(ctx, "git", "-C", root, "tag", "--list", "v*", "--merged", base).Output()
	if err != nil {
		return nil, fmt.Errorf("could not list the release tags in the history of %s: %v", base, gitErr(err))
	}
	type tag struct {
		name string
		v    [3]int
	}
	var tags []tag
	for _, name := range strings.Fields(string(out)) {
		m := releaseTagRe.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		var t tag
		t.name = name
		for i := range 3 {
			t.v[i], _ = strconv.Atoi(m[i+1])
		}
		tags = append(tags, t)
	}
	sort.Slice(tags, func(i, j int) bool {
		a, b := tags[i].v, tags[j].v
		for k := range 3 {
			if a[k] != b[k] {
				return a[k] > b[k]
			}
		}
		return false
	})
	for _, t := range tags {
		if err := exec.CommandContext(ctx, "git", "-C", root, "cat-file", "-e", t.name+":"+file).Run(); err != nil {
			continue // that release did not ship the recipe
		}
		data, err := exec.CommandContext(ctx, "git", "-C", root, "show", t.name+":"+file).Output()
		if err != nil {
			return nil, fmt.Errorf("could not read %s at %s: %v", file, t.name, gitErr(err))
		}
		var head struct {
			Version  string `yaml:"version"`
			Revision int    `yaml:"revision"`
		}
		if err := yaml.Unmarshal(data, &head); err != nil {
			return nil, fmt.Errorf("%s at %s is not YAML: %v", file, t.name, err)
		}
		if head.Version == version && head.Revision == revision {
			continue // this revision was already released; look further back
		}
		return &releasedRevision{Tag: t.name, Data: data, Version: head.Version, Revision: head.Revision}, nil
	}
	return nil, nil
}

// previousInstall decides what the install of the previous released
// revision means for the upgrade step. installErr is what the install
// returned, state the app's state in the gateway after it, and ctxErr the
// test's own context. It returns broken when that revision is known not to
// install: the install failed and the gateway recorded the failure, the
// state a box running that release is left in, which the gateway lets an
// upgrade fix. The engine records a failure two ways: failed, or
// needs-setup when the app runs but its automatic first-run setup failed
// (internal/engine/deploy.go; a manual setup returns no error, so an error
// with needs-setup is always a failed setup). Anything else that went wrong
// (the test ran out of time, or the install failed without the gateway
// recording it) is returned as an error, and fails the step.
func previousInstall(installErr error, state string, ctxErr error) (broken bool, fail error) {
	if installErr == nil {
		return false, nil
	}
	if ctxErr != nil || errors.Is(installErr, context.DeadlineExceeded) || errors.Is(installErr, context.Canceled) {
		return false, fmt.Errorf("it ran out of time: %w", installErr)
	}
	if state != "failed" && state != "needs-setup" {
		if state == "" {
			state = "unknown"
		}
		return false, fmt.Errorf("%w (the gateway records the app as %s, not failed)", installErr, state)
	}
	return true, nil
}

// statesAfterUpgrade are the states the app may be in once upgraded from
// the previous revision. Normally running: a manual setup was recorded as
// done before the upgrade. When the previous revision never installed, an
// app whose setup is done by hand waits for that setup (needs-setup).
func statesAfterUpgrade(broken, manual bool) []string {
	if broken && manual {
		return []string{"running", "needs-setup"}
	}
	return []string{"running"}
}

// gitErr adds what git wrote on stderr to its error.
func gitErr(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return err
}

// gitRepo is a throwaway git repository for the tests below.
type gitRepo struct {
	t   *testing.T
	dir string
}

func newGitRepo(t *testing.T) *gitRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on the PATH")
	}
	r := &gitRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	return r
}

func (r *gitRepo) git(args ...string) string {
	r.t.Helper()
	// A throwaway repository with its own identity: the person's global
	// settings (a signing key, hooks) do not apply to it.
	full := append([]string{"-C", r.dir, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes the recipe file at version and revision and commits it.
func (r *gitRepo) commit(version string, revision int) {
	r.t.Helper()
	p := filepath.Join(r.dir, "recipes", "app", "recipe.yaml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	body := fmt.Sprintf("recipe: 1\nname: app\nversion: %q\nrevision: %d\n", version, revision)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", fmt.Sprintf("%s r%d", version, revision))
}

func (r *gitRepo) other(name string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(name), 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", name)
}

const testRecipeFile = "recipes/app/recipe.yaml"

func TestPreviousReleasedSkipsUnreleasedRevisions(t *testing.T) {
	r := newGitRepo(t)
	r.commit("1.0.0", 1)
	r.git("tag", "-a", "v0.1.0", "-m", "v0.1.0")
	r.commit("1.0.0", 2) // on main, never released
	r.commit("1.0.0", 3)
	got, err := previousReleased(context.Background(), r.dir, "HEAD", testRecipeFile, "1.0.0", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Tag != "v0.1.0" || got.Version != "1.0.0" || got.Revision != 1 {
		t.Fatalf("got %+v, want 1.0.0 revision 1 from v0.1.0", got)
	}
	if !strings.Contains(string(got.Data), "revision: 1") {
		t.Fatalf("the file read is not the released one: %s", got.Data)
	}
}

func TestPreviousReleasedNoneBeforeThisOne(t *testing.T) {
	r := newGitRepo(t)
	r.other("README")
	r.git("tag", "v0.1.0") // a lightweight tag, before the recipe existed
	r.commit("1.0.0", 1)
	r.commit("1.0.0", 2)
	got, err := previousReleased(context.Background(), r.dir, "HEAD", testRecipeFile, "1.0.0", 2)
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want none", got, err)
	}

	// No tags at all.
	r2 := newGitRepo(t)
	r2.commit("1.0.0", 1)
	r2.commit("1.0.0", 2)
	got, err = previousReleased(context.Background(), r2.dir, "HEAD", testRecipeFile, "1.0.0", 2)
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want none", got, err)
	}
}

func TestPreviousReleasedPassesOverThisRevision(t *testing.T) {
	r := newGitRepo(t)
	r.commit("1.0.0", 1)
	r.git("tag", "v0.1.0")
	r.commit("1.1.0", 1)
	r.git("tag", "v0.2.0")
	r.other("CHANGES")
	r.git("tag", "v0.3.0") // ships 1.1.0 revision 1 again
	got, err := previousReleased(context.Background(), r.dir, "HEAD", testRecipeFile, "1.1.0", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Tag != "v0.1.0" || got.Version != "1.0.0" {
		t.Fatalf("got %+v, want 1.0.0 from v0.1.0", got)
	}
}

func TestPreviousReleasedOrdersTagsAsVersions(t *testing.T) {
	r := newGitRepo(t)
	r.commit("1.0.0", 1)
	r.git("tag", "v0.9.0")
	r.commit("1.0.0", 2)
	r.git("tag", "v0.10.0") // newer than v0.9.0, though it sorts first as text
	r.commit("1.0.0", 3)
	r.git("tag", "v0.11.0-rc1") // not a release
	r.git("tag", "vnext")       // not a release
	r.commit("1.0.0", 4)
	got, err := previousReleased(context.Background(), r.dir, "HEAD", testRecipeFile, "1.0.0", 4)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Tag != "v0.10.0" || got.Revision != 2 {
		t.Fatalf("got %+v, want revision 2 from v0.10.0", got)
	}
}

func TestPreviousReleasedOnlyInTheHistoryOfBase(t *testing.T) {
	r := newGitRepo(t)
	r.commit("1.0.0", 1)
	r.git("tag", "v0.1.0")
	base := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "-b", "side")
	r.commit("1.0.0", 2)
	r.git("tag", "v0.2.0") // not in the history of main
	r.git("checkout", "-q", "main")
	r.commit("1.0.0", 3)
	got, err := previousReleased(context.Background(), r.dir, "main", testRecipeFile, "1.0.0", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Tag != "v0.1.0" {
		t.Fatalf("got %+v, want v0.1.0", got)
	}
	// From an older base, the tag at that base still counts.
	got, err = previousReleased(context.Background(), r.dir, base, testRecipeFile, "1.0.0", 3)
	if err != nil || got == nil || got.Tag != "v0.1.0" {
		t.Fatalf("got %+v, %v; want v0.1.0", got, err)
	}
}

func TestPreviousReleasedRefusesAShallowClone(t *testing.T) {
	r := newGitRepo(t)
	r.commit("1.0.0", 1)
	r.git("tag", "v0.1.0")
	r.commit("1.0.0", 2)
	shallow := filepath.Join(t.TempDir(), "shallow")
	r.git("clone", "-q", "--depth", "1", "file://"+filepath.ToSlash(r.dir), shallow)
	_, err := previousReleased(context.Background(), shallow, "HEAD", testRecipeFile, "1.0.0", 2)
	if err == nil || !strings.Contains(err.Error(), "shallow") {
		t.Fatalf("err = %v; want one that names the shallow clone", err)
	}
}

func TestPreviousReleasedBadBase(t *testing.T) {
	r := newGitRepo(t)
	r.commit("1.0.0", 1)
	if _, err := previousReleased(context.Background(), r.dir, "no-such-ref", testRecipeFile, "1.0.0", 1); err == nil {
		t.Fatal("want an error for a base that is not in the repository")
	}
}

func TestPreviousInstall(t *testing.T) {
	failed := errors.New("open-webui runs, but its first-run setup failed")
	for _, c := range []struct {
		name       string
		err        error
		state      string
		ctxErr     error
		broken     bool
		wantFailed bool
	}{
		{"installed", nil, "running", nil, false, false},
		{"installed, waiting for its setup", nil, "needs-setup", nil, false, false},
		{"recorded as failed", failed, "failed", nil, true, false},
		{"its first-run setup failed", failed, "needs-setup", nil, true, false},
		{"failed but still installing", failed, "installing", nil, false, true},
		{"failed but recorded running", failed, "running", nil, false, true},
		{"failed and no record", failed, "", nil, false, true},
		{"the engine timed out", fmt.Errorf("waiting: %w", context.DeadlineExceeded), "failed", nil, false, true},
		{"the test ran out of time", failed, "failed", context.DeadlineExceeded, false, true},
		{"cancelled", context.Canceled, "failed", nil, false, true},
	} {
		broken, fail := previousInstall(c.err, c.state, c.ctxErr)
		if broken != c.broken || (fail != nil) != c.wantFailed {
			t.Errorf("%s: broken=%v fail=%v; want broken=%v, fail=%v", c.name, broken, fail, c.broken, c.wantFailed)
		}
		if fail != nil && c.err != nil && !errors.Is(fail, c.err) && !strings.Contains(fail.Error(), c.err.Error()) {
			t.Errorf("%s: the reason %q does not carry the install's error", c.name, fail)
		}
	}
}

func TestStatesAfterUpgrade(t *testing.T) {
	for _, c := range []struct {
		broken, manual bool
		want           string
	}{
		{false, false, "running"},
		{false, true, "running"},
		{true, false, "running"},
		{true, true, "running needs-setup"},
	} {
		if got := strings.Join(statesAfterUpgrade(c.broken, c.manual), " "); got != c.want {
			t.Errorf("broken=%v manual=%v: %q, want %q", c.broken, c.manual, got, c.want)
		}
	}
}
