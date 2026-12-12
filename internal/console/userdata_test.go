package console

import (
	"bytes"
	"flag"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/deploy"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata")

var goldenInput = userDataInput{
	OrderID:    "0123456789abcdef0123456789abcdef",
	ConsoleURL: "https://console.example.test",
	Token:      "TESTTOKENtesttokenTESTTOKENtesttokenTESTTOK",
	Email:      "buyer@example.test",
	Version:    "v1.2.3",
	Domain:     "acme.example.com",
}

// The first-boot script, with the embedded install.sh replaced by a marker
// so a change to install.sh alone does not move the golden file.
func TestUserDataGolden(t *testing.T) {
	got, err := renderUserData(goldenInput)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, deploy.InstallScript) {
		t.Fatal("the script does not carry install.sh byte for byte")
	}
	got = strings.Replace(got, deploy.InstallScript, "(deploy/install.sh)\n", 1)
	golden := filepath.Join("testdata", "userdata.golden")
	if *updateGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/console -run TestUserDataGolden -update to make it)", err)
	}
	if got != strings.ReplaceAll(string(want), "\r\n", "\n") {
		t.Fatalf("the first-boot script changed; if that is intended, run with -update and review the diff.\n%s", got)
	}
}

func TestUserDataSteps(t *testing.T) {
	got, err := renderUserData(goldenInput)
	if err != nil {
		t.Fatal(err)
	}
	// Every step the script reports is one the console knows, and the order
	// is the one the spec gives.
	last := -1
	for _, want := range []string{
		"step booting",
		"169.254.169.254/metadata/v1/interfaces/public/0/ipv4/address",
		"step installing_hatchyard",
		`HATCHYARD_VERSION='v1.2.3' sh /root/hatchyard-install.sh --domain "$DOMAIN" --email "$EMAIL"`,
		"step starting_agent", "hatchyard agent install || fail",
		"step registering", "/etc/hatchyard/operator.key", "post /api/register)",
	} {
		i := strings.Index(got, want)
		if i < 0 {
			t.Fatalf("the script lacks %q", want)
		}
		if i < last {
			t.Fatalf("%q is out of order", want)
		}
		last = i
	}
	// No building block is installed up front: Deploy installs the ones a
	// setup needs, when it is deployed.
	if strings.Contains(got, "hatchyard add") || strings.Contains(got, "step adding_") {
		t.Fatal("the first-boot script installs building blocks up front")
	}
	for _, line := range strings.Split(got, "\n") {
		if name, ok := strings.CutPrefix(line, "step "); ok {
			if _, known := stepLabel(name); !known {
				t.Errorf("the script reports step %q, which the console does not know", name)
			}
		}
	}
	// The key and token go in a body read from stdin, never on a command line.
	own := strings.Replace(got, deploy.InstallScript, "", 1)
	if strings.Contains(own, "--data \"") || strings.Contains(own, "-d \"") || strings.Count(own, "--data-binary @-") != 1 {
		t.Fatal("the script puts a body on curl's command line")
	}
	// No version pin for a development console.
	in := goldenInput
	in.Version = ""
	dev, err := renderUserData(in)
	if err != nil || strings.Contains(dev, "HATCHYARD_VERSION=") {
		t.Fatalf("dev build: %v", err)
	}
}

func TestUserDataRefusesUnsafeValues(t *testing.T) {
	for name, mut := range map[string]func(*userDataInput){
		"order id":         func(in *userDataInput) { in.OrderID = "x" },
		"console quote":    func(in *userDataInput) { in.ConsoleURL = "https://console.example.test/'$(reboot)'" },
		"console http":     func(in *userDataInput) { in.ConsoleURL = "http://console.example.test" },
		"token":            func(in *userDataInput) { in.Token = strings.Repeat("'", 43) },
		"email quote":      func(in *userDataInput) { in.Email = "o'brien@example.test" },
		"email command":    func(in *userDataInput) { in.Email = "$(reboot)@example.test" },
		"email newline":    func(in *userDataInput) { in.Email = "a@example.test\nreboot" },
		"version":          func(in *userDataInput) { in.Version = "v1.2.3'; reboot" },
		"version is a ref": func(in *userDataInput) { in.Version = "main" },
		"dirty build":      func(in *userDataInput) { in.Version = "v1.2.3-dirty" },
	} {
		in := goldenInput
		mut(&in)
		if _, err := renderUserData(in); err == nil {
			t.Errorf("%s: an unsafe value was accepted", name)
		}
	}
	if pinnedVersion("dev") != "" || pinnedVersion("v0.4.1") != "v0.4.1" || pinnedVersion("v0.4.1-rc.2") != "v0.4.1-rc.2" ||
		pinnedVersion("v0.4.1-3-gabc1234") != "" || pinnedVersion("v0.4.1-dirty") != "" {
		t.Fatal("pinnedVersion")
	}
}

// The script parses as a POSIX shell script, where a shell is at hand.
func TestUserDataIsValidShell(t *testing.T) {
	all, err := renderUserData(goldenInput)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) > 60<<10 {
		t.Fatalf("the user data is %d bytes; DigitalOcean takes at most 64 KiB", len(all))
	}
	got, err := renderFirstBootScript(goldenInput)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	path := filepath.Join(t.TempDir(), "userdata.sh")
	if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(sh, "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	if len(got) > 60<<10 {
		t.Fatalf("the script is %d bytes; DigitalOcean takes at most 64 KiB of user data", len(got))
	}
}

const testDSN = "https://abc123@o1.ingest.example.com/42"

// With a DSN the gateway's install (hatchyard up, through install.sh) and
// the agent's install both get it in their environment; without one the
// script never mentions it.
func TestUserDataSentryDSN(t *testing.T) {
	plain, err := renderUserData(goldenInput)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "SENTRY") {
		t.Fatal("the script mentions Sentry without a DSN")
	}
	in := goldenInput
	in.SentryDSN = testDSN
	got, err := renderUserData(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"HATCHYARD_VERSION='v1.2.3' HATCHYARD_SENTRY_DSN='" + testDSN + "' sh /root/hatchyard-install.sh",
		"HATCHYARD_SENTRY_DSN='" + testDSN + "' /usr/local/bin/hatchyard agent install",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the script lacks %q", want)
		}
	}
	if n := strings.Count(got, testDSN); n != 2 {
		t.Errorf("the DSN appears %d times, want 2 (gateway install, agent install)", n)
	}
	// Nothing else in the script changed.
	if strings.Replace(strings.Replace(got, "HATCHYARD_SENTRY_DSN='"+testDSN+"' ", "", 2), "\r", "", -1) != plain {
		t.Error("the DSN changed more than the two commands")
	}
}

func TestUserDataRefusesUnsafeDSN(t *testing.T) {
	for _, dsn := range []string{
		"http://abc@o1.ingest.example.com/42",
		"https://abc@o1.ingest.example.com/42\nrm -rf /",
		"https://abc@o1.ingest.example.com/42'; touch /x; '",
		`https://abc@o1.ingest.example.com/4\2`,
		"https://abc@o1.ingest.example.com/$(id)",
		"https://abc@o1.ingest.example.com/`id`",
		"https://abc@o1.ingest.example.com/4 2",
		"https://abc@o1.ingest.example.com/" + strings.Repeat("1", 512),
	} {
		in := goldenInput
		in.SentryDSN = dsn
		if _, err := renderUserData(in); err == nil {
			t.Errorf("accepted %q", dsn)
		} else if strings.Contains(err.Error(), "abc") {
			t.Errorf("the error repeats the DSN: %v", err)
		}
	}
}

func TestConsoleRefusesUnsafeDSN(t *testing.T) {
	e := newInstallEnv(t)
	_, err := New(Config{Store: e.store, Sealer: e.srv.sealer, PublicURL: testPublicURL, SentryDSN: "http://abc@o1.ingest.example.com/42"})
	if err == nil || strings.Contains(err.Error(), "abc") || !strings.Contains(err.Error(), "HATCHYARD_SENTRY_DSN") {
		t.Fatalf("error: %v", err)
	}
}

// The console's own DSN never reaches a server it orders. A server reports
// only to a DSN its customer gives on the order form; that DSN goes into the
// user data alone and is never shown again, logged or stored.
func TestOrderSentryDSNIsTheCustomersOnly(t *testing.T) {
	// The console has its own DSN, set the way a deploy sets it.
	const consoleDSN = "https://console999@o9.ingest.example.com/9"
	t.Setenv("HATCHYARD_SENTRY_DSN", consoleDSN)
	e := newOrderEnvWithDSN(t, consoleDSN)
	var logs bytes.Buffer
	e.srv.log = slog.New(slog.NewJSONHandler(&logs, nil))
	b, _ := e.signedInSiteAdmin("buyer@example.test", "192.0.2.70")

	page := b.do("GET", "/servers/new", nil)
	if page.Code != 200 || !strings.Contains(page.Body.String(), `name="sentry_dsn"`) {
		t.Fatalf("order page: %d, DSN field missing", page.Code)
	}
	b.mustOrder("Plain")
	if ud := e.do.created[0].UserData; strings.Contains(ud, "SENTRY") || strings.Contains(ud, "console999") {
		t.Fatal("an order without a customer DSN mentions Sentry")
	}

	tok := b.csrf("/servers/new")
	rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {b.ownTeamOption()}, "name": {"Reporting"}, "sentry_dsn": {" " + testDSN + " "}})
	m := orderLink.FindStringSubmatch(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || m == nil {
		t.Fatalf("order with a DSN: %d", rec.Code)
	}
	ud := e.do.created[1].UserData
	if !strings.Contains(ud, "HATCHYARD_SENTRY_DSN='"+testDSN+"'") || strings.Contains(ud, "console999") {
		t.Fatal("the order's user data does not carry the customer's DSN alone")
	}

	for _, bad := range []string{"http://abc123@o1.ingest.example.com/42", "https://abc123@o1.example.com/42'; rm -rf /", "not a dsn"} {
		tok := b.csrf("/servers/new")
		rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {b.ownTeamOption()}, "name": {"Bad"}, "sentry_dsn": {bad}})
		if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "abc123") {
			t.Fatalf("bad DSN %q: %d", bad, rec.Code)
		}
	}
	if len(e.do.created) != 2 {
		t.Fatalf("%d droplets, want 2: a bad DSN ordered a server", len(e.do.created))
	}

	for _, p := range []string{"/servers", "/servers/" + m[1], "/servers/new"} {
		if r := b.do("GET", p, nil); strings.Contains(r.Body.String(), "abc123") {
			t.Fatalf("%s shows the DSN", p)
		}
	}
	if strings.Contains(logs.String(), "abc123") {
		t.Fatal("the DSN is logged")
	}
	if strings.Contains(dbSnapshot(t, e.store.db), "abc123") {
		t.Fatal("the DSN is stored in the database")
	}
}

// The user data is a MIME multipart in the shape cloud-init reads: first a
// cloud-config that turns SSH passwords off and locks root's password,
// then the first-boot script, byte for byte.
func TestUserDataTurnsSSHPasswordsOff(t *testing.T) {
	all, err := renderUserData(goldenInput)
	if err != nil {
		t.Fatal(err)
	}
	script, err := renderFirstBootScript(goldenInput)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(strings.NewReader(all))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" {
		t.Fatalf("content type %q: %v", mt, err)
	}
	r := multipart.NewReader(msg.Body, params["boundary"])
	var types, bodies []string
	for {
		p, err := r.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(p)
		if err != nil {
			t.Fatal(err)
		}
		if p.Header.Get("Content-Transfer-Encoding") != "7bit" {
			t.Fatal("a part is not 7-bit text")
		}
		pt, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		types = append(types, pt)
		bodies = append(bodies, string(b))
	}
	if strings.Join(types, ",") != "text/cloud-config,text/x-shellscript" {
		t.Fatalf("parts %v", types)
	}
	if bodies[1] != script {
		t.Fatal("the shell script part is not the first-boot script byte for byte")
	}
	if !strings.HasPrefix(bodies[0], "#cloud-config\n") {
		t.Fatal("the cloud-config part does not start with #cloud-config")
	}
	var cfg struct {
		SSHPwauth   *bool `yaml:"ssh_pwauth"`
		DisableRoot *bool `yaml:"disable_root"`
		Chpasswd    struct {
			Expire *bool `yaml:"expire"`
		} `yaml:"chpasswd"`
		WriteFiles []struct {
			Path, Owner, Permissions, Content string
		} `yaml:"write_files"`
		Runcmd [][]string `yaml:"runcmd"`
	}
	if err := yaml.Unmarshal([]byte(bodies[0]), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.SSHPwauth == nil || *cfg.SSHPwauth || cfg.DisableRoot == nil || *cfg.DisableRoot ||
		cfg.Chpasswd.Expire == nil || *cfg.Chpasswd.Expire {
		t.Fatalf("cloud-config settings: %s", bodies[0])
	}
	if len(cfg.WriteFiles) != 1 || cfg.WriteFiles[0].Path != deploy.SSHNoPasswordsPath || cfg.WriteFiles[0].Content != deploy.SSHNoPasswords ||
		cfg.WriteFiles[0].Owner != "root:root" || cfg.WriteFiles[0].Permissions != "0644" {
		t.Fatalf("write_files: %+v", cfg.WriteFiles)
	}
	if len(cfg.Runcmd) != 1 || strings.Join(cfg.Runcmd[0], " ") != "passwd -l root" {
		t.Fatalf("runcmd: %v", cfg.Runcmd)
	}
	// The script writes the same drop-in at its top, before anything else
	// runs, locks root's password and reloads sshd.
	head, _, ok := strings.Cut(script, "LOG=/var/log/hatchyard-order.log")
	if !ok {
		t.Fatal("the script lost its log")
	}
	for _, want := range []string{
		"cat >" + deploy.SSHNoPasswordsPath + " <<'" + sshConfEnd + "'\n" + deploy.SSHNoPasswords + sshConfEnd + "\n",
		"passwd -l root", `chage --lastday "$(date -u +%Y-%m-%d)" --maxdays -1 root`, "sshd -t", "systemctl reload ssh.service", "systemctl restart ssh.socket",
	} {
		if !strings.Contains(head, want) {
			t.Errorf("the script's top lacks %q", want)
		}
	}
	for _, want := range []string{"PasswordAuthentication no\n", "KbdInteractiveAuthentication no\n", "PermitRootLogin prohibit-password\n"} {
		if !strings.Contains(deploy.SSHNoPasswords, want) {
			t.Errorf("the drop-in lacks %q", want)
		}
	}
}

// A script holding the boundary, or a byte that is not plain ASCII, is
// refused rather than sent in a user data cloud-init would split wrongly.
func TestWrapUserDataRefuses(t *testing.T) {
	for _, s := range []string{"#!/bin/sh\necho --" + userDataBoundary + "\n", "#!/bin/sh\necho caf\xc3\xa9\n", "#!/bin/sh\r\n"} {
		if _, err := wrapUserData(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
	got, err := wrapUserData("#!/bin/sh\necho hi")
	if err != nil || !strings.Contains(got, "\n\n#!/bin/sh\necho hi\n\n--"+userDataBoundary+"--\n") {
		t.Fatalf("a script without a last line break: %v\n%s", err, got)
	}
}
