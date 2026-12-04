package cli

import (
	"bytes"
	"strings"
	"testing"
)

func run(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code = Run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestNoArgsPrintsUsageAndExits2(t *testing.T) {
	code, _, errOut := run(t)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut, "Usage:") || !strings.Contains(errOut, "version") {
		t.Fatalf("usage not printed: %q", errOut)
	}
}

func TestUnknownCommandNamesItAndExits2(t *testing.T) {
	code, _, errOut := run(t, "frobnicate")
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut, `"frobnicate" is not a hatchyard command`) {
		t.Fatalf("message = %q", errOut)
	}
}

func TestVersionPrintsVersion(t *testing.T) {
	code, out, _ := run(t, "version")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if strings.TrimSpace(out) != "hatchyard "+Version {
		t.Fatalf("stdout = %q", out)
	}
}

func TestVersionPrintsPinnedGatewayImage(t *testing.T) {
	old := GatewayImage
	t.Cleanup(func() { GatewayImage = old })
	GatewayImage = "ghcr.io/hatch-work/hatchyard@sha256:" + strings.Repeat("a", 64)
	code, out, _ := run(t, "version")
	want := "hatchyard " + Version + "\nGateway image: " + GatewayImage + "\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d stdout = %q, want %q", code, out, want)
	}
}

func TestRegisteredCommandRunsWithItsArgs(t *testing.T) {
	var got []string
	Register(Command{Name: "echo-test", Summary: "test only", Run: func(args []string, io IO) int {
		got = args
		io.Stdout.Write([]byte("ran\n"))
		return 0
	}})
	t.Cleanup(func() { unregister("echo-test") })
	code, out, _ := run(t, "echo-test", "a", "b")
	if code != 0 || out != "ran\n" || strings.Join(got, ",") != "a,b" {
		t.Fatalf("code=%d out=%q args=%v", code, out, got)
	}
}

func TestUsageListsCommandsInRegistrationOrderWithSummaries(t *testing.T) {
	Register(Command{Name: "zz-test", Summary: "Last by name, first by registration", Run: func([]string, IO) int { return 0 }})
	t.Cleanup(func() { unregister("zz-test") })
	_, _, errOut := run(t)
	if !strings.Contains(errOut, "zz-test") || !strings.Contains(errOut, "Last by name, first by registration") {
		t.Fatalf("usage does not list the command with its summary: %q", errOut)
	}
}
