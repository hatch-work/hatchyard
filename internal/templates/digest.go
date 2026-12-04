package templates

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Registry pins image tags by digest with the registry's own API
// (distribution v2): a HEAD of the manifest, with an anonymous bearer token
// when the registry asks for one. It reads public images only.
type Registry struct {
	Client *http.Client
	// Base maps a registry host to its base URL; nil means https://<host>.
	// Tests point it at a local server.
	Base func(host string) string
}

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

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
	if host == "docker.io" && !strings.Contains(ref, "/") {
		ref = "library/" + ref
	}
	return host, ref, tag
}

// Resolve returns image pinned by digest: host/repo:tag@sha256:....
func (r Registry) Resolve(ctx context.Context, image string) (string, error) {
	host, repo, tag := SplitImage(image)
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	base := "https://" + host
	if host == "docker.io" {
		base = "https://registry-1.docker.io"
	}
	if r.Base != nil {
		base = r.Base(host)
	}
	u := fmt.Sprintf("%s/v2/%s/manifests/%s", base, repo, url.PathEscape(tag))
	head := func(token string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", manifestTypes)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return client.Do(req)
	}
	resp, err := head("")
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		token, err := r.token(ctx, client, resp.Header.Get("Www-Authenticate"), repo)
		if err != nil {
			return "", err
		}
		if resp, err = head(token); err != nil {
			return "", err
		}
		resp.Body.Close()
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

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// token gets an anonymous pull token from the realm a 401 named.
func (r Registry) token(ctx context.Context, client *http.Client, challenge, repo string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", fmt.Errorf("the registry wants a login; only public images can be pinned here")
	}
	params := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(challenge, -1) {
		params[m[1]] = m[2]
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || (realm.Scheme != "https" && r.Base == nil) {
		return "", fmt.Errorf("the registry named no https token address")
	}
	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + repo + ":pull"
	}
	q.Set("scope", scope)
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
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 64<<10)).Decode(&body); err != nil {
		return "", err
	}
	if body.Token == "" {
		body.Token = body.AccessToken
	}
	if body.Token == "" {
		return "", fmt.Errorf("the registry gave an empty token")
	}
	return body.Token, nil
}
