package console

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/deploy"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata")

var goldenInput = userDataInput{
	OrderID:    "0123456789abcdef0123456789abcdef",
	ConsoleURL: "https://console.example.test",
	Token:      "TESTTOKENtesttokenTESTTOKENtesttokenTESTTOK",
	Email:      "buyer@example.test",
	Version:    "v1.2.3",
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
		"step adding_gitea", "hatchyard add gitea || fail",
		"step adding_argocd", "hatchyard add argocd || fail",
		"step adding_jenkins", "hatchyard add jenkins || fail",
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
	got, err := renderUserData(goldenInput)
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
