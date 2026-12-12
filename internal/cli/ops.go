package cli

// hatchyard ops: a Hatchyard site admin's tools, run on their own machine
// (docs/specs/2026-12-12-operations-panel.md, Phase 2).
//
//	hatchyard ops login    signs the command line in to the console
//	hatchyard ops ssh X    opens a root shell on server X
//	hatchyard ops testruns lists the test runs, or shows one run's apps
//	hatchyard ops logout   ends the sign-in
//
// Sign-in is a device sign-in: the console gives a short code, the admin
// enters it at <console>/ops/device in a browser where they are signed
// in, and the command line gets an ops token, good for 8 hours, kept in
// the user's config folder (0600). ops ssh makes a fresh ed25519 key in a
// private temporary folder, has the console sign it for one server for 15
// minutes, and runs the system ssh with it. The server's address comes
// from the console and is passed to ssh, never printed.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const opsUsage = `Usage: hatchyard ops login [--console URL]
       hatchyard ops ssh [--console URL] WORKSPACE-OR-SERVER
       hatchyard ops testruns [--console URL] [--limit N] [RUN-ID]
       hatchyard ops logout

Tools for Hatchyard's site admins, run on your own machine.

  login   signs this command line in to the console: open the address it
          shows, in a browser where you are signed in as a site admin, and
          enter the code. The sign-in lasts 8 hours.
  ssh     opens a root shell on a server Hatchyard runs, named by its
          workspace's name or its id from the Servers page. It signs in
          first when needed. The certificate is good for 15 minutes, for
          that server only; every shell is recorded, and the customer sees
          it in their activity.
  testruns
          lists the newest test runs (10, or --limit up to 50). With a run's
          id, or the start of it, shows that run's apps: what failed, why,
          and the last lines of a failed app's log.
  logout  ends the sign-in.

--console is the console's address, such as https://console.example.com.
It defaults to HATCHYARD_CONSOLE_URL, then to the console last signed in to.
`

func init() {
	Register(Command{Name: "ops", Summary: "Site admin tools: support shells on Hatchyard's servers, test run results", Run: runOps})
}

// opsDeps is how ops reaches the console, waits and runs ssh. Tests
// replace it.
var opsDeps = struct {
	client    *http.Client
	now       func() time.Time
	sleep     func(time.Duration)
	configDir func() (string, error)
	// runSSH runs the system ssh with args, attached to the terminal, and
	// returns its exit code.
	runSSH func(args []string) int
	// allowHTTP lets the console be plain http on 127.0.0.1, for tests.
	allowHTTP bool
}{
	client:    &http.Client{Timeout: 30 * time.Second},
	now:       time.Now,
	sleep:     time.Sleep,
	configDir: os.UserConfigDir,
	runSSH: func(args []string) int {
		cmd := exec.Command("ssh", args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return ee.ExitCode()
			}
			fmt.Fprintf(os.Stderr, "hatchyard: could not run ssh: %v. Install OpenSSH's ssh command and try again.\n", err)
			return 1
		}
		return 0
	},
}

// opsConfig is what the command line keeps between runs.
type opsConfig struct {
	Console   string    `json:"console"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func opsConfigPath() (string, error) {
	dir, err := opsDeps.configDir()
	if err != nil {
		return "", fmt.Errorf("could not find your config folder: %w", err)
	}
	return filepath.Join(dir, "hatchyard", "ops.json"), nil
}

func loadOpsConfig() opsConfig {
	var c opsConfig
	p, err := opsConfigPath()
	if err != nil {
		return c
	}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	return c
}

func saveOpsConfig(c opsConfig) error {
	p, err := opsConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return writeFile0600(p, b)
}

// opsConsole is the console to use: --console, HATCHYARD_CONSOLE_URL, or
// the one saved.
func opsConsole(flagValue string, saved opsConfig) (string, error) {
	raw := flagValue
	if raw == "" {
		raw = os.Getenv("HATCHYARD_CONSOLE_URL")
	}
	if raw == "" {
		raw = saved.Console
	}
	if raw == "" {
		return "", errors.New("name the console with --console https://console.example.com (or set HATCHYARD_CONSOLE_URL)")
	}
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	ok := err == nil && u.Host != "" && u.User == nil && u.RawQuery == "" && (u.Path == "" || u.Path == "/")
	if ok && u.Scheme != "https" {
		ok = opsDeps.allowHTTP && u.Scheme == "http" && u.Hostname() == "127.0.0.1"
	}
	if !ok {
		return "", fmt.Errorf("the console must be an https address such as https://console.example.com, with nothing after the name")
	}
	return u.Scheme + "://" + u.Host, nil
}

func runOps(args []string, io IO) int {
	if len(args) == 0 {
		fmt.Fprint(io.Stderr, opsUsage)
		return 2
	}
	fs := newFlagSet("ops "+args[0], io)
	fs.Usage = func() { fmt.Fprint(io.Stderr, opsUsage) }
	consoleFlag := fs.String("console", "", "")
	limitFlag := fs.Int("limit", 0, "")
	switch args[0] {
	case "login", "ssh", "logout", "testruns":
	default:
		fmt.Fprint(io.Stderr, opsUsage)
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *limitFlag != 0 && args[0] != "testruns" {
		return fail(io, errors.New("--limit is only for ops testruns"))
	}
	saved := loadOpsConfig()
	base, err := opsConsole(*consoleFlag, saved)
	if err != nil {
		return fail(io, err)
	}
	switch args[0] {
	case "login":
		if fs.NArg() != 0 {
			return fail(io, errors.New("ops login takes no names"))
		}
		if _, err := opsLogin(base, io); err != nil {
			return fail(io, err)
		}
		return 0
	case "logout":
		if saved.Token != "" && saved.Console == base {
			req, _ := http.NewRequest(http.MethodPost, base+"/api/ops/logout", nil)
			req.Header.Set("Authorization", "Bearer "+saved.Token)
			if resp, err := opsDeps.client.Do(req); err == nil {
				resp.Body.Close()
			}
		}
		if err := saveOpsConfig(opsConfig{Console: base}); err != nil {
			return fail(io, err)
		}
		fmt.Fprintln(io.Stdout, "Signed out.")
		return 0
	case "testruns":
		if fs.NArg() > 1 {
			return fail(io, errors.New("name at most one run: hatchyard ops testruns [RUN-ID]"))
		}
		return opsTestRuns(base, saved, *limitFlag, fs.Arg(0), io)
	}
	if fs.NArg() != 1 {
		return fail(io, errors.New("name one server: hatchyard ops ssh WORKSPACE-OR-SERVER"))
	}
	return opsSSH(base, saved, fs.Arg(0), io)
}

// opsPost posts body as JSON to the console and decodes a 2xx answer into
// out; any other answer is an opsError.
func opsPost(base, path, token string, body, out any) error {
	b, _ := json.Marshal(body)
	return opsDo(http.MethodPost, base, path, token, b, out)
}

// opsGet asks the console for path and decodes a 2xx answer into out.
func opsGet(base, path, token string, out any) error {
	return opsDo(http.MethodGet, base, path, token, nil, out)
}

// opsAnswerMax is the most of an answer the command line reads.
const opsAnswerMax = 4 << 20

func opsDo(method, base, path, token string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "hatchyard-ops/"+Version)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := opsDeps.client.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach the console: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, opsAnswerMax))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return &opsError{status: resp.StatusCode, msg: e.Error}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return errors.New("the console's answer could not be read")
		}
	}
	return nil
}

type opsError struct {
	status int
	msg    string
}

func (e *opsError) Error() string {
	if e.msg != "" {
		return "the console said: " + e.msg
	}
	return fmt.Sprintf("the console answered HTTP %d", e.status)
}

// opsLogin runs the device sign-in and saves the token.
func opsLogin(base string, io IO) (opsConfig, error) {
	var dev struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		VerifyURL  string `json:"verify_url"`
		Interval   int    `json:"interval"`
		ExpiresIn  int    `json:"expires_in"`
	}
	if err := opsPost(base, "/api/ops/device", "", struct{}{}, &dev); err != nil {
		return opsConfig{}, err
	}
	if !strings.HasPrefix(dev.VerifyURL, base+"/") {
		return opsConfig{}, errors.New("the console sent a sign-in address that is not its own")
	}
	fmt.Fprintf(io.Stdout, "To sign in, open %s in a browser where you are signed in as a site admin, and enter this code:\n\n    %s\n\nWaiting…\n", dev.VerifyURL, dev.UserCode)
	interval := time.Duration(max(dev.Interval, 2)) * time.Second
	until := opsDeps.now().Add(time.Duration(dev.ExpiresIn) * time.Second)
	for opsDeps.now().Before(until) {
		opsDeps.sleep(interval)
		var tok struct {
			Token     string    `json:"token"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		err := opsPost(base, "/api/ops/device/token", "", map[string]string{"device_code": dev.DeviceCode}, &tok)
		var oe *opsError
		switch {
		case err == nil:
			c := opsConfig{Console: base, Token: tok.Token, ExpiresAt: tok.ExpiresAt}
			if err := saveOpsConfig(c); err != nil {
				return opsConfig{}, fmt.Errorf("signed in, but the sign-in could not be saved: %w", err)
			}
			fmt.Fprintf(io.Stdout, "Signed in until %s.\n", tok.ExpiresAt.Local().Format("15:04 on 2 Jan"))
			return c, nil
		case errors.As(err, &oe) && oe.msg == "authorization_pending":
			continue
		case errors.As(err, &oe) && oe.msg == "expired_token":
			return opsConfig{}, errors.New("the code expired before it was entered. Run hatchyard ops login again")
		default:
			return opsConfig{}, err
		}
	}
	return opsConfig{}, errors.New("the code expired before it was entered. Run hatchyard ops login again")
}

type opsCert struct {
	Certificate string `json:"certificate"`
	Address     string `json:"address"`
	HostAlias   string `json:"host_alias"`
	Name        string `json:"name"`
	User        string `json:"user"`
}

var (
	hostAliasRe  = regexp.MustCompile(`^hatchyard-[0-9a-f]{32}$`)
	hostnameSafe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
)

// opsSSH opens a shell on server.
func opsSSH(base string, saved opsConfig, server string, io IO) int {
	c := saved
	if c.Console != base || c.Token == "" || !opsDeps.now().Before(c.ExpiresAt) {
		var err error
		if c, err = opsLogin(base, io); err != nil {
			return fail(io, err)
		}
	}
	dir, err := os.MkdirTemp("", "hatchyard-ops-")
	if err != nil {
		return fail(io, err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o700); err != nil {
		return fail(io, err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fail(io, err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "hatchyard ops")
	if err != nil {
		return fail(io, err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return fail(io, err)
	}
	keyPath, certPath := filepath.Join(dir, "id_ed25519"), filepath.Join(dir, "id_ed25519-cert.pub")
	if err := writeFile0600(keyPath, pem.EncodeToMemory(block)); err != nil {
		return fail(io, err)
	}
	req := map[string]string{"server": server, "public_key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))}
	var cert opsCert
	err = opsPost(base, "/api/ops/ssh-cert", c.Token, req, &cert)
	var oe *opsError
	if errors.As(err, &oe) && oe.status == http.StatusUnauthorized {
		if c, err = opsLogin(base, io); err != nil {
			return fail(io, err)
		}
		err = opsPost(base, "/api/ops/ssh-cert", c.Token, req, &cert)
	}
	if err != nil {
		return fail(io, err)
	}
	if _, perr := netip.ParseAddr(cert.Address); perr != nil && !hostnameSafe.MatchString(cert.Address) {
		return fail(io, errors.New("the console sent an address ssh cannot use"))
	}
	if cert.User != "root" {
		return fail(io, errors.New("the console sent a user this command does not sign in as"))
	}
	if err := writeFile0600(certPath, []byte(cert.Certificate+"\n")); err != nil {
		return fail(io, err)
	}
	// The known hosts name is the server's id, which does not change when
	// its workspace is renamed; the name is only for messages.
	alias := cert.HostAlias
	if !hostAliasRe.MatchString(alias) {
		return fail(io, errors.New("the console sent a server id this command can not use"))
	}
	name := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, cert.Name)
	if name == "" {
		name = alias
	}
	cfgDir, err := opsConfigPath()
	if err != nil {
		return fail(io, err)
	}
	known := filepath.Join(filepath.Dir(cfgDir), "ops_known_hosts")
	fmt.Fprintf(io.Stdout, "Opening a root shell on %s. The certificate is good for 15 minutes, from this machine only; a shell opened in that time stays open.\n", name)
	code := opsDeps.runSSH([]string{
		"-i", keyPath,
		"-o", "CertificateFile=" + certPath,
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityAgent=none",
		"-o", "HostKeyAlias=" + alias,
		"-o", "UserKnownHostsFile=" + known,
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "LogLevel=QUIET",
		"-l", "root",
		"--", cert.Address,
	})
	if code == 255 {
		fmt.Fprintf(io.Stderr, "hatchyard: the shell on %s could not be opened. The server may be off or not reachable, may not trust the console's certificates yet (it learns them at its next check-in), or its host key changed since the last shell (then remove the line for %s from %s). Check the server on the Servers page.\n", name, alias, known)
	}
	return code
}
