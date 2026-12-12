package dockerapi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
)

// Container is what the client reads of a container.
type Container struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Image  string `json:"Image"`
	Config struct {
		Image  string            `json:"Image"`
		User   string            `json:"User"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	State           ContainerState `json:"State"`
	NetworkSettings struct {
		Networks map[string]struct {
			Aliases []string `json:"Aliases"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// ContainerState is a container's run state.
type ContainerState struct {
	// Status is created, running, paused, restarting, removing, exited or
	// dead.
	Status    string  `json:"Status"`
	Running   bool    `json:"Running"`
	ExitCode  int     `json:"ExitCode"`
	Error     string  `json:"Error"`
	OOMKilled bool    `json:"OOMKilled"`
	Health    *Health `json:"Health"`
}

// Health is a container's health check state.
type Health struct {
	// Status is starting, healthy or unhealthy.
	Status        string `json:"Status"`
	FailingStreak int    `json:"FailingStreak"`
	Log           []struct {
		ExitCode int    `json:"ExitCode"`
		Output   string `json:"Output"`
	} `json:"Log"`
}

// ContainerSummary is one container of a list.
type ContainerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Status string            `json:"Status"`
	Labels map[string]string `json:"Labels"`
}

// CreateContainer checks spec against p with dockerguard.Check and, only
// if it passes, checks every named volume it mounts and the network it
// joins are Hatchyard's own for this app, then creates it. It returns the
// new container's id. This is the only way the client creates a container.
func (c *Client) CreateContainer(ctx context.Context, spec dockerguard.ContainerSpec, p dockerguard.Profile) (string, error) {
	if err := dockerguard.Check(spec, p); err != nil {
		return "", err
	}
	if err := checkID("container", spec.Name); err != nil {
		return "", err
	}
	for _, m := range spec.HostConfig.Mounts {
		if m.Type != "volume" {
			continue
		}
		want := map[string]string{dockerguard.LabelApp: p.App}
		if m.Source == dockerguard.ProbeVolume {
			want = map[string]string{dockerguard.LabelRole: dockerguard.RoleProbe}
		}
		v, err := c.inspectVolume(ctx, m.Source)
		if err != nil {
			return "", fmt.Errorf("the container %s mounts the volume %s: %w", spec.Name, m.Source, err)
		}
		if !hasLabels(v.Labels, want) {
			return "", fmt.Errorf("the container %s mounts the volume %s, which is not this app's: %w", spec.Name, m.Source, ErrNotManaged)
		}
	}
	// The host's network is not one Hatchyard made; Check let it through for
	// the netguard container alone.
	if n := spec.HostConfig.NetworkMode; n != "" && n != "none" && !(n == "host" && p.Kind == dockerguard.KindNetguard) {
		net, err := c.inspectNetwork(ctx, n)
		if err != nil {
			return "", fmt.Errorf("the container %s joins the network %s: %w", spec.Name, n, err)
		}
		if !hasLabels(net.Labels, nil) {
			return "", fmt.Errorf("the container %s joins the network %s: %w", spec.Name, n, ErrNotManaged)
		}
	}
	var out struct {
		ID       string   `json:"Id"`
		Warnings []string `json:"Warnings"`
	}
	q := url.Values{"name": {spec.Name}}
	if err := c.call(ctx, "create container "+spec.Name, http.MethodPost, "/containers/create", q, spec, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// InspectContainer reads a container Hatchyard made. Any other container
// is ErrNotManaged.
func (c *Client) InspectContainer(ctx context.Context, id string) (Container, error) {
	var ct Container
	if err := checkID("container", id); err != nil {
		return ct, err
	}
	if err := c.call(ctx, "inspect container "+id, http.MethodGet, "/containers/"+id+"/json", nil, nil, &ct); err != nil {
		return ct, err
	}
	if !hasLabels(ct.Config.Labels, nil) {
		return Container{}, fmt.Errorf("container %s: %w", id, ErrNotManaged)
	}
	return ct, nil
}

// changeable reads a container and refuses one Hatchyard did not make,
// and Hatchyard's own (standalone, the runner, the proxy), which docker
// compose looks after.
func (c *Client) changeable(ctx context.Context, id string) (Container, error) {
	ct, err := c.InspectContainer(ctx, id)
	if err != nil {
		return ct, err
	}
	if own(ct.Config.Labels) {
		return ct, fmt.Errorf("container %s is Hatchyard's own, which docker compose looks after: %w", id, ErrNotManaged)
	}
	return ct, nil
}

// own reports whether labels mark one of Hatchyard's own objects. The
// one-shot netguard container is Hatchyard's, but the runner makes and
// removes it, not compose (found live).
func own(labels map[string]string) bool {
	if labels[dockerguard.LabelRole] == dockerguard.RoleNetguard {
		return false
	}
	return labels[dockerguard.LabelApp] == dockerguard.AppHatchyard || labels[dockerguard.LabelRole] == dockerguard.RoleCaddy
}

// StartContainer starts a container Hatchyard made. Starting a running one
// is not an error.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	if _, err := c.changeable(ctx, id); err != nil {
		return err
	}
	return c.call(ctx, "start container "+id, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
}

// StopContainer stops a container Hatchyard made, giving it grace to stop
// before it is killed. Stopping a stopped one is not an error.
func (c *Client) StopContainer(ctx context.Context, id string, grace time.Duration) error {
	if _, err := c.changeable(ctx, id); err != nil {
		return err
	}
	secs := int(grace / time.Second)
	// The daemon waits grace before it kills; the call needs longer.
	ctx, cancel := c.withDeadline(ctx, c.Timeout+grace)
	defer cancel()
	return c.call(ctx, "stop container "+id, http.MethodPost, "/containers/"+id+"/stop", url.Values{"t": {strconv.Itoa(secs)}}, nil, nil)
}

// RestartContainer restarts a container Hatchyard made.
func (c *Client) RestartContainer(ctx context.Context, id string, grace time.Duration) error {
	if _, err := c.changeable(ctx, id); err != nil {
		return err
	}
	ctx, cancel := c.withDeadline(ctx, c.Timeout+grace)
	defer cancel()
	return c.call(ctx, "restart container "+id, http.MethodPost, "/containers/"+id+"/restart", url.Values{"t": {strconv.Itoa(int(grace / time.Second))}}, nil, nil)
}

// RenameContainer renames a container Hatchyard made, such as <name> to
// <name>-prev during a deploy.
func (c *Client) RenameContainer(ctx context.Context, id, name string) error {
	if !strings.HasPrefix(name, "hy-") {
		return fmt.Errorf("%q is not a name Hatchyard gives a container", name)
	}
	if err := checkID("container", name); err != nil {
		return err
	}
	if _, err := c.changeable(ctx, id); err != nil {
		return err
	}
	return c.call(ctx, "rename container "+id, http.MethodPost, "/containers/"+id+"/rename", url.Values{"name": {name}}, nil, nil)
}

// RemoveContainer removes a container Hatchyard made. force stops it first
// if it runs. Its named volumes are never removed with it, and neither are
// anonymous ones: data goes only through RemoveVolume.
func (c *Client) RemoveContainer(ctx context.Context, id string, force bool) error {
	if _, err := c.changeable(ctx, id); err != nil {
		return err
	}
	q := url.Values{"v": {"false"}, "force": {strconv.FormatBool(force)}}
	return c.call(ctx, "remove container "+id, http.MethodDelete, "/containers/"+id, q, nil, nil)
}

// ListContainers lists the containers Hatchyard made that carry every
// label in labels, stopped ones too.
func (c *Client) ListContainers(ctx context.Context, labels map[string]string) ([]ContainerSummary, error) {
	f, err := labelFilter(labels)
	if err != nil {
		return nil, err
	}
	var all []ContainerSummary
	if err := c.call(ctx, "list containers", http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {f}}, nil, &all); err != nil {
		return nil, err
	}
	// The daemon filtered; check again, so a daemon that ignored the
	// filter cannot hand back containers that are not ours.
	out := all[:0]
	for _, ct := range all {
		if hasLabels(ct.Labels, labels) {
			out = append(out, ct)
		}
	}
	return out, nil
}

// MaxLogBytes caps what LogTail returns.
const MaxLogBytes = 256 << 10

// LogTail returns the last lines of a container's output, stdout and
// stderr interleaved, at most MaxLogBytes.
func (c *Client) LogTail(ctx context.Context, id string, lines int) (string, error) {
	if _, err := c.InspectContainer(ctx, id); err != nil {
		return "", err
	}
	lines = min(max(lines, 1), 5000)
	ctx, cancel := c.withDeadline(ctx, c.Timeout)
	defer cancel()
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {strconv.Itoa(lines)}}
	resp, err := c.request(ctx, "logs "+id, http.MethodGet, "/containers/"+id+"/logs", q, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	// A container without a terminal sends its output in frames; one with
	// a terminal sends it raw. Hatchyard never gives a container a
	// terminal, but read both.
	if resp.Header.Get("Content-Type") == "application/vnd.docker.raw-stream" {
		b, err := io.ReadAll(io.LimitReader(resp.Body, MaxLogBytes))
		return string(b), err
	}
	return demux(resp.Body, MaxLogBytes)
}

// demux reads Docker's framed output (an 8-byte header per frame: stream,
// three zero bytes, a big-endian length) and returns the payloads joined,
// at most limit bytes.
func demux(r io.Reader, limit int) (string, error) {
	var out strings.Builder
	hdr := make([]byte, 8)
	for out.Len() < limit {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return out.String(), fmt.Errorf("docker logs: a broken frame: %w", err)
		}
		n := int(binary.BigEndian.Uint32(hdr[4:]))
		take := min(n, limit-out.Len())
		buf := make([]byte, take)
		if _, err := io.ReadFull(r, buf); err != nil {
			return out.String(), fmt.Errorf("docker logs: a broken frame: %w", err)
		}
		out.Write(buf)
		if take < n {
			break
		}
	}
	return out.String(), nil
}

// ErrUnhealthy is a container whose health check failed, or that stopped,
// while WaitHealthy waited.
var ErrUnhealthy = errors.New("not healthy")

// WaitHealthy waits up to timeout for a container Hatchyard made to be
// healthy, reading its state every poll. A container without a health
// check counts as healthy once it runs. It returns ErrUnhealthy (wrapped,
// with the last check's output) when the check fails or the container
// stops, and the context's error when the time is up.
func (c *Client) WaitHealthy(ctx context.Context, id string, timeout, poll time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if poll <= 0 {
		poll = time.Second
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		ct, err := c.InspectContainer(ctx, id)
		if err != nil {
			return err
		}
		st := ct.State
		switch {
		case st.Status == "exited" || st.Status == "dead":
			return fmt.Errorf("container %s stopped with exit code %d: %w", id, st.ExitCode, ErrUnhealthy)
		case st.Health == nil && st.Running:
			return nil
		case st.Health != nil && st.Health.Status == "healthy":
			return nil
		case st.Health != nil && st.Health.Status == "unhealthy":
			last := ""
			if n := len(st.Health.Log); n > 0 {
				last = strings.TrimSpace(st.Health.Log[n-1].Output)
			}
			return fmt.Errorf("container %s failed its health check (%s): %w", id, last, ErrUnhealthy)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("container %s was not healthy in %s: %w", id, timeout, ctx.Err())
		case <-t.C:
		}
	}
}
