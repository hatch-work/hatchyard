package registrygc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/registryauth"
)

// Registry is what the cleanup needs of the registry.
type Registry interface {
	// Repositories lists the registry's repositories.
	Repositories(ctx context.Context) ([]string, error)
	// Tags lists a repository's tags.
	Tags(ctx context.Context, repo string) ([]string, error)
	// Digest is the digest of the manifest a tag points to.
	Digest(ctx context.Context, repo, tag string) (string, error)
	// Delete deletes a manifest by digest, with every tag pointing to it.
	// A manifest already gone is no error.
	Delete(ctx context.Context, repo, digest string) error
	// Exists reports whether repo still holds the manifest digest.
	Exists(ctx context.Context, repo, digest string) (bool, error)
	// Created is the image's own creation time, from its config (the
	// first image of an index); an error when it cannot be read.
	Created(ctx context.Context, repo, digest string) (time.Time, error)
}

// ErrDeleteOff is returned, wrapped, when the registry refuses deletes:
// its settings still say delete: enabled: false (a registry that has not
// restarted since its settings changed).
var ErrDeleteOff = errors.New("the registry does not allow deletes yet: it allows them once it restarts with its new settings (hatchyard add registry)")

// manifestTypes are the manifests the registry may hold; the HEAD that
// reads a tag's digest accepts each, so the registry never converts one.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// pageSize and maxPages bound the catalog's and a tag list's pages.
const (
	pageSize = 1000
	maxPages = 100
)

// Client talks to the registry's API with tokens the gateway signs itself.
type Client struct {
	// Base is the registry's address, such as http://<Host>.
	Base string
	// Token returns a cleanup token: the catalog when catalog is set, and
	// pull and delete on repo when repo is not "" (registryauth.IssueCleanup).
	Token func(ctx context.Context, catalog bool, repo string) (string, error)
	// HTTP is the client; nil is one with a 30 second timeout that never
	// follows redirects.
	HTTP *http.Client
}

// NewClient is a Client for the in-cluster registry, signing its tokens
// with seed() (the gateway's registry token seed).
func NewClient(seed func(ctx context.Context) (string, error)) *Client {
	return &Client{
		Base: "http://" + Host,
		Token: func(ctx context.Context, catalog bool, repo string) (string, error) {
			s, err := seed(ctx)
			if err != nil {
				return "", err
			}
			return registryauth.IssueCleanup(s, catalog, repo, time.Now())
		},
	}
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// do sends one request with a token for (catalog, repo).
func (c *Client) do(ctx context.Context, method, path string, catalog bool, repo string, accept string) (*http.Response, error) {
	tok, err := c.Token(ctx, catalog, repo)
	if err != nil {
		return nil, fmt.Errorf("could not sign a registry token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.Base, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("the registry could not be reached: %w", err)
	}
	return resp, nil
}

// statusErr is a plain error for a status the caller did not expect.
func statusErr(what string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	return fmt.Errorf("%s: the registry answered %d %s", what, resp.StatusCode, strings.TrimSpace(string(body)))
}

// nextPage is the path of the Link header's next page, or "". Only a path
// of the registry's own API is followed.
func nextPage(resp *http.Response) string {
	link := resp.Header.Get("Link")
	if link == "" || !strings.Contains(link, `rel="next"`) {
		return ""
	}
	start, end := strings.Index(link, "<"), strings.Index(link, ">")
	if start < 0 || end <= start {
		return ""
	}
	u, err := url.Parse(link[start+1 : end])
	if err != nil || u.Host != "" || !strings.HasPrefix(u.Path, "/v2/") {
		return ""
	}
	return u.RequestURI()
}

// list reads every page of a list answer into field.
func (c *Client) list(ctx context.Context, path string, catalog bool, repo, what string, field func([]byte) ([]string, error)) ([]string, error) {
	var out []string
	for page := 0; path != ""; page++ {
		if page >= maxPages {
			return nil, fmt.Errorf("%s: more than %d pages", what, maxPages)
		}
		resp, err := c.do(ctx, http.MethodGet, path, catalog, repo, "")
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusNotFound && repo != "" {
			resp.Body.Close()
			return nil, nil // the repository has no tags left
		}
		if resp.StatusCode != http.StatusOK {
			err := statusErr(what, resp)
			resp.Body.Close()
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		names, err := field(body)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		out = append(out, names...)
		path = nextPage(resp)
	}
	return out, nil
}

// Repositories lists the catalog.
func (c *Client) Repositories(ctx context.Context) ([]string, error) {
	return c.list(ctx, fmt.Sprintf("/v2/_catalog?n=%d", pageSize), true, "", "the registry's catalog", func(b []byte) ([]string, error) {
		var v struct {
			Repositories []string `json:"repositories"`
		}
		err := json.Unmarshal(b, &v)
		return v.Repositories, err
	})
}

// Tags lists repo's tags.
func (c *Client) Tags(ctx context.Context, repo string) ([]string, error) {
	if !registryauth.ValidRepository(repo) {
		return nil, fmt.Errorf("%q is not a repository the cleanup may name", repo)
	}
	return c.list(ctx, fmt.Sprintf("/v2/%s/tags/list?n=%d", repo, pageSize), false, repo, "the tags of "+repo, func(b []byte) ([]string, error) {
		var v struct {
			Tags []string `json:"tags"`
		}
		err := json.Unmarshal(b, &v)
		return v.Tags, err
	})
}

// tagOK is the registry's grammar for a tag.
func tagOK(t string) bool {
	if t == "" || len(t) > 128 {
		return false
	}
	for i, r := range t {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || (i > 0 && (r == '.' || r == '-'))
		if !ok {
			return false
		}
	}
	return true
}

// Digest reads the digest of the manifest tag points to.
func (c *Client) Digest(ctx context.Context, repo, tag string) (string, error) {
	if !registryauth.ValidRepository(repo) || !tagOK(tag) {
		return "", fmt.Errorf("%s:%s is not an image the cleanup may name", repo, tag)
	}
	resp, err := c.do(ctx, http.MethodHead, "/v2/"+repo+"/manifests/"+tag, false, repo, manifestTypes)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", nil // deleted since the tags were listed
	}
	if resp.StatusCode != http.StatusOK {
		return "", statusErr("the manifest of "+repo+":"+tag, resp)
	}
	d := resp.Header.Get("Docker-Content-Digest")
	if !DigestOK(d) {
		return "", fmt.Errorf("the registry gave %s:%s no sha256 digest", repo, tag)
	}
	return d, nil
}

// Delete deletes repo's manifest digest.
func (c *Client) Delete(ctx context.Context, repo, digest string) error {
	if !registryauth.ValidRepository(repo) || !DigestOK(digest) {
		return fmt.Errorf("%s@%s is not an image the cleanup may delete", repo, digest)
	}
	resp, err := c.do(ctx, http.MethodDelete, "/v2/"+repo+"/manifests/"+digest, false, repo, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusOK, http.StatusNotFound:
		return nil
	case http.StatusMethodNotAllowed:
		return ErrDeleteOff
	}
	return statusErr("deleting "+repo+"@"+digest, resp)
}

// Inventory lists every manifest a tag points to in repos, with its tags.
// FirstSeen is left zero for the caller to fill in.
func Inventory(ctx context.Context, r Registry, repos []string) ([]Manifest, error) {
	var out []Manifest
	for _, repo := range repos {
		if !registryauth.ValidRepository(repo) {
			continue // not one of Hatchyard's images: never touched
		}
		tags, err := r.Tags(ctx, repo)
		if err != nil {
			return nil, err
		}
		byDigest := map[string]int{}
		for _, t := range tags {
			d, err := r.Digest(ctx, repo, t)
			if err != nil {
				return nil, err
			}
			if d == "" {
				continue
			}
			if i, ok := byDigest[d]; ok {
				out[i].Tags = append(out[i].Tags, t)
				continue
			}
			byDigest[d] = len(out)
			out = append(out, Manifest{Repository: repo, Digest: d, Tags: []string{t}})
		}
	}
	return out, nil
}

// Exists reports whether repo still holds the manifest digest.
func (c *Client) Exists(ctx context.Context, repo, digest string) (bool, error) {
	if !registryauth.ValidRepository(repo) || !DigestOK(digest) {
		return false, fmt.Errorf("%s@%s is not an image the cleanup may name", repo, digest)
	}
	resp, err := c.do(ctx, http.MethodHead, "/v2/"+repo+"/manifests/"+digest, false, repo, manifestTypes)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, statusErr("the manifest of "+repo+"@"+digest, resp)
}

// maxDoc bounds a manifest or config the cleanup reads.
const maxDoc = 4 << 20

// fetch reads one document of repo (a manifest or a blob) by digest.
func (c *Client) fetch(ctx context.Context, repo, kind, digest string) ([]byte, error) {
	if !DigestOK(digest) {
		return nil, fmt.Errorf("%q is not a sha256 digest", digest)
	}
	accept := ""
	if kind == "manifests" {
		accept = manifestTypes
	}
	resp, err := c.do(ctx, http.MethodGet, "/v2/"+repo+"/"+kind+"/"+digest, false, repo, accept)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusErr("the "+kind+" "+repo+"@"+digest, resp)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxDoc))
}

// Created reads the image's creation time from its config: for an index,
// the first image's.
func (c *Client) Created(ctx context.Context, repo, digest string) (time.Time, error) {
	if !registryauth.ValidRepository(repo) {
		return time.Time{}, fmt.Errorf("%q is not a repository the cleanup may name", repo)
	}
	var m struct {
		Config    struct{ Digest string }   `json:"config"`
		Manifests []struct{ Digest string } `json:"manifests"`
	}
	for range 2 { // an index, then its first image
		raw, err := c.fetch(ctx, repo, "manifests", digest)
		if err != nil {
			return time.Time{}, err
		}
		m.Config.Digest, m.Manifests = "", nil
		if err := json.Unmarshal(raw, &m); err != nil {
			return time.Time{}, fmt.Errorf("the manifest %s@%s could not be read", repo, digest)
		}
		if m.Config.Digest != "" || len(m.Manifests) == 0 {
			break
		}
		digest = m.Manifests[0].Digest
	}
	if m.Config.Digest == "" {
		return time.Time{}, fmt.Errorf("the image %s@%s names no config", repo, digest)
	}
	raw, err := c.fetch(ctx, repo, "blobs", m.Config.Digest)
	if err != nil {
		return time.Time{}, err
	}
	var cfg struct {
		Created time.Time `json:"created"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg.Created.IsZero() {
		return time.Time{}, fmt.Errorf("the image %s@%s says not when it was made", repo, digest)
	}
	return cfg.Created, nil
}
