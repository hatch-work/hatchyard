package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"
	"unicode/utf8"
)

// Message is one email to one person.
type Message struct {
	To      string // one address, for example "person@example.com"
	Subject string
	Text    string // plain-text body, required
	HTML    string // optional; when set the mail is multipart/alternative
}

// Sender sends mail. Other packages depend on this, not on SMTP.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// SMTP sends through one SMTP server. It is safe for concurrent use.
type SMTP struct {
	cfg Config
	now func() time.Time
}

// New returns a Sender for cfg. The config is not checked until Send.
func New(cfg Config) *SMTP { return &SMTP{cfg: cfg, now: time.Now} }

var _ Sender = (*SMTP)(nil)

// String describes the sender without the password.
func (s *SMTP) String() string { return "mail.SMTP{" + s.cfg.String() + "}" }

// GoString keeps the password out of %#v output.
func (s *SMTP) GoString() string { return s.String() }

// LogValue keeps the password out of slog output.
func (s *SMTP) LogValue() slog.Value { return s.cfg.LogValue() }

// maxSubject is the longest subject accepted, in characters.
const maxSubject = 200

func checkHeaderValue(v string) error {
	if strings.ContainsAny(v, "\r\n\x00") {
		return errors.New("line breaks are not allowed in a header")
	}
	return nil
}

// build validates m and returns the wire form plus the envelope addresses.
// Errors name the field, never its content.
func (s *SMTP) build(m Message) (raw []byte, from, to string, err error) {
	for name, v := range map[string]string{"To": m.To, "Subject": m.Subject, "From": s.cfg.From} {
		if checkHeaderValue(v) != nil {
			return nil, "", "", fmt.Errorf("mail not sent: the %s header has a line break", name)
		}
	}
	if utf8.RuneCountInString(m.Subject) > maxSubject {
		return nil, "", "", fmt.Errorf("mail not sent: the subject is longer than %d characters", maxSubject)
	}
	if from, err = parseAddress(s.cfg.From); err != nil {
		return nil, "", "", errors.New("mail not sent: the sender address is not valid")
	}
	if to, err = parseAddress(m.To); err != nil {
		return nil, "", "", errors.New("mail not sent: the recipient is not one valid email address")
	}
	if strings.TrimSpace(m.Text) == "" {
		return nil, "", "", errors.New("mail not sent: the message has no text body")
	}
	id, err := messageID(from)
	if err != nil {
		return nil, "", "", errors.New("mail not sent: could not make a message id")
	}

	var buf bytes.Buffer
	h := func(k, v string) { buf.WriteString(k + ": " + v + "\r\n") }
	h("From", from)
	h("To", to)
	h("Subject", foldWords(mime.QEncoding.Encode("utf-8", m.Subject)))
	h("Date", s.now().UTC().Format(time.RFC1123Z))
	h("Message-ID", id)
	h("MIME-Version", "1.0")

	if m.HTML == "" {
		h("Content-Type", "text/plain; charset=utf-8")
		h("Content-Transfer-Encoding", "quoted-printable")
		buf.WriteString("\r\n")
		if err := writeQP(&buf, m.Text); err != nil {
			return nil, "", "", errors.New("mail not sent: could not encode the body")
		}
		return buf.Bytes(), from, to, nil
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, p := range []struct{ typ, text string }{{"text/plain", m.Text}, {"text/html", m.HTML}} {
		pw, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {p.typ + "; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err == nil {
			err = writeQP(pw, p.text)
		}
		if err != nil {
			return nil, "", "", errors.New("mail not sent: could not encode the body")
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", "", errors.New("mail not sent: could not encode the body")
	}
	h("Content-Type", "multipart/alternative; boundary="+mw.Boundary())
	buf.WriteString("\r\n")
	buf.Write(body.Bytes())
	return buf.Bytes(), from, to, nil
}

func writeQP(w interface{ Write([]byte) (int, error) }, text string) error {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ReplaceAll(text, "\n", "\r\n")
	qw := quotedprintable.NewWriter(w)
	if _, err := qw.Write([]byte(text)); err != nil {
		return err
	}
	return qw.Close()
}

// foldWords puts each encoded-word of a header value on its own line so no
// line gets near the 998 byte limit.
func foldWords(v string) string {
	return strings.ReplaceAll(v, "?= =?", "?=\r\n =?")
}

// helloName is the domain of the sender address, or "localhost".
func helloName(from string) string {
	if i := strings.LastIndex(from, "@"); i >= 0 && i+1 < len(from) {
		return from[i+1:]
	}
	return "localhost"
}

func messageID(from string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	domain := "localhost"
	if i := strings.LastIndex(from, "@"); i >= 0 && i+1 < len(from) {
		domain = from[i+1:]
	}
	return "<" + hex.EncodeToString(b[:]) + "@" + domain + ">", nil
}

// Send delivers m. The whole attempt, connecting included, ends when ctx
// ends or after the configured timeout (10 seconds by default).
func (s *SMTP) Send(ctx context.Context, m Message) error {
	raw, from, to, err := s.build(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.timeout())
	defer cancel()

	if err := s.deliver(ctx, raw, from, to); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return fmt.Errorf("mail not sent: cancelled before the mail server finished: %w", ctx.Err())
		}
		if ctx.Err() != nil {
			return fmt.Errorf("mail not sent: the mail server did not answer in time (%s): %w", s.cfg.timeout(), ctx.Err())
		}
		// The connection deadline is the context's deadline, so it can fire
		// a moment before the context notices. Report that the same way.
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return fmt.Errorf("mail not sent: the mail server did not answer in time (%s): %w", s.cfg.timeout(), context.DeadlineExceeded)
		}
		return err
	}
	return nil
}

func (s *SMTP) tlsConfig() *tls.Config {
	var c *tls.Config
	if s.cfg.TLSConfig != nil {
		c = s.cfg.TLSConfig.Clone()
	} else {
		c = &tls.Config{}
	}
	if c.ServerName == "" {
		c.ServerName = s.cfg.Host
	}
	if c.MinVersion < tls.VersionTLS12 {
		c.MinVersion = tls.VersionTLS12
	}
	c.InsecureSkipVerify = false
	return c
}

func (s *SMTP) deliver(ctx context.Context, raw []byte, from, to string) error {
	cfg := s.cfg
	if cfg.Host == "" || cfg.Port == "" {
		return errors.New("mail not sent: the mail server host and port are not set")
	}
	addr := net.JoinHostPort(cfg.Host, cfg.Port)
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("mail not sent: could not connect to the mail server at %s: %w", addr, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	tlsCfg := s.tlsConfig()
	if cfg.ImplicitTLS {
		tc := tls.Client(conn, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return fmt.Errorf("mail not sent: the secure connection to the mail server failed: %w", err)
		}
		conn = tc
	}
	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("mail not sent: the mail server did not greet us: %w", err)
	}
	defer c.Close()

	if err := c.Hello(helloName(from)); err != nil {
		return fmt.Errorf("mail not sent: the mail server refused the greeting: %w", err)
	}
	if !cfg.ImplicitTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("mail not sent: the mail server does not offer STARTTLS, and this console never sends mail or a password without encryption; use a server or port that supports it")
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("mail not sent: the secure connection to the mail server failed: %w", err)
		}
	}
	if cfg.User != "" {
		if err := c.Auth(smtp.PlainAuth("", cfg.User, cfg.Password.Reveal(), cfg.Host)); err != nil {
			return fmt.Errorf("mail not sent: the mail server refused the login: %w", err)
		}
	}
	if err := c.Mail(from); err != nil {
		return fmt.Errorf("mail not sent: the mail server refused the sender: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("mail not sent: the mail server refused the recipient: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("mail not sent: the mail server refused the message: %w", err)
	}
	if _, err := w.Write(raw); err != nil {
		return fmt.Errorf("mail not sent: the connection broke while sending: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("mail not sent: the mail server did not accept the message: %w", err)
	}
	_ = c.Quit()
	return nil
}
