package connector

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"time"
)

// maxHello caps how much of a connection is read while looking for the
// name it asks for.
const maxHello = 64 << 10

var errHelloRead = errors.New("hello read")

// peekServerName reads the TLS ClientHello at the start of c and returns
// the server name it asks for, plus every byte read, which the caller must
// send on first. Nothing is decrypted: TLS stays end to end.
func peekServerName(c net.Conn) (string, []byte, error) {
	var seen bytes.Buffer
	r := io.TeeReader(io.LimitReader(c, maxHello), &seen)
	var name string
	got := false
	err := tls.Server(readOnly{r}, &tls.Config{
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			name, got = h.ServerName, true
			return nil, errHelloRead
		},
	}).Handshake()
	if !got {
		if err == nil {
			err = errors.New("no TLS hello")
		}
		return "", seen.Bytes(), err
	}
	return name, seen.Bytes(), nil
}

// readOnly is a net.Conn that only reads; writes vanish, so the peek never
// answers the client.
type readOnly struct{ r io.Reader }

func (c readOnly) Read(p []byte) (int, error)       { return c.r.Read(p) }
func (readOnly) Write(p []byte) (int, error)        { return 0, io.ErrClosedPipe }
func (readOnly) Close() error                       { return nil }
func (readOnly) LocalAddr() net.Addr                { return nil }
func (readOnly) RemoteAddr() net.Addr               { return nil }
func (readOnly) SetDeadline(time.Time) error        { return nil }
func (readOnly) SetReadDeadline(time.Time) error    { return nil }
func (readOnly) SetWriteDeadline(t time.Time) error { return nil }

// nameSet is the list of names the connector forwards: exact names, and
// suffixes (".team.example.com") whose names under them it forwards.
type nameSet struct {
	exact    map[string]bool
	suffixes []string
}

func newNameSet(names, suffixes []string) nameSet {
	s := nameSet{exact: map[string]bool{}}
	for _, n := range names {
		if n = normalName(n); n != "" {
			s.exact[n] = true
		}
	}
	for _, x := range suffixes {
		if x = normalName(x); len(x) > 1 && strings.HasPrefix(x, ".") {
			s.suffixes = append(s.suffixes, x)
		}
	}
	return s
}

func (s nameSet) empty() bool { return len(s.exact) == 0 && len(s.suffixes) == 0 }

func (s nameSet) allows(name string) bool {
	n := normalName(name)
	if n == "" {
		return false
	}
	if s.exact[n] {
		return true
	}
	for _, x := range s.suffixes {
		if len(n) > len(x) && strings.HasSuffix(n, x) && !strings.HasPrefix(n, ".") {
			return true
		}
	}
	return false
}

func normalName(n string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n)), ".")
}
