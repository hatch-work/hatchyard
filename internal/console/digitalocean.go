package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DropletRequest is what the console asks DigitalOcean to create.
type DropletRequest struct {
	Name     string
	Region   string
	Size     string
	Image    string
	UserData string
	Tags     []string
	// Volumes are the ids of block storage volumes to attach at create:
	// the server's data disk (datadisk.go), or none.
	Volumes []string
}

// VolumeRequest is a block storage volume the console asks DigitalOcean to
// create: blank, with no filesystem, so hatchyard up --data-disk auto takes
// it.
type VolumeRequest struct {
	Name   string
	Region string
	SizeGB int
	Tags   []string
}

// Volume is what the console reads back about a block storage volume.
type Volume struct {
	ID         string
	Name       string
	Region     string
	SizeGB     int
	DropletIDs []int64
}

// Droplet is what the console reads back about a droplet.
type Droplet struct {
	ID         int64
	Status     string
	PublicIPv4 string
	Tags       []string
}

// HasTag reports whether the droplet carries tag.
func (d Droplet) HasTag(tag string) bool {
	for _, t := range d.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// DOClient is the part of the DigitalOcean API the console uses. The tests
// use a fake; only the real one (NewDigitalOcean) ever reaches DigitalOcean.
type DOClient interface {
	// CreateDroplet creates one droplet and returns its id.
	CreateDroplet(ctx context.Context, req DropletRequest) (int64, error)
	// Droplet reads one droplet.
	Droplet(ctx context.Context, id int64) (Droplet, error)
	// DeleteDropletsByTag deletes every droplet carrying tag. The console
	// only ever passes an order's own tag.
	DeleteDropletsByTag(ctx context.Context, tag string) error
	// OrderDroplets lists every droplet in the account that carries a tag
	// starting with hatchyard-order-.
	OrderDroplets(ctx context.Context) ([]Droplet, error)
	// DropletsByTag lists the droplets carrying tag, an order's own tag, in
	// one request with no paging (an order has one droplet, or very few).
	DropletsByTag(ctx context.Context, tag string) ([]Droplet, error)
	// VolumesByName lists the block storage volumes named name in region.
	// The console only looks up its own data disks' names.
	VolumesByName(ctx context.Context, name, region string) ([]Volume, error)
	// CreateVolume creates one blank block storage volume.
	CreateVolume(ctx context.Context, req VolumeRequest) (Volume, error)
	// CheckVolumeAccess lists at most one block storage volume and asks
	// for an empty volume action, only to learn whether the token may use
	// volumes and attach them (block_storage_action:create, which a droplet
	// create with volumes needs). It returns DigitalOcean's error, if any;
	// the answers themselves are thrown away.
	CheckVolumeAccess(ctx context.Context) error
	// DropletBandwidth is the droplet's average public bandwidth in Mbps
	// between start and end, in direction "inbound" or "outbound", from
	// DigitalOcean's monitoring. A token without monitoring scope gets
	// 401 or 403 (diskAccessOf reads it as no access).
	DropletBandwidth(ctx context.Context, dropletID int64, direction string, start, end time.Time) (float64, error)
	// There is no call here to detach or delete a volume: DigitalOcean
	// detaches a volume when it destroys its droplet, and the one call
	// that deletes a data disk is diskArchiveDO's, for a stopped server's
	// disk whose snapshot is finished (disksnapshot.go).
}

// orderTag returns the droplet's order tag, if it has one.
func (d Droplet) orderTag() (string, bool) {
	for _, t := range d.Tags {
		if strings.HasPrefix(t, orderTagPrefix) {
			return t, true
		}
	}
	return "", false
}

// errDropletGone is a droplet DigitalOcean no longer has.
var errDropletGone = errors.New("DigitalOcean has no droplet with that id")

// errNotSent is a DigitalOcean request that failed before it was sent.
var errNotSent = errors.New("the request was not sent")

// createRefused reports whether a CreateDroplet error means DigitalOcean
// made nothing: it answered 4xx, or the request was never sent. Every other
// error (a timeout, a reset connection, a 5xx, an answer that could not be
// read) leaves it unknown whether a droplet was made.
func createRefused(err error) bool {
	if errors.Is(err, errNotSent) {
		return true
	}
	var de *doError
	return errors.As(err, &de) && de.status >= 400 && de.status < 500
}

// doTimeout bounds every request to the DigitalOcean API.
const doTimeout = 30 * time.Second

// doAPI is the real DigitalOcean API client. The token is held only here and
// sent only to base, over https.
type doAPI struct {
	base  string
	token string
	http  *http.Client
	// limit is what DigitalOcean's last answer said of the token's rate
	// limit; limitSeen is false before any answer gave it.
	limitMu   sync.Mutex
	limit     doRateLimit
	limitSeen bool
}

// doRateLimit is the token's hourly request budget as one DigitalOcean
// answer gave it: Remaining requests (ratelimit-remaining) until Reset
// (ratelimit-reset; zero when it gave none), read at Seen.
type doRateLimit struct {
	Remaining int
	Reset     time.Time
	Seen      time.Time
}

// doRateLimitReader is a DOClient that remembers the rate limit its last
// answer gave. The real client is one; a client that is not is taken to
// have budget to spare.
type doRateLimitReader interface {
	RateLimit() (doRateLimit, bool)
}

// RateLimit is the rate limit DigitalOcean's latest answer gave, and false
// before any answer gave one.
func (c *doAPI) RateLimit() (doRateLimit, bool) {
	c.limitMu.Lock()
	defer c.limitMu.Unlock()
	return c.limit, c.limitSeen
}

// noteRateLimit remembers the rate limit headers of an answer, if it has
// them.
func (c *doAPI) noteRateLimit(h http.Header) {
	n, err := strconv.Atoi(strings.TrimSpace(h.Get("ratelimit-remaining")))
	if err != nil || n < 0 {
		return
	}
	rl := doRateLimit{Remaining: n, Seen: time.Now()}
	rl.Reset = rateLimitReset(h)
	c.limitMu.Lock()
	defer c.limitMu.Unlock()
	// Answers to calls made at once can arrive out of order: of two with
	// the same reset time, the lower count is the later one.
	if c.limitSeen && rl.Reset.Equal(c.limit.Reset) && rl.Remaining > c.limit.Remaining {
		return
	}
	c.limit, c.limitSeen = rl, true
}

// rateLimitReset is the time in an answer's ratelimit-reset header (Unix
// epoch seconds), or zero when it has none.
func rateLimitReset(h http.Header) time.Time {
	if sec, err := strconv.ParseInt(strings.TrimSpace(h.Get("ratelimit-reset")), 10, 64); err == nil && sec > 0 {
		return time.Unix(sec, 0)
	}
	return time.Time{}
}

// LoadDOToken reads the DigitalOcean API token from a file. Errors name the
// file, never its contents.
func LoadDOToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("the DigitalOcean token file %s does not exist", path)
	}
	if err != nil {
		return "", fmt.Errorf("the DigitalOcean token file %s could not be read; check its permissions", path)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" || len(tok) > 512 || strings.ContainsAny(tok, " \t\r\n") {
		return "", fmt.Errorf("the DigitalOcean token file %s must hold one API token and nothing else", path)
	}
	return tok, nil
}

// NewDigitalOcean is the real client for api.digitalocean.com.
func NewDigitalOcean(token string) DOClient {
	return newDOAPI("https://api.digitalocean.com", token, nil)
}

// newDOAPI builds a client for base, which must be https. hc is for tests
// (an httptest TLS server's client); nil means a plain one.
func newDOAPI(base, token string, hc *http.Client) *doAPI {
	c := &http.Client{}
	if hc != nil {
		*c = *hc
	}
	c.Timeout = doTimeout
	// The token goes only to the address it was meant for.
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("DigitalOcean answered with a redirect, which the console does not follow")
	}
	return &doAPI{base: strings.TrimRight(base, "/"), token: token, http: c}
}

// doError is a failed DigitalOcean request: the status and DigitalOcean's own
// short id and message, with the token scrubbed out.
type doError struct {
	op     string
	status int
	id     string
	msg    string
	// reset, on a 429, is when DigitalOcean's ratelimit-reset header says
	// the limit resets; zero when it gave none.
	reset time.Time
}

func (e *doError) Error() string {
	s := fmt.Sprintf("DigitalOcean %s: status %d", e.op, e.status)
	if e.id != "" {
		s += " (" + e.id + ")"
	}
	if e.msg != "" {
		s += ": " + e.msg
	}
	return s
}

func (c *doAPI) do(ctx context.Context, op, method, path string, body, out any, want ...int) error {
	if !strings.HasPrefix(c.base, "https://") {
		return fmt.Errorf("%w: the DigitalOcean API address must be https", errNotSent)
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("%w: %v", errNotSent, err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return fmt.Errorf("%w: DigitalOcean %s: the request could not be built", errNotSent, op)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// A url.Error names the address, never the header; keep only the
		// cause, scrubbed in case it echoes anything.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("DigitalOcean %s: %s", op, c.scrub(err.Error()))
	}
	defer resp.Body.Close()
	c.noteRateLimit(resp.Header)
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	ok := false
	for _, w := range want {
		ok = ok || resp.StatusCode == w
	}
	if !ok {
		var e struct {
			ID      string `json:"id"`
			Message string `json:"message"`
		}
		json.Unmarshal(raw, &e)
		de := &doError{op: op, status: resp.StatusCode, id: c.scrub(shortText(e.ID, 64)), msg: c.scrub(shortText(e.Message, 200))}
		if resp.StatusCode == http.StatusTooManyRequests {
			de.reset = rateLimitReset(resp.Header)
		}
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%w: %w", errDropletGone, de)
		}
		return de
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("DigitalOcean %s: the answer could not be read", op)
		}
	}
	return nil
}

// scrub removes the token from text that goes into an error.
func (c *doAPI) scrub(s string) string {
	if c.token == "" {
		return s
	}
	return strings.ReplaceAll(s, c.token, "(token)")
}

func shortText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len([]rune(s)) > n {
		return string([]rune(s)[:n]) + "…"
	}
	return s
}

type doDroplet struct {
	ID       int64    `json:"id"`
	Status   string   `json:"status"`
	Tags     []string `json:"tags"`
	Networks struct {
		V4 []struct {
			IP   string `json:"ip_address"`
			Type string `json:"type"`
		} `json:"v4"`
	} `json:"networks"`
}

func (c *doAPI) CreateDroplet(ctx context.Context, r DropletRequest) (int64, error) {
	body := map[string]any{
		"name":       r.Name,
		"region":     r.Region,
		"size":       r.Size,
		"image":      r.Image,
		"user_data":  r.UserData,
		"tags":       r.Tags,
		"ipv6":       false,
		"monitoring": true,
	}
	if len(r.Volumes) > 0 {
		body["volumes"] = r.Volumes
	}
	var out struct {
		Droplet doDroplet `json:"droplet"`
	}
	if err := c.do(ctx, "create droplet", http.MethodPost, "/v2/droplets", body, &out, http.StatusAccepted, http.StatusCreated); err != nil {
		return 0, err
	}
	if out.Droplet.ID <= 0 {
		return 0, errors.New("DigitalOcean create droplet: the answer had no droplet id")
	}
	return out.Droplet.ID, nil
}

func (c *doAPI) Droplet(ctx context.Context, id int64) (Droplet, error) {
	var out struct {
		Droplet doDroplet `json:"droplet"`
	}
	if err := c.do(ctx, "read droplet", http.MethodGet, "/v2/droplets/"+strconv.FormatInt(id, 10), nil, &out, http.StatusOK); err != nil {
		return Droplet{}, err
	}
	return toDroplet(out.Droplet), nil
}

// doPageSize and doMaxPages bound the droplet listing: 200 a page (the API's
// most), at most 50 pages.
const (
	doPageSize = 200
	doMaxPages = 50
)

func (c *doAPI) OrderDroplets(ctx context.Context) ([]Droplet, error) {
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
			if _, ok := dr.orderTag(); ok {
				out = append(out, dr)
			}
		}
		if len(resp.Droplets) < doPageSize {
			return out, nil
		}
	}
	return nil, errors.New("DigitalOcean list droplets: more pages than the console reads")
}

func (c *doAPI) DropletsByTag(ctx context.Context, tag string) ([]Droplet, error) {
	if !strings.HasPrefix(tag, orderTagPrefix) {
		return nil, errors.New("the console only looks droplets up by an order's own tag")
	}
	var resp struct {
		Droplets []doDroplet `json:"droplets"`
	}
	path := fmt.Sprintf("/v2/droplets?tag_name=%s&per_page=%d", url.QueryEscape(tag), doPageSize)
	if err := c.do(ctx, "list droplets by tag", http.MethodGet, path, nil, &resp, http.StatusOK); err != nil {
		return nil, err
	}
	out := make([]Droplet, 0, len(resp.Droplets))
	for _, d := range resp.Droplets {
		if dr := toDroplet(d); dr.HasTag(tag) {
			out = append(out, dr)
		}
	}
	return out, nil
}

func toDroplet(d doDroplet) Droplet {
	out := Droplet{ID: d.ID, Status: d.Status, Tags: d.Tags}
	for _, n := range d.Networks.V4 {
		if n.Type == "public" {
			out.PublicIPv4 = n.IP
			break
		}
	}
	return out
}

func (c *doAPI) DeleteDropletsByTag(ctx context.Context, tag string) error {
	if !strings.HasPrefix(tag, orderTagPrefix) {
		return errors.New("the console only deletes droplets by an order's own tag")
	}
	err := c.do(ctx, "delete droplets", http.MethodDelete, "/v2/droplets?tag_name="+url.QueryEscape(tag), nil, nil, http.StatusNoContent, http.StatusAccepted)
	if errors.Is(err, errDropletGone) {
		return nil // nothing carries the tag: already gone
	}
	return err
}

// volumeNamePrefix starts every data disk's name (datadisk.go). The client
// only looks up and creates volumes whose name starts with it.
const volumeNamePrefix = "hatchyard-data-"

type doVolume struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	SizeGB     int     `json:"size_gigabytes"`
	DropletIDs []int64 `json:"droplet_ids"`
	Region     struct {
		Slug string `json:"slug"`
	} `json:"region"`
}

func toVolume(v doVolume) Volume {
	return Volume{ID: v.ID, Name: v.Name, Region: v.Region.Slug, SizeGB: v.SizeGB, DropletIDs: v.DropletIDs}
}

func (c *doAPI) VolumesByName(ctx context.Context, name, region string) ([]Volume, error) {
	if !strings.HasPrefix(name, volumeNamePrefix) {
		return nil, errors.New("the console only looks up its own data disks")
	}
	var resp struct {
		Volumes []doVolume `json:"volumes"`
	}
	q := url.Values{"name": {name}, "per_page": {strconv.Itoa(doPageSize)}}
	if region != "" {
		q.Set("region", region)
	}
	if err := c.do(ctx, "list volumes", http.MethodGet, "/v2/volumes?"+q.Encode(), nil, &resp, http.StatusOK); err != nil {
		return nil, err
	}
	var out []Volume
	for _, v := range resp.Volumes {
		if v.Name == name {
			out = append(out, toVolume(v))
		}
	}
	return out, nil
}

// CheckVolumeAccess also asks for a volume action with an empty body, since
// a droplet create that lists volumes needs block_storage_action:create
// too, and a token can have block_storage without it. Such a request does
// nothing: DigitalOcean refuses it as incomplete (a 4xx) when the token
// has the scope, and with 401 or 403 when it does not. So any other 4xx
// means the scope is there.
func (c *doAPI) CheckVolumeAccess(ctx context.Context) error {
	if err := c.do(ctx, "list volumes", http.MethodGet, "/v2/volumes?per_page=1", nil, nil, http.StatusOK); err != nil {
		return err
	}
	err := c.do(ctx, "check volume actions", http.MethodPost, "/v2/volumes/actions", struct{}{}, nil, http.StatusOK)
	var de *doError
	if errors.As(err, &de) && de.status >= 400 && de.status < 500 &&
		de.status != http.StatusUnauthorized && de.status != http.StatusForbidden && de.status != http.StatusTooManyRequests {
		return nil
	}
	if err == nil {
		// An empty action was accepted: never expected, but the scope
		// is plainly there.
		return nil
	}
	return err
}

func (c *doAPI) CreateVolume(ctx context.Context, r VolumeRequest) (Volume, error) {
	if !strings.HasPrefix(r.Name, volumeNamePrefix) {
		return Volume{}, fmt.Errorf("%w: the console only creates its own data disks", errNotSent)
	}
	// No filesystem_type: the disk stays blank, which is what
	// hatchyard up --data-disk auto looks for.
	body := map[string]any{
		"name":           r.Name,
		"region":         r.Region,
		"size_gigabytes": r.SizeGB,
		"description":    "Hatchyard data disk",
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

// errNoBandwidth is a bandwidth answer with no numbers in it, such as for a
// droplet made moments ago.
var errNoBandwidth = errors.New("DigitalOcean read bandwidth: the answer had no numbers")

// DropletBandwidth reads /v2/monitoring/metrics/droplet/bandwidth for the
// droplet's public interface. The values are in megabits per second:
// "The metrics in the response body are in megabits per second (Mbps)."
// (https://docs.digitalocean.com/reference/api/reference/monitoring/, Get
// Droplet Bandwidth Metrics), so they are averaged as they are. Each value
// is [unix time, "number as a string"].
func (c *doAPI) DropletBandwidth(ctx context.Context, dropletID int64, direction string, start, end time.Time) (float64, error) {
	if direction != "inbound" && direction != "outbound" {
		return 0, fmt.Errorf("%w: the bandwidth direction must be inbound or outbound", errNotSent)
	}
	q := url.Values{
		"host_id":   {strconv.FormatInt(dropletID, 10)},
		"interface": {"public"},
		"direction": {direction},
		"start":     {strconv.FormatInt(start.Unix(), 10)},
		"end":       {strconv.FormatInt(end.Unix(), 10)},
	}
	var resp struct {
		Data struct {
			Result []struct {
				Values [][2]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := c.do(ctx, "read bandwidth", http.MethodGet, "/v2/monitoring/metrics/droplet/bandwidth?"+q.Encode(), nil, &resp, http.StatusOK); err != nil {
		return 0, err
	}
	// Each series (one per public interface) is averaged over the window,
	// and the series are added up.
	var total float64
	var series int
	for _, r := range resp.Data.Result {
		var sum float64
		var n int
		for _, v := range r.Values {
			var text string
			if err := json.Unmarshal(v[1], &text); err != nil {
				continue
			}
			f, err := strconv.ParseFloat(text, 64)
			if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			sum += f
			n++
		}
		if n > 0 {
			total += sum / float64(n)
			series++
		}
	}
	if series == 0 {
		return 0, errNoBandwidth
	}
	return total, nil
}
