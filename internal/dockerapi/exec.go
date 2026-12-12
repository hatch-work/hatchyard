package dockerapi

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// There is no general exec (section 3.8). ExecAllowed runs a command in a
// container only when its argument list is one of a few fixed shapes, each
// made by Hatchyard, never typed by a person:
//
//   - in an app or a dependency: hy-probe request http://127.0.0.1:<port>/<path>,
//     one GET of the container's own port (bootstrap steps and setup checks);
//   - in a shared database instance: the instance's own fixed commands from
//     internal/shareddb (ExecCommand, which reads SQL on stdin, DumpCommand
//     and RestoreCommand of one of its databases).
//
// Anything else is refused here, before the daemon is asked, and a test
// holds ExecAllowed to one caller outside this package.

// MaxExecStderr caps what an exec's error output keeps.
const MaxExecStderr = 64 << 10

// probePathRe is the path and query hy-probe request may ask for: no
// spaces, no fragments, nothing a shell or an HTTP parser reads twice.
var probePathRe = regexp.MustCompile(`^/[A-Za-z0-9/._~%-]{0,200}(\?[A-Za-z0-9=&._~%-]{0,200})?$`)

// ProbeRequestURL is the only address hy-probe request may be given by
// ExecAllowed: the container's own loopback, on port, at path.
func ProbeRequestURL(port int, path string) (string, error) {
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("%d is not a port", port)
	}
	if !probePathRe.MatchString(path) || strings.Contains(path, "..") {
		return "", fmt.Errorf("%q is not a path Hatchyard requests", path)
	}
	return "http://127.0.0.1:" + strconv.Itoa(port) + path, nil
}

// probeURLOK reports whether u is exactly what ProbeRequestURL makes.
func probeURLOK(u string) bool {
	rest, ok := strings.CutPrefix(u, "http://127.0.0.1:")
	if !ok {
		return false
	}
	i := strings.IndexByte(rest, '/')
	if i <= 0 {
		return false
	}
	port, err := strconv.Atoi(rest[:i])
	if err != nil || strconv.Itoa(port) != rest[:i] {
		return false
	}
	want, err := ProbeRequestURL(port, rest[i:])
	return err == nil && want == u
}

// execAllowed returns nil when argv may run in a container with labels,
// or an error that says why not. It is the whole allowlist.
func execAllowed(labels map[string]string, argv []string) error {
	role := labels[dockerguard.LabelRole]
	switch role {
	case dockerguard.RoleApp, dockerguard.RoleDependency:
		if len(argv) == 3 && argv[0] == dockerguard.ProbeBinary && (argv[1] == "request" || argv[1] == "call") && probeURLOK(argv[2]) {
			return nil
		}
		return fmt.Errorf("Hatchyard runs only hy-probe request or call of the app's own loopback address in an app, not %q", strings.Join(argv, " "))
	case dockerguard.RoleShared:
		name, ok := strings.CutPrefix(labels[dockerguard.LabelApp], "shared-")
		in, found := shareddb.ByName(name)
		if !ok || !found {
			return fmt.Errorf("the container is not a shared database instance Hatchyard knows")
		}
		if slices.Equal(argv, in.ExecCommand()) {
			return nil
		}
		// A dump or a restore of one database: the name is one of the
		// arguments; make the command again from it and compare.
		for _, a := range argv {
			_, v, _ := strings.Cut(a, "=")
			for _, cand := range []string{a, v} {
				if !shareddb.ValidName(cand) {
					continue
				}
				d := shareddb.Database{Name: cand}
				if c, err := in.DumpCommand(d); err == nil && slices.Equal(argv, c) {
					return nil
				}
				if c, err := in.RestoreCommand(d); err == nil && slices.Equal(argv, c) {
					return nil
				}
			}
		}
		return fmt.Errorf("Hatchyard runs only the shared %s's own fixed commands in it", in.Title)
	}
	return fmt.Errorf("Hatchyard runs no command in a container of role %q", role)
}

// ExecAllowed runs argv in a running container Hatchyard made, when argv
// is one of the fixed shapes above, with stdin (which may be nil) as its
// input. Its output goes to stdout (which may be nil); its error output is
// returned, at most MaxExecStderr. The exit code is the command's own; err
// is about running it, not about its exit code.
func (c *Client) ExecAllowed(ctx context.Context, container string, argv []string, stdin io.Reader, stdout io.Writer) (exit int, stderr string, err error) {
	ct, err := c.changeable(ctx, container)
	if err != nil {
		return -1, "", err
	}
	if err := execAllowed(ct.Config.Labels, argv); err != nil {
		return -1, "", fmt.Errorf("container %s: %w", container, err)
	}
	if !ct.State.Running {
		return -1, "", fmt.Errorf("container %s is not running", container)
	}
	ctx, cancel := c.withDeadline(ctx, c.Timeout)
	defer cancel()

	// The exec carries nothing but the command: no user, no environment,
	// no privileges, no terminal. It runs as the container's own user.
	body := map[string]any{
		"AttachStdin":  stdin != nil,
		"AttachStdout": true,
		"AttachStderr": true,
		"Tty":          false,
		"Cmd":          argv,
	}
	var made struct {
		ID string `json:"Id"`
	}
	if err := c.call(ctx, "exec in "+container, http.MethodPost, "/containers/"+ct.ID+"/exec", nil, body, &made); err != nil {
		return -1, "", err
	}
	if err := checkID("exec", made.ID); err != nil {
		return -1, "", err
	}
	errOut := &capped{max: MaxExecStderr}
	if stdout == nil {
		stdout = io.Discard
	}
	if err := c.startExec(ctx, made.ID, stdin, stdout, errOut); err != nil {
		return -1, errOut.String(), err
	}
	var st struct {
		Running  bool `json:"Running"`
		ExitCode int  `json:"ExitCode"`
	}
	// The exit code is set a moment after the output ends.
	for i := 0; ; i++ {
		if err := c.call(ctx, "inspect exec", http.MethodGet, "/exec/"+made.ID+"/json", nil, nil, &st); err != nil {
			return -1, errOut.String(), err
		}
		if !st.Running || i >= 50 {
			break
		}
		select {
		case <-ctx.Done():
			return -1, errOut.String(), ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if st.Running {
		return -1, errOut.String(), fmt.Errorf("the command in %s is still running after its output ended", container)
	}
	return st.ExitCode, errOut.String(), nil
}

// startExec starts an exec and takes over the connection, as Docker does
// for an attached exec: stdin is written to it, then its write side is
// closed; the output comes back framed (demux) until the daemon closes it.
func (c *Client) startExec(ctx context.Context, id string, stdin io.Reader, stdout, stderr io.Writer) error {
	if c.dial == nil {
		return errors.New("docker exec: this client cannot open a connection of its own")
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return fmt.Errorf("docker exec: could not reach the Docker daemon: %w", err)
	}
	defer conn.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	b, _ := json.Marshal(map[string]bool{"Detach": false, "Tty": false})
	req, err := http.NewRequest(http.MethodPost, c.base+"/exec/"+id+"/start", strings.NewReader(string(b)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		return fmt.Errorf("docker exec: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return fmt.Errorf("docker exec: %w", err)
	}
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxError))
		resp.Body.Close()
		return &APIError{Op: "start exec", Status: resp.StatusCode, Message: strings.TrimSpace(string(msg))}
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker exec: the daemon answered %s", resp.Status)
	}
	// After a 101 the rest of the connection is the stream; after a 200
	// (an older daemon) the body is.
	var out io.Reader = br
	if resp.StatusCode == http.StatusOK {
		out = resp.Body
	}

	writeErr := make(chan error, 1)
	go func() {
		var err error
		if stdin != nil {
			_, err = io.Copy(conn, stdin)
		}
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			if cerr := cw.CloseWrite(); err == nil {
				err = cerr
			}
		}
		writeErr <- err
	}()
	if err := demuxTo(out, stdout, stderr); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("docker exec: %w", ctx.Err())
		}
		return err
	}
	select {
	case err := <-writeErr:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("docker exec: writing its input: %w", err)
		}
	case <-ctx.Done():
		return fmt.Errorf("docker exec: %w", ctx.Err())
	}
	return nil
}

// demuxTo reads Docker's framed output to its end, stream 1 to stdout and
// stream 2 to stderr.
func demuxTo(r io.Reader, stdout, stderr io.Writer) error {
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("docker exec: a broken frame: %w", err)
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		w := stdout
		if hdr[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, n); err != nil {
			return fmt.Errorf("docker exec: a broken frame: %w", err)
		}
	}
}

// capped keeps the first max bytes written to it and drops the rest.
type capped struct {
	max int
	b   []byte
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (c *capped) String() string { return string(c.b) }

// NetworkSubnets lists the IPv4 ranges of every network on the daemon,
// Hatchyard's or not, so the runner picks app ranges that overlap none
// (internal/subnets). It returns ranges only: no names, ids or labels of
// networks Hatchyard did not make.
func (c *Client) NetworkSubnets(ctx context.Context) ([]string, error) {
	var all []Network
	if err := c.call(ctx, "list network ranges", http.MethodGet, "/networks", url.Values{}, nil, &all); err != nil {
		return nil, err
	}
	var out []string
	for _, n := range all {
		for _, cfg := range n.IPAM.Config {
			if cfg.Subnet != "" {
				out = append(out, cfg.Subnet)
			}
		}
	}
	return out, nil
}
