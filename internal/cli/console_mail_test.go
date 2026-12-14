package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/mail/mailtest"
)

// A fake password in a test shape, never a real one.
const fakeSMTPPassword = "smtp-pass-envexample"

// startupMailLog runs startupMail and returns the sender, the error and
// what it logged.
func startupMailLog(t *testing.T) (mail.Sender, error, string) {
	t.Helper()
	var buf bytes.Buffer
	m, err := startupMail(slog.New(slog.NewTextHandler(&buf, nil)))
	return m, err, buf.String()
}

// Every incomplete or wrong mail setup starts with mail off and one Warn
// line naming the setting, never a value.
func TestConsoleStartsWithMailOffWhenMailIsIncomplete(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string // the setting the warning names
	}{
		{"user only", map[string]string{"HATCHYARD_CONSOLE_SMTP_USER": "smtp-login"}, "HATCHYARD_CONSOLE_SMTP_PASSWORD"},
		{"password only", map[string]string{"HATCHYARD_CONSOLE_SMTP_PASSWORD": fakeSMTPPassword}, "HATCHYARD_CONSOLE_SMTP_USER"},
		{"password file only", map[string]string{"HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE": "PWFILE"}, "HATCHYARD_CONSOLE_SMTP_USER"},
		{"host only", map[string]string{"HATCHYARD_CONSOLE_SMTP_HOST": "smtp.example.com"}, "HATCHYARD_CONSOLE_SMTP_HOST"},
		{"port only", map[string]string{"HATCHYARD_CONSOLE_SMTP_PORT": "465"}, "HATCHYARD_CONSOLE_SMTP_PORT"},
		{"region only", map[string]string{"HATCHYARD_CONSOLE_SMTP_REGION": "eu-west-1"}, "HATCHYARD_CONSOLE_SMTP_REGION"},
		{"from only", map[string]string{"HATCHYARD_CONSOLE_SMTP_FROM": "noreply@example.com"}, "HATCHYARD_CONSOLE_SMTP_FROM"},
		{"host and user", map[string]string{"HATCHYARD_CONSOLE_SMTP_HOST": "smtp.example.com", "HATCHYARD_CONSOLE_SMTP_USER": "smtp-login"}, "HATCHYARD_CONSOLE_SMTP_PASSWORD"},
		{"bad port", map[string]string{"HATCHYARD_CONSOLE_SMTP_USER": "smtp-login", "HATCHYARD_CONSOLE_SMTP_PASSWORD": fakeSMTPPassword, "HATCHYARD_CONSOLE_SMTP_PORT": "abc"}, "HATCHYARD_CONSOLE_SMTP_PORT"},
		{"bad region", map[string]string{"HATCHYARD_CONSOLE_SMTP_USER": "smtp-login", "HATCHYARD_CONSOLE_SMTP_PASSWORD": fakeSMTPPassword, "HATCHYARD_CONSOLE_SMTP_REGION": "US East"}, "HATCHYARD_CONSOLE_SMTP_REGION"},
		{"bad sender", map[string]string{"HATCHYARD_CONSOLE_SMTP_USER": "smtp-login", "HATCHYARD_CONSOLE_SMTP_PASSWORD": fakeSMTPPassword, "HATCHYARD_CONSOLE_SMTP_FROM": "nope"}, "HATCHYARD_CONSOLE_SMTP_FROM"},
		{"missing password file", map[string]string{"HATCHYARD_CONSOLE_SMTP_USER": "smtp-login", "HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE": "ABSENT"}, "does not exist"},
		{"password of two lines", map[string]string{"HATCHYARD_CONSOLE_SMTP_USER": "smtp-login", "HATCHYARD_CONSOLE_SMTP_PASSWORD": "line-one\nline-two"}, "HATCHYARD_CONSOLE_SMTP_PASSWORD"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := consoleEnv(t)
			pwFile := filepath.Join(dir, "smtp-pw")
			if err := os.WriteFile(pwFile, []byte(fakeSMTPPassword+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for k, v := range c.env {
				v = strings.NewReplacer("PWFILE", pwFile, "ABSENT", filepath.Join(dir, "absent")).Replace(v)
				t.Setenv(k, v)
			}
			m, err, logged := startupMailLog(t)
			if err != nil || m != nil {
				t.Fatalf("start-up stopped or mail on: %v %v", m, err)
			}
			if strings.Count(logged, "level=WARN") != 1 || !strings.Contains(logged, "mail is off") || !strings.Contains(logged, c.want) || !strings.Contains(logged, "outbox") {
				t.Fatalf("log = %q", logged)
			}
			for _, v := range []string{fakeSMTPPassword, "line-one", "line-two"} {
				if strings.Contains(logged, v) {
					t.Fatalf("the log holds the password: %q", logged)
				}
			}
		})
	}
	// Nothing set: mail off, and nothing logged.
	consoleEnv(t)
	if m, err, logged := startupMailLog(t); m != nil || err != nil || logged != "" {
		t.Fatalf("nothing set: %v %v %q", m, err, logged)
	}
}

// Two mistakes still stop the console: both password settings, and a
// password file every user can read.
func TestConsoleStopsOnMailMistakes(t *testing.T) {
	dir := consoleEnv(t)
	pwFile := filepath.Join(dir, "smtp-pw")
	if err := os.WriteFile(pwFile, []byte(fakeSMTPPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HATCHYARD_CONSOLE_SMTP_USER", "smtp-login")
	t.Setenv("HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE", pwFile)
	t.Setenv("HATCHYARD_CONSOLE_SMTP_PASSWORD", fakeSMTPPassword)
	_, err, _ := startupMailLog(t)
	if err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE and HATCHYARD_CONSOLE_SMTP_PASSWORD are both set") || strings.Contains(err.Error(), fakeSMTPPassword) {
		t.Fatalf("both: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "are both set") || strings.Contains(stdout.String()+stderr.String(), fakeSMTPPassword) {
		t.Fatalf("console with both: exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "console.db")); !os.IsNotExist(err) {
		t.Fatal("the database was created")
	}

	if runtime.GOOS == "windows" {
		return
	}
	t.Setenv("HATCHYARD_CONSOLE_SMTP_PASSWORD", "")
	if err := os.Chmod(pwFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err, _ := startupMailLog(t); err == nil || !strings.Contains(err.Error(), "every user") {
		t.Fatalf("world-readable named file: %v", err)
	}
	// The default file too, with only a user set.
	t.Setenv("HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE", "")
	t.Setenv("HATCHYARD_CONSOLE_SMTP_USER", "")
	def := writeSecret(t, dir, "smtp-password", fakeSMTPPassword)
	if err := os.Chmod(def, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err, _ := startupMailLog(t); err == nil || !strings.Contains(err.Error(), "every user") || strings.Contains(err.Error(), fakeSMTPPassword) {
		t.Fatalf("world-readable default file: %v", err)
	}
}

// The console really starts and serves with mail half set up.
func TestConsoleServesWithMailHalfSetUp(t *testing.T) {
	consoleEnv(t)
	t.Setenv("HATCHYARD_CONSOLE_SMTP_USER", "smtp-login")
	addr := freePort(t)
	t.Setenv("HATCHYARD_CONSOLE_LISTEN", addr)
	stderr := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runConsoleContext(ctx, nil, IO{Stdout: io.Discard, Stderr: stderr}) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the console did not stop")
		}
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("healthz: %v (stderr %q)", err, stderr.String())
		}
		select {
		case code := <-done:
			done <- code
			t.Fatalf("the console exited with %d (stderr %q)", code, stderr.String())
		case <-time.After(50 * time.Millisecond):
		}
	}
	out := stderr.String()
	if !strings.Contains(out, "mail is off") || !strings.Contains(out, "HATCHYARD_CONSOLE_SMTP_PASSWORD") || !strings.Contains(out, "features on: none") {
		t.Fatalf("stderr = %q", out)
	}
}

// mailTestEnv points the console's mail settings at a fake server, with the
// password in HATCHYARD_CONSOLE_SMTP_PASSWORD, and trusts its certificate.
func mailTestEnv(t *testing.T, mode mailtest.Mode) *mailtest.Server {
	t.Helper()
	consoleEnv(t)
	s := mailtest.Start(t, mailtest.Options{Mode: mode, User: "smtp-login", Password: fakeSMTPPassword})
	t.Setenv("HATCHYARD_CONSOLE_SMTP_HOST", s.Host())
	t.Setenv("HATCHYARD_CONSOLE_SMTP_PORT", s.Port())
	t.Setenv("HATCHYARD_CONSOLE_SMTP_USER", "smtp-login")
	t.Setenv("HATCHYARD_CONSOLE_SMTP_PASSWORD", fakeSMTPPassword)
	t.Setenv("HATCHYARD_CONSOLE_SMTP_FROM", "console@example.test")
	old := mailTestAdjust
	// The fake listens on a random port, so implicit TLS cannot be chosen
	// by port 465 here: set it the way port 465 would.
	mailTestAdjust = func(c *mail.Config) {
		c.TLSConfig = &tls.Config{RootCAs: s.RootCAs()}
		c.ImplicitTLS = mode == mailtest.Implicit
		c.Timeout = 5 * time.Second
	}
	t.Cleanup(func() { mailTestAdjust = old })
	return s
}

func TestMailTestSends(t *testing.T) {
	for name, mode := range map[string]mailtest.Mode{"starttls": mailtest.StartTLS, "implicit": mailtest.Implicit} {
		t.Run(name, func(t *testing.T) {
			s := mailTestEnv(t, mode)
			code, out, stderr := runCLI("console", "mail-test", "--to", "person@example.com")
			want := "Sent to person@example.com through " + s.Host() + ":" + s.Port() + ".\n"
			if code != 0 || out != want {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
			if strings.Contains(out+stderr, fakeSMTPPassword) {
				t.Fatal("the password was printed")
			}
			msgs := s.Messages()
			if len(msgs) != 1 || msgs[0].From != "console@example.test" || len(msgs[0].To) != 1 || msgs[0].To[0] != "person@example.com" || msgs[0].User != "smtp-login" ||
				!strings.Contains(msgs[0].Data, "Subject: Hatchyard console mail test") {
				t.Fatalf("messages = %+v", msgs)
			}
		})
	}
}

func TestMailTestRefuses(t *testing.T) {
	s := mailTestEnv(t, mailtest.StartTLS)
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"no --to", nil, "--to person@example.com"},
		{"empty --to", []string{"--to", " "}, "--to person@example.com"},
		{"not an address", []string{"--to", "nobody"}, "one plain email address"},
		{"two addresses", []string{"--to", "a@example.com, b@example.com"}, "one plain email address"},
		{"a header", []string{"--to", "a@example.com\r\nBcc: b@example.com"}, "one plain email address"},
		{"an argument", []string{"--to", "a@example.com", "extra"}, "takes only --to"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out, stderr := runCLI(append([]string{"console", "mail-test"}, c.args...)...)
			if code != 1 || !strings.Contains(stderr, c.want) {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
	if n := len(s.Messages()); n != 0 {
		t.Fatalf("%d messages sent", n)
	}

	// A wrong password: a plain reason naming the settings, never a value.
	t.Setenv("HATCHYARD_CONSOLE_SMTP_PASSWORD", "wrong-pass-envexample")
	code, out, stderr := runCLI("console", "mail-test", "--to", "person@example.com")
	if code != 1 || !strings.Contains(stderr, "the test email was not sent through "+s.Host()+":"+s.Port()) || !strings.Contains(stderr, "HATCHYARD_CONSOLE_SMTP_PASSWORD") ||
		strings.Contains(out+stderr, "wrong-pass-envexample") || strings.Contains(out+stderr, fakeSMTPPassword) {
		t.Fatalf("wrong password: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}

	// Mail half set up: the same reason the console logs.
	t.Setenv("HATCHYARD_CONSOLE_SMTP_PASSWORD", "")
	code, _, stderr = runCLI("console", "mail-test", "--to", "person@example.com")
	if code != 1 || !strings.Contains(stderr, "mail is half set up") || !strings.Contains(stderr, "HATCHYARD_CONSOLE_SMTP_PASSWORD") {
		t.Fatalf("half set up: exit=%d stderr=%q", code, stderr)
	}
	// Mail not set up at all.
	for _, k := range []string{"HATCHYARD_CONSOLE_SMTP_HOST", "HATCHYARD_CONSOLE_SMTP_PORT", "HATCHYARD_CONSOLE_SMTP_USER", "HATCHYARD_CONSOLE_SMTP_FROM"} {
		t.Setenv(k, "")
	}
	code, _, stderr = runCLI("console", "mail-test", "--to", "person@example.com")
	if code != 1 || !strings.Contains(stderr, "mail is not set up") || !strings.Contains(stderr, "HATCHYARD_CONSOLE_SMTP_USER") {
		t.Fatalf("not set up: exit=%d stderr=%q", code, stderr)
	}
}
