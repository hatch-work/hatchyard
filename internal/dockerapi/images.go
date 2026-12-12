package dockerapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
)

const (
	managedLabel = dockerguard.LabelManaged
	managedValue = dockerguard.ManagedValue
	probeVolume  = dockerguard.ProbeVolume
)

// PullProgress is one progress line of an image pull.
type PullProgress struct {
	// ID is the layer, or empty for a line about the whole image.
	ID     string
	Status string
	// Current and Total are bytes of the layer, when known.
	Current, Total int64
}

// Image is what the client reads of an image.
type Image struct {
	ID           string   `json:"Id"`
	RepoDigests  []string `json:"RepoDigests"`
	Architecture string   `json:"Architecture"`
	Os           string   `json:"Os"`
	Size         int64    `json:"Size"`
	Config       struct {
		// Volumes are the image's own VOLUME lines. Docker makes an
		// anonymous volume for each one that no mount covers, so the
		// runtime reads them after the pull (section 11 of the spec).
		Volumes map[string]struct{} `json:"Volumes"`
	} `json:"Config"`
}

// splitRef splits an image reference pinned by digest into the repository
// (without any tag) and the digest.
func splitRef(ref string) (repo, digest string, err error) {
	if !dockerguard.Pinned(ref) {
		return "", "", fmt.Errorf("the image %q is not pinned by digest; Hatchyard pulls images only by digest", ref)
	}
	name, digest, _ := strings.Cut(ref, "@")
	// A tag is a colon after the last slash (a colon before it is a
	// registry's port).
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name, digest, nil
}

// PullImage pulls ref, which must be pinned by digest, reporting progress
// to progress (which may be nil), and checks the daemon holds that digest
// afterwards. The pull has the client's PullTimeout unless ctx has a
// deadline of its own.
func (c *Client) PullImage(ctx context.Context, ref string, progress func(PullProgress)) error {
	repo, digest, err := splitRef(ref)
	if err != nil {
		return err
	}
	ctx, cancel := c.withDeadline(ctx, c.PullTimeout)
	defer cancel()
	q := url.Values{"fromImage": {repo}, "tag": {digest}}
	resp, err := c.request(ctx, "pull "+ref, http.MethodPost, "/images/create", q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// The answer is a stream of JSON messages; an error arrives as one of
	// them, with HTTP 200.
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			ID             string `json:"id"`
			Status         string `json:"status"`
			ProgressDetail struct {
				Current int64 `json:"current"`
				Total   int64 `json:"total"`
			} `json:"progressDetail"`
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("docker pull %s: the pull stopped: %w", ref, err)
		}
		if m.Error != "" || m.ErrorDetail.Message != "" {
			msg := m.ErrorDetail.Message
			if msg == "" {
				msg = m.Error
			}
			return fmt.Errorf("docker pull %s: %s", ref, msg)
		}
		if progress != nil {
			progress(PullProgress{ID: m.ID, Status: m.Status, Current: m.ProgressDetail.Current, Total: m.ProgressDetail.Total})
		}
	}
	img, err := c.InspectImage(ctx, ref)
	if err != nil {
		return fmt.Errorf("docker pull %s: the image is not there after the pull: %w", ref, err)
	}
	for _, d := range img.RepoDigests {
		if strings.HasSuffix(d, "@"+digest) {
			return nil
		}
	}
	return fmt.Errorf("docker pull %s: the daemon does not hold the digest %s after the pull", ref, digest)
}

// InspectImage reads the image ref, which must be pinned by digest.
func (c *Client) InspectImage(ctx context.Context, ref string) (Image, error) {
	var img Image
	if !dockerguard.Pinned(ref) {
		return img, fmt.Errorf("the image %q is not pinned by digest", ref)
	}
	// The reference goes in the path with its slashes, as Docker expects;
	// Pinned allows no character that needs escaping.
	err := c.call(ctx, "inspect image "+ref, http.MethodGet, "/images/"+ref+"/json", nil, nil, &img)
	return img, err
}
