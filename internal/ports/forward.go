package ports

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Defaults for the forwarder.
const (
	// DefaultPoll is how often the table file is read. Kubernetes updates
	// a mounted ConfigMap within about a minute of a change.
	DefaultPoll = 5 * time.Second
	// DefaultMaxConns bounds the connections open at once, all doors
	// together.
	DefaultMaxConns = 4096
	// DefaultMaxPerSource bounds the connections one address may hold open
	// at once (the server itself is not limited).
	DefaultMaxPerSource = 64
	// dialTimeout bounds the connection to the Service behind a door.
	dialTimeout = 10 * time.Second
)

// Forwarder opens one listener per table entry on Bind and copies each
// connection to the entry's target.
type Forwarder struct {
	// Bind is the one address every listener binds (CheckBind).
	Bind netip.Addr
	// TablePath is the port table file.
	TablePath string
	// Poll is how often the table is read; 0 means DefaultPoll.
	Poll time.Duration
	// MaxConns bounds open connections; 0 means DefaultMaxConns.
	MaxConns int
	// MaxPerSource bounds open connections per source address; 0 means
	// DefaultMaxPerSource. Loopback sources are not limited.
	MaxPerSource int
	// Log is told what changes and what fails; nil discards it.
	Log func(string)
	// Dial connects to a target; nil means a plain TCP dial. Tests point
	// the cluster names at local servers.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)

	mu        sync.Mutex
	doors     map[int]*door
	srcMu     sync.Mutex
	perSource map[string]int
	lastErr   string
	sem       chan struct{}
	semOnce   sync.Once
	conns     sync.WaitGroup
	closed    bool
	closeCtx  context.Context
	cancel    context.CancelFunc
}

// door is one open port.
type door struct {
	ln    net.Listener
	entry atomic.Pointer[Entry]
	done  chan struct{}
}

func (f *Forwarder) log(format string, args ...any) {
	if f.Log != nil {
		f.Log(fmt.Sprintf(format, args...))
	}
}

func (f *Forwarder) init() {
	f.semOnce.Do(func() {
		n := f.MaxConns
		if n <= 0 {
			n = DefaultMaxConns
		}
		f.sem = make(chan struct{}, n)
		f.doors = map[int]*door{}
		f.closeCtx, f.cancel = context.WithCancel(context.Background())
	})
}

// Run reads the table and keeps the listeners in step with it until ctx
// ends, then closes them all.
func (f *Forwarder) Run(ctx context.Context) error {
	if _, err := CheckBind(f.Bind.String()); err != nil {
		return err
	}
	f.init()
	poll := f.Poll
	if poll <= 0 {
		poll = DefaultPoll
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		f.Reload()
		select {
		case <-ctx.Done():
			f.Close()
			return nil
		case <-t.C:
		}
	}
}

// Reload reads the table file once and opens, retargets and closes
// listeners to match it. A table that cannot be read or parsed changes
// nothing; a port that cannot be opened is tried again at the next reload.
func (f *Forwarder) Reload() {
	f.init()
	raw, err := os.ReadFile(f.TablePath)
	var entries []Entry
	if err == nil {
		entries, err = Parse(string(raw))
	}
	if err != nil {
		f.mu.Lock()
		report := err.Error() != f.lastErr
		f.lastErr = err.Error()
		f.mu.Unlock()
		if report {
			f.log("the port table was not applied, the ports stay as they were: %v", err)
		}
		return
	}
	f.apply(entries)
}

func (f *Forwarder) apply(entries []Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastErr = ""
	if f.closed {
		return
	}
	want := map[int]Entry{}
	for _, e := range entries {
		want[e.Port] = e
	}
	for port, d := range f.doors {
		if _, ok := want[port]; !ok {
			d.ln.Close()
			<-d.done
			delete(f.doors, port)
			f.log("closed port %d", port)
		}
	}
	for port, e := range want {
		e := e
		if d, ok := f.doors[port]; ok {
			if old := d.entry.Load(); *old != e {
				d.entry.Store(&e)
				f.log("port %d now goes to %s (%s)", port, e.Target, e.Owner)
			}
			continue
		}
		addr := net.JoinHostPort(f.Bind.String(), strconv.Itoa(port))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			f.log("could not open port %d on %s (%v); trying again at the next reload", port, f.Bind, err)
			continue
		}
		d := &door{ln: ln, done: make(chan struct{})}
		d.entry.Store(&e)
		f.doors[port] = d
		go f.serve(d)
		f.log("listening on %s for %s (%s)", addr, e.Target, e.Owner)
	}
}

// Ports lists the open ports, sorted.
func (f *Forwarder) Ports() []int {
	f.init()
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]int, 0, len(f.doors))
	for p := range f.doors {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

// Addr is the listening address of port, or nil when it is not open.
func (f *Forwarder) Addr(port int) net.Addr {
	f.init()
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.doors[port]; ok {
		return d.ln.Addr()
	}
	return nil
}

// Close closes every listener and every open connection.
func (f *Forwarder) Close() {
	f.init()
	f.mu.Lock()
	f.closed = true
	for port, d := range f.doors {
		d.ln.Close()
		<-d.done
		delete(f.doors, port)
	}
	f.mu.Unlock()
	f.cancel()
	f.conns.Wait()
}

func (f *Forwarder) serve(d *door) {
	defer close(d.done)
	var wait time.Duration
	for {
		c, err := d.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Out of file descriptors, or any other passing trouble:
			// wait and try again, as net/http does, so the door stays open.
			wait = acceptBackoff(wait)
			f.log("port %s: accepting a connection failed (%v); trying again in %s", d.ln.Addr(), err, wait)
			time.Sleep(wait)
			continue
		}
		wait = 0
		src := sourceIP(c.RemoteAddr())
		if !f.takeSource(src) {
			c.Close()
			continue
		}
		select {
		case f.sem <- struct{}{}:
		default:
			f.dropSource(src)
			c.Close()
			continue
		}
		e := *d.entry.Load()
		f.conns.Add(1)
		go func() {
			defer f.conns.Done()
			defer func() { <-f.sem }()
			defer f.dropSource(src)
			f.forward(c, e)
		}()
	}
}

// acceptBackoff is the next wait after a failed Accept: 5 ms, doubling up
// to a second.
func acceptBackoff(prev time.Duration) time.Duration {
	if prev == 0 {
		return 5 * time.Millisecond
	}
	if prev *= 2; prev > time.Second {
		return time.Second
	}
	return prev
}

// sourceIP is a connection's source address, or nil.
func sourceIP(a net.Addr) net.IP {
	if t, ok := a.(*net.TCPAddr); ok {
		return t.IP
	}
	return nil
}

// takeSource counts a connection from src, refusing it when src already
// has MaxPerSource open. Connections from the server itself (an SSH
// tunnel, a reverse proxy) are not counted: they carry many people.
func (f *Forwarder) takeSource(src net.IP) bool {
	if src == nil || src.IsLoopback() {
		return true
	}
	limit := f.MaxPerSource
	if limit <= 0 {
		limit = DefaultMaxPerSource
	}
	k := src.String()
	f.srcMu.Lock()
	defer f.srcMu.Unlock()
	if f.perSource == nil {
		f.perSource = map[string]int{}
	}
	if f.perSource[k] >= limit {
		return false
	}
	f.perSource[k]++
	return true
}

func (f *Forwarder) dropSource(src net.IP) {
	if src == nil || src.IsLoopback() {
		return
	}
	k := src.String()
	f.srcMu.Lock()
	defer f.srcMu.Unlock()
	if f.perSource[k]--; f.perSource[k] <= 0 {
		delete(f.perSource, k)
	}
}

// forward copies c to e's target and back until both sides are done.
func (f *Forwarder) forward(c net.Conn, e Entry) {
	defer c.Close()
	ctx, cancel := context.WithTimeout(f.closeCtx, dialTimeout)
	dial := f.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	up, err := dial(ctx, "tcp", DialAddress(e.Target))
	cancel()
	if err != nil {
		f.log("port %d: could not reach %s: %v", e.Port, e.Target, err)
		return
	}
	defer up.Close()
	// End both sides when the forwarder closes.
	stop := context.AfterFunc(f.closeCtx, func() { c.Close(); up.Close() })
	defer stop()
	if e.Proxy {
		if _, err := io.WriteString(up, ProxyHeader(c.RemoteAddr(), c.LocalAddr())); err != nil {
			return
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pipe(up, c) }()
	go func() { defer wg.Done(); pipe(c, up) }()
	wg.Wait()
}

// pipe copies src to dst, then ends dst's writing side so the other end
// sees the end of the stream while it may still answer.
func pipe(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	} else {
		dst.Close()
	}
}
