// Package mail sends plain-text and HTML email over SMTP. The connection is
// always encrypted (implicit TLS or STARTTLS) before any login is sent, and
// message bodies and passwords never appear in logs or errors.
package mail

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"time"
)

// Environment settings read by ConfigFromEnv.
const (
	EnvHost         = "HATCHYARD_CONSOLE_SMTP_HOST"
	EnvPort         = "HATCHYARD_CONSOLE_SMTP_PORT"
	EnvUser         = "HATCHYARD_CONSOLE_SMTP_USER"
	EnvPasswordFile = "HATCHYARD_CONSOLE_SMTP_PASSWORD_FILE"
	EnvFrom         = "HATCHYARD_CONSOLE_SMTP_FROM"
)

// DefaultTimeout bounds one whole send: connecting plus the conversation.
const DefaultTimeout = 10 * time.Second

// Config says how to reach the mail server.
type Config struct {
	Host     string
	Port     string
	User     string
	Password string // never logged; see String and LogValue
	From     string // sender address, for example "console@example.com"

	// ImplicitTLS connects with TLS from the first byte (usually port 465).
	// Otherwise the connection starts plain and must upgrade with STARTTLS.
	ImplicitTLS bool

	// TLSConfig, if set, is cloned and used to verify the server. Tests use
	// it to trust a self-signed certificate. Certificates are always verified.
	TLSConfig *tls.Config

	// Timeout overrides DefaultTimeout when above zero.
	Timeout time.Duration
}

func (c Config) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultTimeout
}

// String describes the config without the password.
func (c Config) String() string {
	return fmt.Sprintf("smtp %s:%s as %s, from %s", c.Host, c.Port, c.User, c.From)
}

// GoString keeps the password out of %#v output.
func (c Config) GoString() string { return c.String() }

// LogValue keeps the password out of slog output.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("host", c.Host),
		slog.String("port", c.Port),
		slog.String("user", c.User),
		slog.String("from", c.From),
	)
}

// ConfigFromEnv reads the SMTP settings. It returns false with no error when
// HATCHYARD_CONSOLE_SMTP_HOST is unset, which means mail is off. If the host
// is set, every other setting is required, and the error names the one that
// is missing or wrong. The password is read from a file, never from the
// environment.
func ConfigFromEnv(getenv func(string) string) (Config, bool, error) {
	host := strings.TrimSpace(getenv(EnvHost))
	if host == "" {
		return Config{}, false, nil
	}
	cfg := Config{Host: host}
	for _, s := range []struct {
		name string
		dst  *string
	}{
		{EnvPort, &cfg.Port},
		{EnvUser, &cfg.User},
		{EnvFrom, &cfg.From},
	} {
		v := strings.TrimSpace(getenv(s.name))
		if v == "" {
			return Config{}, false, fmt.Errorf("mail is half set up: %s is set but %s is not; set it, or unset %s to turn mail off", EnvHost, s.name, EnvHost)
		}
		*s.dst = v
	}
	if n, err := strconv.Atoi(cfg.Port); err != nil || n < 1 || n > 65535 {
		return Config{}, false, fmt.Errorf("%s must be a port number from 1 to 65535", EnvPort)
	}
	if err := checkHeaderValue(cfg.User); err != nil || strings.ContainsAny(cfg.Host, " \t/\r\n") {
		return Config{}, false, fmt.Errorf("%s or %s has a character that is not allowed", EnvUser, EnvHost)
	}
	if _, err := parseAddress(cfg.From); err != nil {
		return Config{}, false, fmt.Errorf("%s must be one email address", EnvFrom)
	}
	path := strings.TrimSpace(getenv(EnvPasswordFile))
	if path == "" {
		return Config{}, false, fmt.Errorf("mail is half set up: %s is set but %s is not; set it, or unset %s to turn mail off", EnvHost, EnvPasswordFile, EnvHost)
	}
	pw, err := readPasswordFile(path)
	if err != nil {
		return Config{}, false, err
	}
	cfg.Password = pw
	cfg.ImplicitTLS = cfg.Port == "465"
	return cfg, true, nil
}

func readPasswordFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("the SMTP password file %s does not exist", path)
	}
	if err != nil {
		return "", fmt.Errorf("the SMTP password file %s could not be read; check its permissions", path)
	}
	pw := strings.TrimRight(string(b), "\r\n")
	if pw == "" || strings.ContainsAny(pw, "\r\n") {
		return "", fmt.Errorf("the SMTP password file %s must hold one password and nothing else", path)
	}
	return pw, nil
}

// parseAddress accepts one bare address (no display name) and returns it.
func parseAddress(s string) (string, error) {
	if err := checkHeaderValue(s); err != nil {
		return "", err
	}
	a, err := mail.ParseAddress(s)
	if err != nil {
		return "", errors.New("not a valid email address")
	}
	return a.Address, nil
}
