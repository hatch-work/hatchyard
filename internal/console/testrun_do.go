package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// The DigitalOcean calls only test runs make (testrun.go). They live apart
// from DOClient so a test run can never reach a customer's server or data
// disk: every one of them refuses a tag or a volume name that does not
// start with testRunPrefix, which no order tag and no customer data disk
// starts with.

// testRunPrefix starts every test run server's tag and its data disk's
// name. An order's tag starts with orderTagPrefix, and a customer's data
// disk with volumeNamePrefix, so neither ever matches it.
const testRunPrefix = "hatchyard-testrun-"

// testRunTag is the tag of run id's server.
func testRunTag(id string) string { return testRunPrefix + id }

// testRunVolumeName is the name of run id's data disk.
func testRunVolumeName(id string) string { return testRunPrefix + id }

// testRunDO is what a test run needs of DigitalOcean on top of DOClient.
// The real client (doAPI) has it; a console whose client lacks it runs no
// test runs.
type testRunDO interface {
	DOClient
	// TestRunDroplets lists every droplet that carries a tag starting with
	// testRunPrefix.
	TestRunDroplets(ctx context.Context) ([]Droplet, error)
	// DeleteTestRunDroplets deletes every droplet carrying tag, which must
	// start with testRunPrefix.
	DeleteTestRunDroplets(ctx context.Context, tag string) error
	// CreateTestRunVolume creates a blank volume whose name starts with
	// testRunPrefix.
	CreateTestRunVolume(ctx context.Context, req VolumeRequest) (Volume, error)
	// TestRunVolumes lists every volume whose name starts with
	// testRunPrefix.
	TestRunVolumes(ctx context.Context) ([]Volume, error)
	// DeleteTestRunVolume deletes volume id after reading it back and
	// finding its name starts with testRunPrefix. One that is gone already
	// is not an error.
	DeleteTestRunVolume(ctx context.Context, id string) error
}

// volumeIDShape is a DigitalOcean volume id: a UUID.
var volumeIDShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (d Droplet) testRunTag() (string, bool) {
	for _, t := range d.Tags {
		if strings.HasPrefix(t, testRunPrefix) {
			return t, true
		}
	}
	return "", false
}

func (c *doAPI) TestRunDroplets(ctx context.Context) ([]Droplet, error) {
	var out []Droplet
	for page := 1; page <= doMaxPages; page++ {
		var resp struct {
			Droplets []doDroplet `json:"droplets"`
		}
		path := fmt.Sprintf("/v2/droplets?per_page=%d&page=%d", doPageSize, page)
		if err := c.do(ctx, "list droplets", http.MethodGet, path, nil, &resp, http.StatusOK); err != nil {
			return nil, err
		}
		for _, d := range resp.Droplets {
			dr := toDroplet(d)
			if _, ok := dr.testRunTag(); ok {
				out = append(out, dr)
			}
		}
		if len(resp.Droplets) < doPageSize {
			return out, nil
		}
	}
	return nil, errors.New("DigitalOcean list droplets: more pages than the console reads")
}

func (c *doAPI) DeleteTestRunDroplets(ctx context.Context, tag string) error {
	if !strings.HasPrefix(tag, testRunPrefix) || len(tag) == len(testRunPrefix) {
		return fmt.Errorf("%w: a test run only deletes servers by a test run's own tag", errNotSent)
	}
	err := c.do(ctx, "delete droplets", http.MethodDelete, "/v2/droplets?tag_name="+url.QueryEscape(tag), nil, nil, http.StatusNoContent, http.StatusAccepted)
	if errors.Is(err, errDropletGone) {
		return nil
	}
	return err
}

func (c *doAPI) CreateTestRunVolume(ctx context.Context, r VolumeRequest) (Volume, error) {
	if !strings.HasPrefix(r.Name, testRunPrefix) {
		return Volume{}, fmt.Errorf("%w: a test run only creates its own data disks", errNotSent)
	}
	body := map[string]any{
		"name":           r.Name,
		"region":         r.Region,
		"size_gigabytes": r.SizeGB,
		"description":    "Hatchyard test run data disk",
		"tags":           r.Tags,
	}
	var out struct {
		Volume doVolume `json:"volume"`
	}
	if err := c.do(ctx, "create volume", http.MethodPost, "/v2/volumes", body, &out, http.StatusCreated, http.StatusAccepted); err != nil {
		return Volume{}, err
	}
	if out.Volume.ID == "" {
		return Volume{}, errors.New("DigitalOcean create volume: the answer had no volume id")
	}
	return toVolume(out.Volume), nil
}

func (c *doAPI) TestRunVolumes(ctx context.Context) ([]Volume, error) {
	var out []Volume
	for page := 1; page <= doMaxPages; page++ {
		var resp struct {
			Volumes []doVolume `json:"volumes"`
		}
		path := fmt.Sprintf("/v2/volumes?per_page=%d&page=%d", doPageSize, page)
		if err := c.do(ctx, "list volumes", http.MethodGet, path, nil, &resp, http.StatusOK); err != nil {
			return nil, err
		}
		for _, v := range resp.Volumes {
			if strings.HasPrefix(v.Name, testRunPrefix) {
				out = append(out, toVolume(v))
			}
		}
		if len(resp.Volumes) < doPageSize {
			return out, nil
		}
	}
	return nil, errors.New("DigitalOcean list volumes: more pages than the console reads")
}

func (c *doAPI) DeleteTestRunVolume(ctx context.Context, id string) error {
	if !volumeIDShape.MatchString(id) {
		return fmt.Errorf("%w: that is not a volume id", errNotSent)
	}
	var got struct {
		Volume doVolume `json:"volume"`
	}
	err := c.do(ctx, "read volume", http.MethodGet, "/v2/volumes/"+id, nil, &got, http.StatusOK)
	if errors.Is(err, errDropletGone) {
		return nil // a 404: gone already
	}
	if err != nil {
		return err
	}
	if !strings.HasPrefix(got.Volume.Name, testRunPrefix) {
		return fmt.Errorf("%w: volume %s is not a test run's data disk", errNotSent, id)
	}
	err = c.do(ctx, "delete volume", http.MethodDelete, "/v2/volumes/"+id, nil, nil, http.StatusNoContent)
	if errors.Is(err, errDropletGone) {
		return nil
	}
	return err
}
