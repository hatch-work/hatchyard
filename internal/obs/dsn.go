package obs

import (
	"errors"
	"net/url"
	"strings"
)

// MaxDSNLength is the longest HATCHYARD_SENTRY_DSN the console passes on to a
// server it orders.
const MaxDSNLength = 512

// CheckDSN reports whether dsn can be handed to another machine through a
// shell script, a systemd unit or a Kubernetes manifest: an https address
// with a host, at most MaxDSNLength characters, and no space, control
// character, quote, backslash, $ or backtick. Empty is fine (reporting is
// off). The error never repeats the value.
func CheckDSN(dsn string) error {
	if dsn == "" {
		return nil
	}
	if len(dsn) > MaxDSNLength {
		return errors.New("HATCHYARD_SENTRY_DSN is longer than 512 characters")
	}
	for _, r := range dsn {
		if r <= ' ' || r == 0x7f || r > '~' || strings.ContainsRune("'\"\\"+"$`", r) {
			return errors.New("HATCHYARD_SENTRY_DSN has a space, quote, backslash, $ or other character that cannot be passed on to a server")
		}
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("HATCHYARD_SENTRY_DSN must be an https address, such as https://key@o1.ingest.example.com/1")
	}
	return nil
}
