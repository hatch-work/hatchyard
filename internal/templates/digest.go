package templates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Registry pins image tags by digest with the registry's own API
// (distribution v2): a HEAD of the manifest, with an anonymous bearer token
// when the registry asks for one. The image names come from an untrusted
// compose file, so it talks only to well-known public registries, over
// https, to public addresses checked at dial time (no private, loopback,
// link-local or metadata address, whatever DNS says), follows no redirect
// off those hosts, and caps time and response size (Ruling I2). Any other
// image is left as a TODO for a person to pin.
type Registry struct {
	// Client is used as given in tests only (with Base); otherwise the
	// guarded client is built here.
	Client *http.Client
	// Base maps a registry host to its base URL. Tests point it at a local
	// server; it also lifts the address guard, so it is never set outside
	// tests.
	Base func(host string) string
}

// PublicRegistries are the registries the importer asks for digests: host
// as written in an image name -> the API host.
var PublicRegistries = map[string]string{
	"docker.io":           "registry-1.docker.io",
	"ghcr.io":             "ghcr.io",
	"quay.io":             "quay.io",
	"cgr.dev":             "cgr.dev",
	"registry.k8s.io":     "registry.k8s.io",
	"gcr.io":              "gcr.io",
	"public.ecr.aws":      "public.ecr.aws",
	"mcr.microsoft.com":   "mcr.microsoft.com",
	"registry.gitlab.com": "registry.gitlab.com",
	"lscr.io":             "lscr.io",
}

// authHosts are token services a registry may send the importer to,
// besides its own domain.
var authHosts = []string{"auth.docker.io", "ghcr.io", "quay.io", "public.ecr.aws", "gitlab.com", "cgr.dev", "registry.k8s.io", "gcr.io", "mcr.microsoft.com", "lscr.io"}

const (
	registryTimeout = 20 * time.Second
	maxTokenBody    = 64 << 10
)

var (
	digestRe   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	repoPartRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	tagRe      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

// manifestTypes are the manifest kinds asked for: an index first, so a
// multi-platform image is pinned by its index.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// SplitImage splits an image reference into registry host, repository and
// tag, with Docker Hub's defaults: "postgres" is
// docker.io/library/postgres:latest.
func SplitImage(image string) (host, repo, tag string) {
	ref := image
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	tag = "latest"
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref, tag = ref[:i], ref[i+1:]
	}
	host = "docker.io"
	if i := strings.Index(ref, "/"); i >= 0 && (strings.ContainsAny(ref[:i], ".:") || ref[:i] == "localhost") {
		host, ref = ref[:i], ref[i+1:]
	}
	if host == "index.docker.io" || host == "registry-1.docker.io" {
		host = "docker.io"
	}
	if host == "docker.io" && !strings.Contains(ref, "/") {
		ref = "library/" + ref
	}
	return host, ref, tag
}

// IsPublicAddr reports whether ip is a public unicast address: not on the
// box, its network, a private or reserved range, or the cloud's metadata
// address.
func IsPublicAddr(ip netip.Addr) bool { return isPublicAddr(ip) }

// isPublicAddr reports whether ip is a public unicast address.
func isPublicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range []netip.Prefix{
		netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
		netip.MustParsePrefix("192.0.0.0/24"),  // IETF protocol assignments
		netip.MustParsePrefix("198.18.0.0/15"), // benchmarking
		netip.MustParsePrefix("240.0.0.0/4"),   // reserved
		netip.MustParsePrefix("64:ff9b::/96"),  // NAT64 can reach IPv4 private space
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("2001:db8::/32"),
	} {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

var errRegistryRedirect = errors.New("the registry redirected to a host the importer does not ask")

// client is the guarded client: every dial is checked after name
// resolution, redirects stay on allowed https hosts, no proxy.
func (r Registry) client() *http.Client {
	if r.Base != nil && r.Client != nil {
		c := *r.Client
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return errRegistryRedirect }
		return &c
	}
	return &http.Client{
		Transport: publicTransport(registryTimeout),
		Timeout:   registryTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 || req.URL.Scheme != "https" || !allowedHost(req.URL.Hostname(), "") {
				return errRegistryRedirect
			}
			return nil
		},
	}
}

// publicDial refuses, at connect time, every address that is not public:
// the check runs on the resolved IP, so a public name that resolves to a
// private address (10.0.0.5.nip.io) is refused too.
func publicDial(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !isPublicAddr(ip) {
		return fmt.Errorf("hatchyard does not connect to %s: not a public address", host)
	}
	return nil
}

// publicTransport dials only public addresses (publicDial), with no proxy.
func publicTransport(timeout time.Duration) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: publicDial}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = dialer.DialContext
	//lint:ignore SA1019 clearing the deprecated dial hooks, so only publicDial dials
	t.DialTLSContext, t.DialTLS, t.Dial = nil, nil, nil
	t.ResponseHeaderTimeout = timeout
	return t
}

// gitTimeout bounds a whole clone of a template's source.git.
const gitTimeout = 5 * time.Minute

// GitClient is the only HTTP client a template's source.git may be cloned
// with (for go-git, client.InstallProtocol("https", githttp.NewClient(c))):
// https only, every connection checked at dial time by publicDial, so a
// name that passed checkGitURL but resolves to the stack's own network is
// refused, and redirects stay on https and public addresses.
func GitClient() *http.Client {
	return &http.Client{
		Transport: publicTransport(gitTimeout),
		Timeout:   gitTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 || req.URL.Scheme != "https" || req.URL.User != nil {
				return errors.New("the git source redirected off https")
			}
			return nil
		},
	}
}

// allowedHost reports whether host is one the importer may ask: a public
// registry's API host or a known token service, or a name under registry's
// own domain.
func allowedHost(host, registry string) bool {
	host = strings.ToLower(host)
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	if slices.Contains(authHosts, host) {
		return true
	}
	for _, api := range PublicRegistries {
		if host == api {
			return true
		}
	}
	if registry != "" {
		parts := strings.Split(registry, ".")
		if len(parts) >= 2 {
			domain := strings.Join(parts[len(parts)-2:], ".")
			return host == domain || strings.HasSuffix(host, "."+domain)
		}
	}
	return false
}

// repoPath checks image's registry, repository and tag, and returns the
// registry's API host, the repository and tag, and the repository's API
// base URL (https://<api>/v2/<repo>).
func (r Registry) repoPath(image string) (api, repo, tag, base string, err error) {
	host, repo, tag := SplitImage(image)
	api, ok := PublicRegistries[host]
	if !ok {
		return "", "", "", "", fmt.Errorf("%s is not a public registry the importer asks; pin the image by hand", host)
	}
	escaped := make([]string, 0, 4)
	for _, part := range strings.Split(repo, "/") {
		if !repoPartRe.MatchString(part) {
			return "", "", "", "", fmt.Errorf("%q is not a repository name", repo)
		}
		escaped = append(escaped, url.PathEscape(part))
	}
	if !tagRe.MatchString(tag) {
		return "", "", "", "", fmt.Errorf("%q is not a tag", tag)
	}
	root := "https://" + api
	if r.Base != nil {
		root = r.Base(host)
	}
	return api, repo, tag, root + "/v2/" + strings.Join(escaped, "/"), nil
}

// ask sends one request to the registry, with an anonymous pull token when
// the registry answers 401, and reads at most limit bytes of the answer.
// A body longer than limit is an error, never cut short silently.
func (r Registry) ask(ctx context.Context, client *http.Client, method, u, accept, api, repo string, limit int64) (*http.Response, []byte, error) {
	send := func(token string) (*http.Response, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return nil, nil, err
		}
		if int64(len(body)) > limit {
			return nil, nil, fmt.Errorf("the registry's answer is larger than %d bytes; refusing to read it", limit)
		}
		return resp, body, nil
	}
	resp, body, err := send("")
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		token, err := r.token(ctx, client, resp.Header.Get("Www-Authenticate"), api, repo)
		if err != nil {
			return nil, nil, err
		}
		return send(token)
	}
	return resp, body, nil
}

// Resolve returns image pinned by digest: host/repo:tag@sha256:....
func (r Registry) Resolve(ctx context.Context, image string) (string, error) {
	host, _, _ := SplitImage(image)
	api, repo, tag, base, err := r.repoPath(image)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*registryTimeout)
	defer cancel()
	resp, _, err := r.ask(ctx, r.client(), http.MethodHead, base+"/manifests/"+url.PathEscape(tag), manifestTypes, api, repo, 4<<10)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the registry answered %s for %s", resp.Status, image)
	}
	d := resp.Header.Get("Docker-Content-Digest")
	if !digestRe.MatchString(d) {
		return "", fmt.Errorf("the registry gave no digest for %s", image)
	}
	return fmt.Sprintf("%s/%s:%s@%s", host, repo, tag, d), nil
}

// Caps on the update bot's registry reads.
const (
	maxTagsPage     = 2 << 20 // bytes in one page of tags
	maxTagsPages    = 20
	maxTags         = 50000
	maxManifestBody = 1 << 20
)

// Tags lists the tags of image's repository (any tag in image is
// ignored), following the registry's next-page links on the same host, at
// most 20 pages and 50000 tags.
func (r Registry) Tags(ctx context.Context, image string) ([]string, error) {
	api, repo, _, base, err := r.repoPath(image)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*registryTimeout)
	defer cancel()
	client := r.client()
	next, err := url.Parse(base + "/tags/list?n=1000")
	if err != nil {
		return nil, err
	}
	var tags []string
	for page := 0; next != nil; page++ {
		if page == maxTagsPages {
			return nil, fmt.Errorf("%s has more than %d pages of tags; refusing to read more", image, maxTagsPages)
		}
		resp, body, err := r.ask(ctx, client, http.MethodGet, next.String(), "application/json", api, repo, maxTagsPage)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("the registry answered %s for the tags of %s", resp.Status, image)
		}
		var list struct {
			Tags []string `json:"tags"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("the registry's list of tags for %s is not readable: %w", image, err)
		}
		tags = append(tags, list.Tags...)
		if len(tags) > maxTags {
			return nil, fmt.Errorf("%s has more than %d tags; refusing to read more", image, maxTags)
		}
		next, err = nextPage(next, resp.Header.Get("Link"))
		if err != nil {
			return nil, err
		}
	}
	return tags, nil
}

var linkRe = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="?next"?`)

// nextPage is the next-page link of a tags answer, or nil. It must stay on
// the same scheme and host as the page it came from.
func nextPage(cur *url.URL, link string) (*url.URL, error) {
	m := linkRe.FindStringSubmatch(link)
	if m == nil {
		return nil, nil
	}
	u, err := cur.Parse(m[1])
	if err != nil || u.Scheme != cur.Scheme || u.Host != cur.Host || u.User != nil {
		return nil, fmt.Errorf("the registry's next page of tags is on another host; refusing to follow it")
	}
	return u, nil
}

// createdKey is the OCI annotation for when an image was built.
const createdKey = "org.opencontainers.image.created"

// Created is when the image at image's tag was built, from the
// org.opencontainers.image.created annotation of its manifest or, for a
// multi-platform image, of the newest platform manifest its index names.
// ok is false when the registry gives no such date.
func (r Registry) Created(ctx context.Context, image string) (created time.Time, ok bool, err error) {
	api, repo, tag, base, err := r.repoPath(image)
	if err != nil {
		return time.Time{}, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*registryTimeout)
	defer cancel()
	resp, body, err := r.ask(ctx, r.client(), http.MethodGet, base+"/manifests/"+url.PathEscape(tag), manifestTypes, api, repo, maxManifestBody)
	if err != nil {
		return time.Time{}, false, err
	}
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, false, fmt.Errorf("the registry answered %s for %s", resp.Status, image)
	}
	var m struct {
		Annotations map[string]string `json:"annotations"`
		Manifests   []struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return time.Time{}, false, fmt.Errorf("the registry's manifest for %s is not readable: %w", image, err)
	}
	dates := []string{m.Annotations[createdKey]}
	for _, d := range m.Manifests {
		dates = append(dates, d.Annotations[createdKey])
	}
	for _, d := range dates {
		t, err := time.Parse(time.RFC3339, d)
		if err == nil && t.After(created) {
			created, ok = t, true
		}
	}
	return created, ok, nil
}

// PublicClient is an HTTP client for lookups outside the registries, such
// as GitHub's release API: every connection is checked at dial time by
// publicDial (public addresses only, no proxy), and a redirect is followed
// only over https to a host allow accepts, at most 3 times.
func PublicClient(timeout time.Duration, allow func(host string) bool) *http.Client {
	return &http.Client{
		Transport: publicTransport(timeout),
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 || req.URL.Scheme != "https" || req.URL.User != nil || !allow(req.URL.Hostname()) {
				return errors.New("the server redirected off https or to a host hatchyard does not ask")
			}
			return nil
		},
	}
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// token gets an anonymous pull token from the realm a 401 named, if the
// realm is on the registry's own domain or a known token service.
func (r Registry) token(ctx context.Context, client *http.Client, challenge, api, repo string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", fmt.Errorf("the registry wants a login; only public images can be pinned here")
	}
	params := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(challenge, -1) {
		params[m[1]] = m[2]
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Host == "" {
		return "", fmt.Errorf("the registry named no token address")
	}
	testServer := false
	if r.Base != nil {
		if b, err := url.Parse(r.Base(api)); err == nil && b.Host == realm.Host {
			testServer = true // the test's own server stands in for the registry
		}
	}
	if !testServer && (realm.Scheme != "https" || realm.User != nil || !allowedHost(realm.Hostname(), api)) {
		return "", fmt.Errorf("the registry sent the importer to %s for a token, which it does not ask", realm.Hostname())
	}
	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", "repository:"+repo+":pull")
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the registry refused an anonymous token (%s)", resp.Status)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenBody)).Decode(&body); err != nil {
		return "", fmt.Errorf("the registry's token answer is not readable: %w", err)
	}
	if body.Token == "" {
		body.Token = body.AccessToken
	}
	if body.Token == "" || len(body.Token) > 8<<10 {
		return "", fmt.Errorf("the registry gave no usable token")
	}
	return body.Token, nil
}
