package mailtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"io"
	"math/big"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"
)

// Mode says how the fake server handles encryption.
type Mode int

const (
	// StartTLS starts plain, offers STARTTLS, and offers AUTH only after it.
	StartTLS Mode = iota
	// Implicit speaks TLS from the first byte.
	Implicit
	// NoTLS never offers STARTTLS and advertises AUTH on the plain link, so a
	// client that logs in anyway is caught by AuthAttempts.
	NoTLS
	// Stall accepts connections and then says nothing.
	Stall
)

// Options configure Start. The zero value is StartTLS with login user
// "user" and password "pass".
type Options struct {
	Mode     Mode
	User     string
	Password string
}

// Message is one message the server accepted.
type Message struct {
	From string
	To   []string
	Data string // headers and body as received, dot-unstuffed
	User string // who logged in, if anyone
}

// Server is an in-process fake SMTP server on 127.0.0.1.
type Server struct {
	opts Options
	ln   net.Listener
	cert tls.Certificate
	pool *x509.CertPool

	mu       sync.Mutex
	msgs     []Message
	auth     int
	commands []string
	conns    []net.Conn
	wg       sync.WaitGroup
	closed   chan struct{}
}

// Start runs a server until the test ends.
func Start(t testing.TB, opts Options) *Server {
	t.Helper()
	if opts.User == "" {
		opts.User = "user"
	}
	if opts.Password == "" {
		opts.Password = "pass"
	}
	cert, pool := selfSigned(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mailtest: listen: %v", err)
	}
	s := &Server{opts: opts, ln: ln, cert: cert, pool: pool, closed: make(chan struct{})}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(s.Close)
	return s
}

// Host is the address to dial, "127.0.0.1".
func (s *Server) Host() string { return "127.0.0.1" }

// Port is the listening port.
func (s *Server) Port() string {
	_, p, _ := net.SplitHostPort(s.ln.Addr().String())
	return p
}

// RootCAs trusts the server's self-signed certificate.
func (s *Server) RootCAs() *x509.CertPool { return s.pool }

// User and Password are the login the server accepts.
func (s *Server) User() string     { return s.opts.User }
func (s *Server) Password() string { return s.opts.Password }

// Messages returns what the server has accepted.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.msgs...)
}

// AuthAttempts counts AUTH commands received, on any kind of link.
func (s *Server) AuthAttempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.auth
}

// Commands returns the SMTP verbs received (for example "EHLO", "AUTH").
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// Close stops the server and drops open connections.
func (s *Server) Close() {
	select {
	case <-s.closed:
		return
	default:
		close(s.closed)
	}
	_ = s.ln.Close()
	s.mu.Lock()
	for _, c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *Server) serve() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, c)
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer c.Close()
			s.session(c)
		}()
	}
}

func (s *Server) tlsConf() *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS12}
}

func (s *Server) session(raw net.Conn) {
	_ = raw.SetDeadline(time.Now().Add(30 * time.Second))
	if s.opts.Mode == Stall {
		<-s.closed
		return
	}
	var conn net.Conn = raw
	secure := false
	if s.opts.Mode == Implicit {
		conn = tls.Server(raw, s.tlsConf())
		secure = true
	}
	tp := textproto.NewConn(conn)
	reply := func(format string, a ...any) { _ = tp.PrintfLine(format, a...) }
	reply("220 mail.example.com ESMTP ready")

	var from, user string
	var to []string
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(verb)
		s.mu.Lock()
		s.commands = append(s.commands, verb)
		if verb == "AUTH" {
			s.auth++
		}
		s.mu.Unlock()

		switch verb {
		case "EHLO", "HELO":
			lines := []string{"mail.example.com", "8BITMIME"}
			if s.opts.Mode == StartTLS && !secure {
				lines = append(lines, "STARTTLS")
			}
			if secure || s.opts.Mode == NoTLS {
				lines = append(lines, "AUTH PLAIN")
			}
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				reply("250%s%s", sep, l)
			}
		case "STARTTLS":
			if s.opts.Mode != StartTLS || secure {
				reply("502 not available")
				continue
			}
			reply("220 go ahead")
			tc := tls.Server(raw, s.tlsConf())
			if err := tc.Handshake(); err != nil {
				return
			}
			conn, secure = tc, true
			tp = textproto.NewConn(conn)
			from, to = "", nil
		case "AUTH":
			mech, initial, _ := strings.Cut(arg, " ")
			if !strings.EqualFold(mech, "PLAIN") {
				reply("504 mechanism not supported")
				continue
			}
			if initial == "" {
				reply("334 ")
				if initial, err = tp.ReadLine(); err != nil {
					return
				}
			}
			b, err := base64.StdEncoding.DecodeString(initial)
			parts := strings.Split(string(b), "\x00")
			if err != nil || len(parts) != 3 || parts[1] != s.opts.User || parts[2] != s.opts.Password {
				reply("535 login refused")
				continue
			}
			user = parts[1]
			reply("235 ok")
		case "MAIL":
			from = between(arg)
			reply("250 ok")
		case "RCPT":
			to = append(to, between(arg))
			reply("250 ok")
		case "DATA":
			reply("354 end with a lone dot")
			data, err := io.ReadAll(tp.DotReader())
			if err != nil {
				return
			}
			s.mu.Lock()
			s.msgs = append(s.msgs, Message{From: from, To: to, Data: strings.ReplaceAll(string(data), "\n", "\r\n"), User: user})
			s.mu.Unlock()
			from, to = "", nil
			reply("250 queued")
		case "RSET", "NOOP":
			reply("250 ok")
		case "QUIT":
			reply("221 bye")
			return
		default:
			reply("502 not implemented")
		}
	}
}

func between(arg string) string {
	i, j := strings.Index(arg, "<"), strings.Index(arg, ">")
	if i < 0 || j < i {
		return ""
	}
	return arg[i+1 : j]
}

func selfSigned(t testing.TB) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("mailtest: key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mailtest"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("mailtest: certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("mailtest: parse: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}
