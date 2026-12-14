package mail_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	netmail "net/mail"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/mail/mailtest"
)

const secretBody = "SECRET-BODY-TEXT-9f3a one-time link"

func cfgFor(s *mailtest.Server, implicit bool) mail.Config {
	return mail.Config{
		Host: s.Host(), Port: s.Port(), User: s.User(), Password: mail.NewSecret(s.Password()),
		From: "console@example.com", ImplicitTLS: implicit,
		TLSConfig: &tls.Config{RootCAs: s.RootCAs()},
		Timeout:   5 * time.Second,
	}
}

func parse(t *testing.T, data string) *netmail.Message {
	t.Helper()
	m, err := netmail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return m
}

func TestSTARTTLSHappyPath(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{Mode: mailtest.StartTLS})
	err := mail.New(cfgFor(s, false)).Send(context.Background(), mail.Message{
		To: "person@example.com", Subject: "Réinitialiser le mot de passe", Text: "Hello\nthere. " + secretBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := s.Messages()
	if len(got) != 1 || got[0].User != "user" || got[0].From != "console@example.com" || got[0].To[0] != "person@example.com" {
		t.Fatalf("unexpected capture: %+v", got)
	}
	m := parse(t, got[0].Data)
	for _, h := range []string{"Date", "Message-Id", "Mime-Version", "To", "From"} {
		if m.Header.Get(h) == "" {
			t.Errorf("missing header %s", h)
		}
	}
	subj, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if err != nil || subj != "Réinitialiser le mot de passe" {
		t.Errorf("subject = %q, %v", subj, err)
	}
	body, _ := io.ReadAll(quotedprintable.NewReader(m.Body))
	if !strings.Contains(string(body), "Hello\r\nthere. "+secretBody) {
		t.Errorf("body = %q", body)
	}
}

func TestImplicitTLS(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{Mode: mailtest.Implicit})
	err := mail.New(cfgFor(s, true)).Send(context.Background(), mail.Message{To: "person@example.com", Subject: "Hi", Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Messages()) != 1 {
		t.Fatal("message not delivered")
	}
}

func TestRefusesWithoutSTARTTLS(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{Mode: mailtest.NoTLS, Password: "hunter2-test"})
	err := mail.New(cfgFor(s, false)).Send(context.Background(), mail.Message{To: "person@example.com", Subject: "Hi", Text: secretBody})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("want STARTTLS refusal, got %v", err)
	}
	if s.AuthAttempts() != 0 || len(s.Messages()) != 0 {
		t.Fatalf("auth attempts %d, messages %d", s.AuthAttempts(), len(s.Messages()))
	}
	if strings.Contains(err.Error(), secretBody) || strings.Contains(err.Error(), s.Password()) {
		t.Errorf("error leaks: %v", err)
	}
}

func TestUntrustedCertificateRefused(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{Mode: mailtest.StartTLS})
	c := cfgFor(s, false)
	c.TLSConfig = nil // system roots do not trust the test certificate
	err := mail.New(c).Send(context.Background(), mail.Message{To: "person@example.com", Subject: "Hi", Text: "x"})
	if err == nil || s.AuthAttempts() != 0 {
		t.Fatalf("want refusal before auth, got %v (auth %d)", err, s.AuthAttempts())
	}
}

func TestWrongPassword(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{})
	c := cfgFor(s, false)
	c.Password = mail.NewSecret("wrong-password-value")
	err := mail.New(c).Send(context.Background(), mail.Message{To: "person@example.com", Subject: "Hi", Text: secretBody})
	if err == nil || strings.Contains(err.Error(), c.Password.Reveal()) || strings.Contains(err.Error(), secretBody) {
		t.Fatalf("want login failure without secrets, got %v", err)
	}
}

func TestHeaderInjectionRejected(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{})
	snd := mail.New(cfgFor(s, false))
	for name, m := range map[string]mail.Message{
		"to lf":         {To: "a@example.com\nBcc: b@example.com", Subject: "s", Text: "x"},
		"to cr":         {To: "a@example.com\rBcc: b@example.com", Subject: "s", Text: "x"},
		"subject lf":    {To: "a@example.com", Subject: "s\r\nBcc: b@example.com", Text: "x"},
		"two":           {To: "a@example.com, b@example.com", Subject: "s", Text: "x"},
		"bad":           {To: "not an address", Subject: "s", Text: "x"},
		"quoted params": {To: `"a> NOTIFY=SUCCESS ORCPT=rfc822;x"@example.com`, Subject: "s", Text: "x"},
		"quoted comma":  {To: `"a,b"@example.com`, Subject: "s", Text: "x"},
		"space":         {To: `"a b"@example.com`, Subject: "s", Text: "x"},
		"non-ascii":     {To: "ü@example.com", Subject: "s", Text: "x"},
		"display name":  {To: "Name <a@example.com>", Subject: "s", Text: "x"},
		"long subject":  {To: "a@example.com", Subject: strings.Repeat("é", 201), Text: "x"},
		"no text":       {To: "a@example.com", Subject: "s"},
	} {
		if err := snd.Send(context.Background(), m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := cfgFor(s, false)
	c.From = "console@example.com\nBcc: b@example.com"
	if err := mail.New(c).Send(context.Background(), mail.Message{To: "a@example.com", Subject: "s", Text: "x"}); err == nil {
		t.Error("from: accepted")
	}
	if len(s.Commands()) != 0 {
		t.Errorf("server was contacted: %v", s.Commands())
	}
}

func TestMultipartAlternative(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{})
	err := mail.New(cfgFor(s, false)).Send(context.Background(), mail.Message{
		To: "person@example.com", Subject: "Hi", Text: "plain ünï text\n.dot line", HTML: "<p>html ünï <b>text</b></p>",
	})
	if err != nil {
		t.Fatal(err)
	}
	m := parse(t, s.Messages()[0].Data)
	mt, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/alternative" {
		t.Fatalf("content type %q %v", mt, err)
	}
	mr := multipart.NewReader(m.Body, params["boundary"])
	var types, bodies []string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(p) // multipart reader decodes quoted-printable
		pt, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		types = append(types, pt)
		bodies = append(bodies, string(b))
	}
	if len(types) != 2 || types[0] != "text/plain" || types[1] != "text/html" {
		t.Fatalf("parts %v", types)
	}
	if bodies[0] != "plain ünï text\r\n.dot line" || bodies[1] != "<p>html ünï <b>text</b></p>" {
		t.Errorf("bodies %q", bodies)
	}
}

func TestTimeoutRespected(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{Mode: mailtest.Stall})
	c := cfgFor(s, false)
	c.Timeout = 300 * time.Millisecond
	start := time.Now()
	err := mail.New(c).Send(context.Background(), mail.Message{To: "a@example.com", Subject: "s", Text: secretBody})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline error, got %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %s", d)
	}
	// implicit TLS handshake stalls too
	c.ImplicitTLS = true
	if err := mail.New(c).Send(context.Background(), mail.Message{To: "a@example.com", Subject: "s", Text: "x"}); err == nil {
		t.Error("implicit stall: want error")
	}
}

func TestContextCancel(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{Mode: mailtest.Stall})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	err := mail.New(cfgFor(s, false)).Send(ctx, mail.Message{To: "a@example.com", Subject: "s", Text: "x"})
	if !errors.Is(err, context.Canceled) || time.Since(start) > 3*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}

func TestConfigFromEnv(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "smtp-password")
	if err := os.WriteFile(pwFile, []byte("s3cret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	full := map[string]string{
		mail.EnvHost: "smtp.example.com", mail.EnvPort: "465", mail.EnvUser: "console",
		mail.EnvPasswordFile: pwFile, mail.EnvFrom: "console@example.com",
	}
	get := func(env map[string]string) func(string) string { return func(k string) string { return env[k] } }

	cfg, on, err := mail.ConfigFromEnv(get(full), "")
	if err != nil || !on || cfg.Password.Reveal() != "s3cret-value" || !cfg.ImplicitTLS || cfg.Host != "smtp.example.com" {
		t.Fatalf("full: %+v %v %v", cfg, on, err)
	}
	if s := cfg.String(); strings.Contains(s, "s3cret") {
		t.Errorf("String leaks password: %s", s)
	}
	full587 := map[string]string{}
	for k, v := range full {
		full587[k] = v
	}
	full587[mail.EnvPort] = "587"
	if cfg, _, _ := mail.ConfigFromEnv(get(full587), ""); cfg.ImplicitTLS {
		t.Error("587 should use STARTTLS")
	}

	if _, on, err := mail.ConfigFromEnv(get(map[string]string{}), ""); on || err != nil {
		t.Errorf("unset: %v %v", on, err)
	}
	for _, missing := range []string{mail.EnvUser, mail.EnvPasswordFile} {
		env := map[string]string{}
		for k, v := range full {
			if k != missing {
				env[k] = v
			}
		}
		_, on, err := mail.ConfigFromEnv(get(env), "")
		if on || err == nil || !strings.Contains(err.Error(), missing) {
			t.Errorf("missing %s: on=%v err=%v", missing, on, err)
		}
	}
	bad := map[string]string{mail.EnvPort: "abc", mail.EnvFrom: "nope", mail.EnvPasswordFile: filepath.Join(dir, "absent")}
	for k, v := range bad {
		env := map[string]string{}
		for kk, vv := range full {
			env[kk] = vv
		}
		env[k] = v
		if _, _, err := mail.ConfigFromEnv(get(env), ""); err == nil {
			t.Errorf("bad %s accepted", k)
		}
	}
}

func TestConfigFromEnvDefaults(t *testing.T) {
	pwFile := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pwFile, []byte("pw-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(extra map[string]string) (mail.Config, bool, error) {
		env := map[string]string{mail.EnvUser: "u", mail.EnvPasswordFile: pwFile, mail.EnvPublicURL: "https://console.example.test:8443/x"}
		for k, v := range extra {
			env[k] = v
		}
		return mail.ConfigFromEnv(func(k string) string { return env[k] }, "")
	}
	cfg, on, err := load(nil)
	if err != nil || !on || cfg.Host != "email-smtp.us-east-2.amazonaws.com" || cfg.Port != "587" || cfg.ImplicitTLS || cfg.From != "noreply@console.example.test" {
		t.Fatalf("defaults: %+v %v %v", cfg, on, err)
	}
	if cfg, _, _ := load(map[string]string{mail.EnvRegion: "eu-west-1"}); cfg.Host != "email-smtp.eu-west-1.amazonaws.com" {
		t.Errorf("region host: %s", cfg.Host)
	}
	if cfg, _, _ := load(map[string]string{mail.EnvHost: "smtp.example.test", mail.EnvRegion: "eu-west-1", mail.EnvPort: "465", mail.EnvFrom: "a@example.com"}); cfg.Host != "smtp.example.test" || !cfg.ImplicitTLS || cfg.From != "a@example.com" {
		t.Errorf("overrides: %+v", cfg)
	}
	for _, r := range []string{"US-East", "us east", "a.b", "x/y"} {
		if _, _, err := load(map[string]string{mail.EnvRegion: r}); err == nil || !strings.Contains(err.Error(), mail.EnvRegion) {
			t.Errorf("region %q: %v", r, err)
		}
	}
	if _, on, err := load(map[string]string{mail.EnvPublicURL: ""}); on || err == nil || !strings.Contains(err.Error(), mail.EnvFrom) {
		t.Errorf("no public url and no from: %v %v", on, err)
	}
	if cfg, on, err := load(map[string]string{mail.EnvPublicURL: "", mail.EnvFrom: "a@example.com"}); err != nil || !on || cfg.From != "a@example.com" {
		t.Errorf("from without public url: %+v %v", cfg, err)
	}
	for _, k := range []string{mail.EnvUser, mail.EnvPasswordFile} {
		other := map[string]string{mail.EnvUser: mail.EnvPasswordFile, mail.EnvPasswordFile: mail.EnvUser}[k]
		if _, on, err := load(map[string]string{k: ""}); on || err == nil || !strings.Contains(err.Error(), other) {
			t.Errorf("%s unset: %v %v", k, on, err)
		}
	}
	if _, on, err := load(map[string]string{mail.EnvUser: "", mail.EnvPasswordFile: ""}); on || err != nil {
		t.Errorf("neither: %v %v", on, err)
	}
}

// The password may be the variable itself. Order: the _FILE variable, then
// HATCHYARD_CONSOLE_SMTP_PASSWORD, then the default file; both variables is
// an error; the value never shows.
func TestConfigFromEnvPasswordVariable(t *testing.T) {
	dir := t.TempDir()
	const fromVar, fromNamed, fromDefault = "pw from variable", "pw-from-named-file", "pw-from-default-file"
	named := filepath.Join(dir, "named")
	if err := os.WriteFile(named, []byte(fromNamed+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(extra map[string]string) (mail.Config, bool, error) {
		env := map[string]string{mail.EnvUser: "u", mail.EnvFrom: "a@example.com"}
		for k, v := range extra {
			env[k] = v
		}
		return mail.ConfigFromEnv(func(k string) string { return env[k] }, dir)
	}
	noValue := func(what, s string) {
		t.Helper()
		for _, v := range []string{fromVar, fromNamed, fromDefault} {
			if strings.Contains(s, v) {
				t.Fatalf("%s holds the password: %q", what, s)
			}
		}
	}

	// The variable alone turns mail on, spaces inside kept.
	cfg, on, err := load(map[string]string{mail.EnvPassword: " " + fromVar + "\n"})
	if err != nil || !on || cfg.Password.Reveal() != fromVar {
		t.Fatalf("variable alone: %v %v", on, err)
	}
	noValue("the config", fmt.Sprintf("%v %+v %#v %s", cfg, cfg, cfg, cfg))

	// The variable wins over the default file.
	if err := os.WriteFile(filepath.Join(dir, mail.DefaultPasswordFile), []byte(fromDefault+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, _, err := load(map[string]string{mail.EnvPassword: fromVar}); err != nil || cfg.Password.Reveal() != fromVar {
		t.Fatalf("variable over default file: %v", err)
	}
	// Without it, the default file.
	if cfg, _, err := load(nil); err != nil || cfg.Password.Reveal() != fromDefault {
		t.Fatalf("default file: %v", err)
	}
	// The _FILE variable wins over the default file.
	if cfg, _, err := load(map[string]string{mail.EnvPasswordFile: named}); err != nil || cfg.Password.Reveal() != fromNamed {
		t.Fatalf("_FILE variable: %v", err)
	}

	// Both variables: an error naming both, never the value.
	_, on, err = load(map[string]string{mail.EnvPasswordFile: named, mail.EnvPassword: fromVar})
	if on || err == nil || !strings.Contains(err.Error(), mail.EnvPasswordFile+" and "+mail.EnvPassword+" are both set") {
		t.Fatalf("both: %v %v", on, err)
	}
	noValue("the error", err.Error())

	// Two lines: refused, without the value.
	_, _, err = load(map[string]string{mail.EnvPassword: "line-one\nline-two"})
	if err == nil || !strings.Contains(err.Error(), mail.EnvPassword) || strings.Contains(err.Error(), "line-") {
		t.Fatalf("two lines: %v", err)
	}

	// The variable without a user: half set up, naming the user's setting.
	if err := os.Remove(filepath.Join(dir, mail.DefaultPasswordFile)); err != nil {
		t.Fatal(err)
	}
	_, on, err = load(map[string]string{mail.EnvUser: "", mail.EnvPassword: fromVar})
	if on || err == nil || !strings.Contains(err.Error(), mail.EnvPassword+" is set but "+mail.EnvUser+" is not set") {
		t.Fatalf("no user: %v %v", on, err)
	}
	noValue("the error", err.Error())
	// The user without any password names both password settings.
	_, _, err = load(nil)
	if err == nil || !strings.Contains(err.Error(), "neither "+mail.EnvPasswordFile+" nor "+mail.EnvPassword+" is set") {
		t.Fatalf("no password: %v", err)
	}
}

func TestSecretNeverFormatted(t *testing.T) {
	const pw = "tOp-s3cret-pw"
	cfg := mail.Config{Host: "smtp.example.com", Port: "587", User: "u", Password: mail.NewSecret(pw), From: "a@example.com"}
	s := mail.New(cfg)
	var out []string
	for _, v := range []any{cfg, &cfg, s} {
		for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
			out = append(out, fmt.Sprintf(f, v))
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "cfg", cfg, "smtp", s, "pw", cfg.Password)
	out = append(out, buf.String())
	for _, o := range out {
		if strings.Contains(o, pw) {
			t.Errorf("password in %q", o)
		}
	}
}

func TestCancelMessage(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{Mode: mailtest.Stall})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := mail.New(cfgFor(s, false)).Send(ctx, mail.Message{To: "a@example.com", Subject: "s", Text: "x"})
	if err == nil || !strings.Contains(err.Error(), "cancelled") || strings.Contains(err.Error(), "in time") {
		t.Fatalf("err %v", err)
	}
}

func TestPasswordFileModeAndPort(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "pw")
	if err := os.WriteFile(pwFile, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		mail.EnvHost: "smtp.example.com", mail.EnvPort: "0465", mail.EnvUser: "u",
		mail.EnvPasswordFile: pwFile, mail.EnvFrom: "a@example.com",
	}
	get := func(k string) string { return env[k] }
	if runtime.GOOS != "windows" {
		for mode, refused := range map[os.FileMode]bool{0o644: true, 0o444: true, 0o640: false, 0o600: false} {
			if err := os.Chmod(pwFile, mode); err != nil {
				t.Fatal(err)
			}
			_, _, err := mail.ConfigFromEnv(get, "")
			if refused && (err == nil || !strings.Contains(err.Error(), "chmod 600") || !strings.Contains(err.Error(), "defaultMode: 0400")) {
				t.Fatalf("mode %o: want advice, got %v", mode, err)
			}
			if !refused && err != nil {
				t.Fatalf("mode %o: %v", mode, err)
			}
		}
		if err := os.Chmod(pwFile, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, on, err := mail.ConfigFromEnv(get, "")
	if err != nil || !on || cfg.Port != "465" || !cfg.ImplicitTLS {
		t.Fatalf("%+v %v %v", cfg, on, err)
	}
}

func TestLongSubjectFolds(t *testing.T) {
	s := mailtest.Start(t, mailtest.Options{})
	for _, subj := range []string{strings.Repeat("\U0001F600", 200), strings.Repeat("é", 200)} {
		if err := mail.New(cfgFor(s, false)).Send(context.Background(), mail.Message{To: "a@example.com", Subject: subj, Text: "x"}); err != nil {
			t.Fatal(err)
		}
		data := s.Messages()[len(s.Messages())-1].Data
		for _, l := range strings.Split(data, "\r\n") {
			if len(l) > 998 {
				t.Fatalf("line of %d bytes", len(l))
			}
		}
		got, err := new(mime.WordDecoder).DecodeHeader(parse(t, data).Header.Get("Subject"))
		if err != nil || got != subj {
			t.Fatalf("subject did not round-trip: %v", err)
		}
	}
}
