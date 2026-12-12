package dockerapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// VolumeSpec is a named volume Hatchyard makes, with the local driver.
type VolumeSpec struct {
	// Name starts with "hy-", or is dockerguard.ProbeVolume.
	Name string
	// Labels must carry LabelManaged and LabelApp.
	Labels map[string]string
}

// Volume is what the client reads of a volume.
type Volume struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Mountpoint string            `json:"Mountpoint"`
	CreatedAt  string            `json:"CreatedAt"`
	Labels     map[string]string `json:"Labels"`
}

// CreateVolume makes a named volume. Making one that exists with the same
// labels is not an error (Docker answers with the existing one); one that
// exists without Hatchyard's labels is ErrNotManaged.
func (c *Client) CreateVolume(ctx context.Context, s VolumeSpec) (Volume, error) {
	var v Volume
	name := s.Name
	if name == probeVolume {
		name = "hy-" + name // checkLabels wants the prefix; the probe volume is ours too
	}
	if err := checkLabels("volume", name, s.Labels); err != nil {
		return v, err
	}
	body := map[string]any{"Name": s.Name, "Driver": "local", "Labels": s.Labels}
	if err := c.call(ctx, "create volume "+s.Name, http.MethodPost, "/volumes/create", nil, body, &v); err != nil {
		return v, err
	}
	if !hasLabels(v.Labels, s.Labels) {
		return Volume{}, fmt.Errorf("the volume %s exists already and is not Hatchyard's: %w", s.Name, ErrNotManaged)
	}
	return v, nil
}

// inspectVolume reads any volume, for the checks that refuse the ones
// Hatchyard did not make.
func (c *Client) inspectVolume(ctx context.Context, name string) (Volume, error) {
	var v Volume
	if err := checkID("volume", name); err != nil {
		return v, err
	}
	err := c.call(ctx, "inspect volume "+name, http.MethodGet, "/volumes/"+name, nil, nil, &v)
	return v, err
}

// InspectVolume reads a volume Hatchyard made; any other is ErrNotManaged.
func (c *Client) InspectVolume(ctx context.Context, name string) (Volume, error) {
	v, err := c.inspectVolume(ctx, name)
	if err != nil {
		return v, err
	}
	if !hasLabels(v.Labels, nil) {
		return Volume{}, fmt.Errorf("volume %s: %w", name, ErrNotManaged)
	}
	return v, nil
}

// RemoveVolume removes a volume Hatchyard made, and its data with it. Only
// an explicit purge calls this: kept data is never deleted on its own.
func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	v, err := c.InspectVolume(ctx, name)
	if err != nil {
		return err
	}
	if own(v.Labels) {
		return fmt.Errorf("volume %s is Hatchyard's own: %w", name, ErrNotManaged)
	}
	return c.call(ctx, "remove volume "+name, http.MethodDelete, "/volumes/"+name, url.Values{"force": {"false"}}, nil, nil)
}

// ListVolumes lists the volumes Hatchyard made that carry every label in
// labels.
func (c *Client) ListVolumes(ctx context.Context, labels map[string]string) ([]Volume, error) {
	f, err := labelFilter(labels)
	if err != nil {
		return nil, err
	}
	var out struct {
		Volumes []Volume `json:"Volumes"`
	}
	if err := c.call(ctx, "list volumes", http.MethodGet, "/volumes", url.Values{"filters": {f}}, nil, &out); err != nil {
		return nil, err
	}
	vs := out.Volumes[:0]
	for _, v := range out.Volumes {
		if hasLabels(v.Labels, labels) {
			vs = append(vs, v)
		}
	}
	return vs, nil
}
