package cli

// The agent's side of {kind: upgrade} requests: the hosted console moves a
// server it ordered to another Hatchyard release without SSH. The agent
// does what a person does on the server: it downloads the release's
// hatchyard for this machine from GitHub, checks the release's signed
// SHA256SUMS (Sigstore, offline: internal/release), the download against
// it and the version it prints, keeps the hatchyard it runs as
// hatchyard-previous next to it and puts the new one in its place, then
// runs the new hatchyard's upgrade (no settings flags: the saved config
// carries the cookie zone, the policy and the rest). When that upgrade
// fails, the old hatchyard is put back. When it works, the request is
// reported done first and the agent then restarts into the new hatchyard
// (agent_rollback.go puts the old one back if the new one does not start).
// A request for the release that runs only runs its upgrade again.
//
// The version is checked (v and three whole numbers) before it is put in
// an address or a file name, and every program is run with a fixed
// argument list, never through a shell.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/release"
)

const (
	// releaseDownloadBase is where Hatchyard releases are downloaded from:
	// <base>/<version>/<file>.
	releaseDownloadBase = "https://github.com/hatch-work/hatchyard/releases/download"
	// releaseSumsFile is the checksum list of a release.
	releaseSumsFile = release.SumsFile
	// maxReleaseSums is the most of SHA256SUMS that is read.
	maxReleaseSums = 64 << 10
	// maxReleaseBinary is the biggest hatchyard binary that is downloaded.
	maxReleaseBinary = 512 << 20
	// releaseDownloadTimeout bounds one download.
	releaseDownloadTimeout = 10 * time.Minute
	// releaseVersionTimeout bounds <new hatchyard> version.
	releaseVersionTimeout = 30 * time.Second
	// maxVersionOutput is the most of <new hatchyard> version's output kept.
	maxVersionOutput = 4 << 10
	// maxReleaseBundle is the most of SHA256SUMS.sigstore.json that is read.
	maxReleaseBundle = 256 << 10
)

// agentUpgradeDeps is what an upgrade request does to the outside world.
// Tests replace it.
var agentUpgradeDeps = struct {
	// baseURL is releaseDownloadBase; tests point it at an httptest
	// server.
	baseURL string
	client  *http.Client
	goarch  func() string
	// run runs the program at path with args and env, writing its output
	// to stdout and stderr. Never through a shell.
	run func(ctx context.Context, path string, args, env []string, stdout, stderr io.Writer) error
	// reexec replaces the running agent with the program at path, run
	// with args (args[0] is the program's name). It returns only when it
	// could not.
	reexec func(path string, args, env []string) error
	// underSystemd says the agent runs as a systemd service: its parent is
	// PID 1 and systemd set INVOCATION_ID for this run of a unit.
	underSystemd func() bool
	// verifySums checks the Sigstore signature on a release's SHA256SUMS
	// (release.VerifySums).
	verifySums func(sums, bundle []byte, version string) error
	// checkFolder refuses a folder anyone but root may change.
	checkFolder func(dir string) error
}{
	baseURL: releaseDownloadBase,
	client:  &http.Client{Timeout: releaseDownloadTimeout},
	goarch:  func() string { return runtime.GOARCH },
	run: func(ctx context.Context, path string, args, env []string, stdout, stderr io.Writer) error {
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = env
		cmd.Stdout, cmd.Stderr = stdout, stderr
		cmd.WaitDelay = 10 * time.Second
		return cmd.Run()
	},
	reexec:       reexecProgram,
	underSystemd: func() bool { return os.Getppid() == 1 && os.Getenv("INVOCATION_ID") != "" },
	verifySums:   release.VerifySums,
	checkFolder:  rootOnlyFolder,
}

// upgradeVersionOf is the version an upgrade request asks for.
func upgradeVersionOf(req gateway.InstallRequest) string {
	return req.Set[gateway.UpgradeVersionKey]
}

// checkUpgrade refuses an upgrade request this agent must not run, with
// the gateway's rules, and one more: the release is not older than the
// hatchyard the agent runs, so the new hatchyard knows how to hand the
// agent's restart back to it.
func (a *agent) checkUpgrade(req gateway.InstallRequest) string {
	if req.Action != gateway.UpgradeAction {
		return fmt.Sprintf("The action %q is not one an upgrade request has (run), so nothing was run.", req.Action)
	}
	if req.Template != nil || req.App != "" || req.Purge || req.Bundle != gateway.UpgradeBundle || len(req.Set) != 1 {
		return "An upgrade request names a Hatchyard release and nothing else; nothing was run."
	}
	v := upgradeVersionOf(req)
	want, ok := gateway.ParseReleaseVersion(v)
	if !ok || (req.Version != "" && req.Version != v) {
		return "The upgrade request's version is not a Hatchyard release such as v0.3.12, so nothing was run."
	}
	if have, ok := gateway.ParseReleaseVersion(Version); ok && gateway.CompareReleaseVersions(want, have) < 0 {
		return fmt.Sprintf("%s is older than %s, which the installer agent on this server runs. Hatchyard is not moved back to an older release, so nothing was run.", v, Version)
	}
	if goos := agentDeps.goos(); goos != "linux" {
		return fmt.Sprintf("Hatchyard releases are built for Linux, and this agent runs on %s, so nothing was run. Upgrade it by hand.", goos)
	}
	switch agentUpgradeDeps.goarch() {
	case "amd64", "arm64":
	default:
		return fmt.Sprintf("Hatchyard releases are built for amd64 and arm64, and this server is %s, so nothing was run.", agentUpgradeDeps.goarch())
	}
	return ""
}

// runUpgradeRequest runs a checked upgrade request and returns what it
// did, in plain words. When it put a new hatchyard in place, the agent is
// marked to restart into it once the request is reported.
func (a *agent) runUpgradeRequest(ctx context.Context, io IO, req gateway.InstallRequest) (string, error) {
	v := upgradeVersionOf(req)
	if _, ok := gateway.ParseReleaseVersion(v); !ok {
		return "", &requestFailure{msg: "The upgrade request's version is not a Hatchyard release such as v0.3.12, so nothing was changed."}
	}
	exe, err := agentDeps.executable()
	if err != nil {
		return "", &requestFailure{msg: fmt.Sprintf("The installer agent could not find where its own hatchyard program is (%v), so nothing was changed. Upgrade this server by hand: download %s and run sudo hatchyard upgrade.", err, v)}
	}
	if v == Version {
		// The release that runs: nothing to download or replace, and the
		// program kept from before stays as it is. Its upgrade runs again.
		fmt.Fprintf(io.Stdout, "This server already runs hatchyard %s; running its hatchyard upgrade again…\n", v)
		a.forgetBlockUpgrades(io)
		if err := agentUpgradeDeps.run(ctx, exe, []string{"upgrade", "--config-dir", a.dir}, childUpgradeEnv(false), io.Stdout, io.Stderr); err != nil {
			return "", &requestFailure{tail: true, msg: fmt.Sprintf("hatchyard upgrade with %s failed (%v). The program was not changed. Fix the cause shown below, then send the upgrade again.", v, err)}
		}
		msg := fmt.Sprintf("Hatchyard on this server runs %s; its hatchyard upgrade ran again.", v) + a.readBlockUpgrades()
		fmt.Fprintln(io.Stdout, msg)
		return msg, nil
	}

	fi, err := os.Lstat(exe)
	switch {
	case err != nil:
		return "", &requestFailure{msg: fmt.Sprintf("The installer agent could not look at its own program %s (%v), so nothing was changed.", exe, err)}
	case !fi.Mode().IsRegular():
		return "", &requestFailure{msg: fmt.Sprintf("The installer agent's program %s is not a plain file, so it is not replaced and nothing was changed. Upgrade this server by hand.", exe)}
	case fi.Mode().Perm()&0o200 == 0:
		return "", &requestFailure{msg: fmt.Sprintf("The installer agent's program %s is read-only, so it is not replaced and nothing was changed. Upgrade this server by hand.", exe)}
	}
	dir := filepath.Dir(exe)
	// Only root may change the folder (and the folders above it): nothing
	// else can swap a file between the checks below and the rename.
	if err := agentUpgradeDeps.checkFolder(dir); err != nil {
		return "", &requestFailure{msg: fmt.Sprintf("The folder of the installer agent's program is not safe to replace it in: %s So nothing was changed. Upgrade this server by hand.", sentence(err))}
	}
	backup := filepath.Join(dir, previousProgram)
	asset := "hatchyard_" + v + "_linux_" + agentUpgradeDeps.goarch()

	// The installer lock is held while the program is swapped, and let go
	// before the new hatchyard's upgrade, which takes it itself.
	env, err := openInstall(a.dir)
	if err != nil {
		return "", err
	}
	unlock, err := env.hold()
	if err != nil {
		return "", err
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()

	tmp, err := os.CreateTemp(dir, ".hatchyard-"+v+"-*")
	if err != nil {
		return "", &requestFailure{msg: fmt.Sprintf("The installer agent cannot write to %s (%v), so nothing was changed. On a server set up by an older hatchyard, run once on the server: sudo hatchyard upgrade. It moves hatchyard to %s, where the agent may replace it, and updates the agent's service. Then send the upgrade again.", dir, err, programLayout.dir)}
	}
	tmpPath := tmp.Name()
	placed := false
	defer func() {
		tmp.Close()
		if !placed {
			os.Remove(tmpPath)
		}
	}()

	fmt.Fprintf(io.Stdout, "Downloading hatchyard %s for linux/%s…\n", v, agentUpgradeDeps.goarch())
	sum, err := releaseChecksum(ctx, v, asset)
	if err != nil {
		return "", &requestFailure{msg: sentence(err) + " Nothing was changed."}
	}
	fmt.Fprintln(io.Stdout, "The release's checksums are signed by its release workflow.")
	got, err := downloadRelease(ctx, v, asset, tmp)
	if err != nil {
		return "", &requestFailure{msg: sentence(err) + " Nothing was changed."}
	}
	if got != sum {
		return "", &requestFailure{msg: fmt.Sprintf("The downloaded %s does not match its checksum in the release's SHA256SUMS, so nothing was changed. Send the upgrade again; if it keeps failing, report it.", asset)}
	}
	if err := tmp.Close(); err != nil {
		return "", &requestFailure{msg: fmt.Sprintf("Could not save the downloaded hatchyard in %s (%v), so nothing was changed.", dir, err)}
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return "", &requestFailure{msg: fmt.Sprintf("Could not make the downloaded hatchyard runnable (%v), so nothing was changed.", err)}
	}
	fmt.Fprintln(io.Stdout, "The download matches the release's checksum.")
	said, err := programVersion(ctx, tmpPath)
	if err != nil {
		return "", &requestFailure{msg: fmt.Sprintf("The downloaded hatchyard did not run (%v), so nothing was changed.", err)}
	}
	if said != "hatchyard "+v {
		return "", &requestFailure{msg: fmt.Sprintf("The downloaded hatchyard says it is %q, not \"hatchyard %s\", so nothing was changed.", said, v)}
	}

	// The program the agent runs is kept, then the new one takes its name
	// in one step.
	if err := keepProgram(exe, backup); err != nil {
		return "", &requestFailure{msg: fmt.Sprintf("Could not keep the current hatchyard as %s (%v), so nothing was changed.", backup, err)}
	}
	if err := os.Rename(tmpPath, exe); err != nil {
		return "", &requestFailure{msg: fmt.Sprintf("Could not put the new hatchyard in place of %s (%v), so nothing was changed. The current one is also kept as %s.", exe, err, backup)}
	}
	placed = true
	fmt.Fprintf(io.Stdout, "Installed hatchyard %s as %s; the one before (%s) is kept as %s.\n", v, exe, Version, backup)

	unlock()
	locked = false
	fmt.Fprintf(io.Stdout, "Running hatchyard upgrade with %s…\n", v)
	a.forgetBlockUpgrades(io)
	err = agentUpgradeDeps.run(ctx, exe, []string{"upgrade", "--config-dir", a.dir}, childUpgradeEnv(true), io.Stdout, io.Stderr)
	if err != nil {
		if rerr := os.Rename(backup, exe); rerr != nil {
			return "", &requestFailure{tail: true, msg: fmt.Sprintf("hatchyard upgrade with %s failed (%v), and the hatchyard from before could not be put back (%v): %s is still %s, and the one before is in %s. On the server, move it back with: sudo mv %s %s. Then fix the cause shown below and send the upgrade again.", v, err, rerr, exe, v, backup, backup, exe)}
		}
		return "", &requestFailure{tail: true, msg: fmt.Sprintf("hatchyard upgrade with %s failed (%v), so the hatchyard from before (%s) was put back in %s. The gateway may have been partly upgraded. Fix the cause shown below, then send the upgrade again.", v, err, Version, exe)}
	}
	a.restartInto = exe
	a.upgradedTo, a.upgradeBackup = v, backup
	msg := fmt.Sprintf("Hatchyard on this server is now %s. The one before (%s) is kept as %s. The installer agent restarts into %s now.", v, Version, backup, v) + a.readBlockUpgrades()
	fmt.Fprintln(io.Stdout, msg)
	return msg, nil
}

// forgetBlockUpgrades removes what an earlier upgrade did to the building
// blocks (blockUpgradeFile), before the next one runs.
func (a *agent) forgetBlockUpgrades(io IO) {
	a.blocks = nil
	if err := os.Remove(filepath.Join(a.dir, blockUpgradeFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(io.Stderr, "Could not remove %s: %v\n", filepath.Join(a.dir, blockUpgradeFile), err)
	}
}

// readBlockUpgrades reads what the upgrade that just ran did to the
// building blocks, keeps it to report with the request, and returns it as
// a sentence or two for the request's message ("" when no block had a
// newer version, or the upgrade wrote nothing).
func (a *agent) readBlockUpgrades() string {
	b, err := os.ReadFile(filepath.Join(a.dir, blockUpgradeFile))
	if err != nil {
		return ""
	}
	var list []gateway.BlockUpgrade
	if err := json.Unmarshal(b, &list); err != nil {
		return ""
	}
	a.blocks = list
	return blockUpgradesText(list)
}

// blockUpgradesText is what an upgrade did to the building blocks, in
// plain words, starting with a space.
func blockUpgradesText(list []gateway.BlockUpgrade) string {
	var up, failed []string
	for _, b := range list {
		if b.State == "upgraded" {
			up = append(up, b.Bundle+" to "+b.To)
		} else {
			failed = append(failed, b.Bundle)
		}
	}
	out := ""
	if len(up) > 0 {
		out += " Building blocks upgraded: " + strings.Join(up, ", ") + "."
	}
	if len(failed) > 0 {
		out += " Building blocks NOT upgraded, still on their old version: " + strings.Join(failed, ", ") + "; the request's blocks say why, and hatchyard upgrade <name> on the server tries again."
	}
	return out
}

// childUpgradeEnv is the agent's environment for the new hatchyard's
// upgrade, without HATCHYARD_SENTRY_DSN: the agent's error reporting
// address is its own, and upgrade without it keeps the gateway's. It sets
// agentSwappedVar to say whether the agent put a new program in place
// (swapped) and so restarts into it once it has reported the request.
func childUpgradeEnv(swapped bool) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, agentDSNVar+"=") || strings.HasPrefix(kv, agentSwappedVar+"=") {
			continue
		}
		env = append(env, kv)
	}
	if swapped {
		return append(env, agentSwappedVar+"=1")
	}
	return append(env, agentSwappedVar+"=0")
}

// releaseURL is the address of a release file. version and file were
// checked by the caller: a release name and a file name made from it.
func releaseURL(version, file string) string {
	return strings.TrimSuffix(agentUpgradeDeps.baseURL, "/") + "/" + version + "/" + file
}

// fetchRelease GETs a release file, refusing an answer other than 200.
func fetchRelease(ctx context.Context, version, file string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseURL(version, file), nil)
	if err != nil {
		return nil, err
	}
	resp, err := agentUpgradeDeps.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not download %s of Hatchyard %s: %v", file, version, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("Hatchyard %s has no %s to download: check that the release exists", version, file)
		}
		return nil, fmt.Errorf("could not download %s of Hatchyard %s: the server answered %s", file, version, resp.Status)
	}
	return resp, nil
}

// releaseChecksum reads the sha256 of asset from the release's SHA256SUMS:
// the line naming exactly that file, once the list's Sigstore signature
// shows it was made by this repository's release workflow for version.
func releaseChecksum(ctx context.Context, version, asset string) (string, error) {
	sums, err := fetchSmall(ctx, version, release.SumsFile, maxReleaseSums, "a checksum list")
	if err != nil {
		return "", err
	}
	bundle, err := fetchSmall(ctx, version, release.BundleFile, maxReleaseBundle, "a signature")
	if err != nil {
		return "", err
	}
	if err := agentUpgradeDeps.verifySums(sums, bundle, version); err != nil {
		return "", fmt.Errorf("the signature on the SHA256SUMS of Hatchyard %s does not show that this project's release workflow made it for %s (%v)", version, version, err)
	}
	return checksumFor(sums, asset, version)
}

// fetchSmall downloads a small release file, refusing one bigger than max.
func fetchSmall(ctx context.Context, version, file string, max int64, what string) ([]byte, error) {
	resp, err := fetchRelease(ctx, version, file)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, fmt.Errorf("could not download %s of Hatchyard %s: %v", file, version, err)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("the %s of Hatchyard %s is bigger than %s can be", file, version, what)
	}
	return b, nil
}

// checksumFor finds asset's line in a sha256sum list: "<64 hex>  <name>",
// the name maybe marked binary with a *. Two lines for it that disagree,
// or a damaged one, are refused.
func checksumFor(list []byte, asset, version string) (string, error) {
	found := ""
	sc := bufio.NewScanner(bytes.NewReader(list))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 || strings.TrimPrefix(f[1], "*") != asset {
			continue
		}
		sum := strings.ToLower(f[0])
		if len(sum) != sha256.Size*2 {
			return "", fmt.Errorf("the %s of Hatchyard %s has a damaged line for %s", releaseSumsFile, version, asset)
		}
		if _, err := hex.DecodeString(sum); err != nil {
			return "", fmt.Errorf("the %s of Hatchyard %s has a damaged line for %s", releaseSumsFile, version, asset)
		}
		if found != "" && found != sum {
			return "", fmt.Errorf("the %s of Hatchyard %s has two different checksums for %s", releaseSumsFile, version, asset)
		}
		found = sum
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("the %s of Hatchyard %s could not be read: %v", releaseSumsFile, version, err)
	}
	if found == "" {
		return "", fmt.Errorf("the %s of Hatchyard %s has no checksum for %s", releaseSumsFile, version, asset)
	}
	return found, nil
}

// downloadRelease writes asset to w, up to maxReleaseBinary bytes, and
// returns its sha256 in hex.
func downloadRelease(ctx context.Context, version, asset string, w io.Writer) (string, error) {
	resp, err := fetchRelease(ctx, version, asset)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, maxReleaseBinary+1))
	if err != nil {
		return "", fmt.Errorf("could not download %s: %v", asset, err)
	}
	if n > maxReleaseBinary {
		return "", fmt.Errorf("%s is bigger than a hatchyard program can be (%d MB), so it was not used", asset, maxReleaseBinary>>20)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// programVersion runs <path> version and returns the first line it prints.
func programVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, releaseVersionTimeout)
	defer cancel()
	out := &cappedBuffer{max: maxVersionOutput}
	if err := agentUpgradeDeps.run(ctx, path, []string{"version"}, childUpgradeEnv(false), out, io.Discard); err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(out.buf.String(), "\n")
	return strings.TrimSpace(first), nil
}

// cappedBuffer keeps the first max bytes written to it.
type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// keepProgram makes backup the file exe is now: a second name for it when
// the file system allows, a copy otherwise. A backup from an earlier run
// is replaced.
func keepProgram(exe, backup string) error {
	if err := os.Remove(backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Link(exe, backup); err == nil {
		return nil
	}
	in, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(backup)
		return err
	}
	return out.Close()
}
