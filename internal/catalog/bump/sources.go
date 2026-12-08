package bump

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// Caps on what the bot reads from upstream.
const (
	lookupTimeout   = 60 * time.Second
	maxReleasesBody = 10 << 20
	maxChartIndex   = 24 << 20
	githubAPI       = "api.github.com"
)

// Release is one upstream release.
type Release struct {
	Tag        string
	Published  time.Time
	URL        string // the release's page, for the pull request
	Prerelease bool
}

// GitHub reads a project's releases from GitHub's API.
type GitHub struct {
	// Token, when set, is sent to api.github.com as a bearer token, so
	// the lookups count against a higher rate limit. It needs no rights.
	Token string
	// Client and Base are for tests only: Base replaces
	// https://api.github.com and lifts the public-address guard.
	Client *http.Client
	Base   string
}

func (g GitHub) client() *http.Client {
	if g.Base != "" && g.Client != nil {
		return g.Client
	}
	return templates.PublicClient(lookupTimeout, func(host string) bool { return host == githubAPI })
}

// Releases lists the newest 30 releases of repo (owner/name), drafts
// left out.
func (g GitHub) Releases(ctx context.Context, repo string) ([]Release, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return nil, fmt.Errorf("%q is not owner/name", repo)
	}
	base := "https://" + githubAPI
	if g.Base != "" {
		base = g.Base
	}
	u := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=30", base, url.PathEscape(owner), url.PathEscape(name))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "hatchyard-catalog-bump")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	resp, err := g.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not ask GitHub for the releases of %s: %w", repo, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleasesBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxReleasesBody {
		return nil, fmt.Errorf("GitHub's list of releases for %s is larger than %d bytes; refusing to read it", repo, maxReleasesBody)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("GitHub has no project %s; check update.repo", repo)
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("GitHub refused the lookup for %s (%s), most likely its rate limit; set GITHUB_TOKEN and run again", repo, resp.Status)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub answered %s for the releases of %s", resp.Status, repo)
	}
	var list []struct {
		TagName     string    `json:"tag_name"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
		PublishedAt time.Time `json:"published_at"`
		HTMLURL     string    `json:"html_url"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("GitHub's list of releases for %s is not readable: %w", repo, err)
	}
	out := make([]Release, 0, len(list))
	for _, r := range list {
		if r.Draft || r.PublishedAt.IsZero() {
			continue
		}
		link := r.HTMLURL
		if !strings.HasPrefix(link, "https://github.com/") {
			link = ""
		}
		out = append(out, Release{Tag: r.TagName, Published: r.PublishedAt, URL: link, Prerelease: r.Prerelease})
	}
	return out, nil
}

// ChartVersion is one chart in a Helm repository's index.
type ChartVersion struct {
	Version    string    `yaml:"version"`
	AppVersion string    `yaml:"appVersion"`
	Created    time.Time `yaml:"created"`
}

// Charts reads Helm repository indexes.
type Charts struct {
	// Client and Base are for tests only: Base maps a repository address
	// to a test server's and lifts the public-address guard.
	Client *http.Client
	Base   func(repo string) string
}

// Versions lists the versions of chart in the Helm repository at repo, an
// https address.
func (c Charts) Versions(ctx context.Context, repo, chart string) ([]ChartVersion, error) {
	ru, err := url.Parse(strings.TrimSuffix(repo, "/") + "/index.yaml")
	if err != nil || ru.Scheme != "https" || ru.User != nil || ru.Host == "" {
		return nil, fmt.Errorf("the chart repository %q is not an https address", repo)
	}
	client := c.Client
	addr := ru.String()
	if c.Base != nil && c.Client != nil {
		addr = strings.TrimSuffix(c.Base(repo), "/") + "/index.yaml"
	} else {
		host := ru.Hostname()
		client = templates.PublicClient(lookupTimeout, func(h string) bool { return h == host })
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "hatchyard-catalog-bump")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not read the chart index at %s: %w", repo, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the chart repository %s answered %s", repo, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChartIndex+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxChartIndex {
		return nil, fmt.Errorf("the chart index at %s is larger than %d bytes; refusing to read it", repo, maxChartIndex)
	}
	var index struct {
		Entries map[string][]ChartVersion `yaml:"entries"`
	}
	if err := yaml.Unmarshal(body, &index); err != nil {
		return nil, fmt.Errorf("the chart index at %s is not readable: %w", repo, err)
	}
	return index.Entries[chart], nil
}
