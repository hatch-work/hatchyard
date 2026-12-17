// Package build turns a git commit into a container image in the cluster's
// own registry. A kaniko Job in namespace hatchyard-build clones the commit
// (an init container with git, nothing else) and builds its Dockerfile; the
// only code from the repository that runs is that Dockerfile, inside kaniko.
// The engine calls Builder.Build and stores the digest it returns.
//
// Recipes are untrusted, so everything in a Request is checked here before
// it reaches a Kubernetes object, and the objects are built in Go from typed
// fields: a value can never splice itself into YAML or a shell line.
package build

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/buildargs"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/registryauth"
)

const (
	// DefaultTimeout is how long a build may run when the request sets none.
	DefaultTimeout = 20 * time.Minute
	// MaxTimeout is the longest a build may run.
	MaxTimeout = 60 * time.Minute
	// minTimeout is the shortest timeout a request may ask for.
	minTimeout = time.Minute
)

// Request is one build: a commit of a public https repository, the
// Dockerfile in it, and where the image goes.
type Request struct {
	// Repo is the repository's https URL, such as
	// https://github.com/owner/project.git.
	Repo string
	// Ref is the commit to build: 40 lowercase hex characters. Branches and
	// tags are refused, because they move.
	Ref string
	// ContextDir is the build context, relative to the repository root;
	// "" is the root.
	ContextDir string
	// Dockerfile is the Dockerfile's path, relative to the repository root
	// (as docker build -f takes it); "" is Dockerfile inside ContextDir.
	Dockerfile string
	// Image is where the image is pushed: a repository in the in-cluster
	// registry with a tag, <cluster.RegistryHost>/<team>/<app>:<tag>.
	Image string
	// Timeout bounds the whole build; 0 is DefaultTimeout.
	Timeout time.Duration
	// GitToken, when set, is the token for a private repository. It is put
	// in a Secret that only the clone container mounts, sent as HTTP basic
	// auth to the repository's host only, and deleted with the build's Job.
	GitToken string
	// GitTokenHost is the host the token was issued for, stored with it.
	// The recipe's URL is untrusted, so a token is used only when Repo's
	// host is this host; otherwise the build is refused.
	GitTokenHost string
	// Internal says Repo is a repository of the stack's own Gitea, cloned
	// inside the cluster: GiteaCloneBase/<org>/<repo>.git, over plain http
	// (the traffic stays on the machine, as the registry's does). The pod
	// gets the label that NetworkPolicy GiteaPolicyName opens Gitea's port
	// to. The gateway's build queue sets it; recipes never can.
	Internal bool
	// GitUser is the user name sent with GitToken; "" is x-access-token.
	GitUser string
	// BuildArgs are NAME=value pairs kaniko gets as --build-arg, each its
	// own argument, never through a shell. The build queue gives only
	// plain app settings the Dockerfile declares with ARG; never a secret.
	BuildArgs []string
}

// GiteaCloneBase is the stack's Gitea inside the cluster (the gitea
// building block's Service gitea-http in namespace gitea).
const GiteaCloneBase = "http://gitea-http.gitea.svc.cluster.local:3000"

// giteaRepoRe is <org>/<repo>.git as Gitea names them.
var giteaRepoRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}\.git$`)

// gitUserRe is a git user name sent with a token.
var gitUserRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,38}$`)

// checkInternalRepo accepts GiteaCloneBase/<org>/<repo>.git and nothing
// else.
func checkInternalRepo(raw string) error {
	rest, ok := strings.CutPrefix(raw, GiteaCloneBase+"/")
	if !ok || !giteaRepoRe.MatchString(rest) || strings.Contains(rest, "..") {
		return fmt.Errorf("repo %q is not a repository of this stack's Gitea", raw)
	}
	return nil
}

var (
	// refRe is a full commit id.
	refRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// pathComponentRe is one path component of an image repository.
	pathComponentRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	// tagRe is an image tag.
	tagRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	// hostLabelRe is one DNS label of a repository host.
	hostLabelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// filePathRe is the characters a context or Dockerfile path may use.
	filePathRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	// tokenRe is the characters a git token may use.
	tokenRe = regexp.MustCompile(`^[\x21-\x7e]+$`)
)

// internalSuffixes are host names that only mean something inside a
// network: never a public git host.
var internalSuffixes = []string{
	".local", ".localhost", ".internal", ".intranet", ".lan", ".home", ".corp",
	".svc", ".cluster.local", ".localdomain", ".home.arpa", ".in-addr.arpa", ".ip6.arpa",
}

// Validate checks r and returns it with its defaults filled in. Every error
// names the field and says what to change.
func Validate(r Request) (Request, error) {
	check := checkRepo
	if r.Internal {
		check = checkInternalRepo
	}
	if err := check(r.Repo); err != nil {
		return r, err
	}
	if r.GitUser != "" && !gitUserRe.MatchString(r.GitUser) {
		return r, errors.New("the git user name has characters a user name cannot have")
	}
	if !refRe.MatchString(r.Ref) {
		return r, fmt.Errorf("ref %q is not a commit: give the full 40-character commit id, not a branch or tag", r.Ref)
	}
	ctxDir, err := cleanRel("context", r.ContextDir, true)
	if err != nil {
		return r, err
	}
	r.ContextDir = ctxDir
	if r.Dockerfile == "" {
		r.Dockerfile = path.Join(r.ContextDir, "Dockerfile")
	}
	df, err := cleanRel("dockerfile", r.Dockerfile, false)
	if err != nil {
		return r, err
	}
	r.Dockerfile = df
	if err := CheckImage(r.Image); err != nil {
		return r, err
	}
	switch {
	case r.Timeout == 0:
		r.Timeout = DefaultTimeout
	case r.Timeout < minTimeout || r.Timeout > MaxTimeout:
		return r, fmt.Errorf("timeout %s is out of range: use %s to %s", r.Timeout, minTimeout, MaxTimeout)
	}
	if r.GitToken != "" {
		if len(r.GitToken) > 1024 || !tokenRe.MatchString(r.GitToken) {
			return r, errors.New("the git token has characters a token cannot have")
		}
		u, _ := url.Parse(r.Repo)
		want := strings.ToLower(strings.TrimSuffix(r.GitTokenHost, "."))
		if want == "" || !strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), want) {
			return r, fmt.Errorf("the git token was given for %q, not for the repo host %s; it is sent to no other host", r.GitTokenHost, u.Hostname())
		}
	}
	if err := buildargs.Check(r.BuildArgs); err != nil {
		return r, err
	}
	return r, nil
}

// checkRepo accepts an https URL of a public host on port 443, with no user,
// query or fragment.
func checkRepo(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		return fmt.Errorf("repo %q is not a URL", raw)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("repo %q must be an https URL", raw)
	}
	if u.User != nil {
		return errors.New("repo URL must not hold a user or password; pass a git token instead")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return fmt.Errorf("repo %q must not have a query or fragment", raw)
	}
	if p := u.Port(); p != "" && p != "443" {
		return fmt.Errorf("repo %q uses port %s; builds reach git hosts on 443 only", raw, p)
	}
	if u.Path == "" || u.Path == "/" || strings.Contains(u.Path, "..") || !filePathRe.MatchString(strings.TrimPrefix(u.Path, "/")) {
		return fmt.Errorf("repo %q has no repository path, or one with characters a repository path cannot have", raw)
	}
	return checkHost(u.Hostname())
}

// checkHost refuses an address or name that is not a public internet host:
// loopback, private and link-local ranges, cloud metadata, and names that
// exist only inside a network. Names are checked again where they resolve:
// see CheckResolved, and the build's NetworkPolicy refuses the same ranges.
func checkHost(host string) error {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "" {
		return errors.New("repo URL has no host")
	}
	if ip, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil {
		if !PublicAddr(ip) {
			return fmt.Errorf("repo host %s is not a public address", ip)
		}
		return nil
	}
	if !strings.Contains(h, ".") || h == "localhost" {
		return fmt.Errorf("repo host %q is not a public host name", host)
	}
	for _, s := range internalSuffixes {
		if strings.HasSuffix(h, s) {
			return fmt.Errorf("repo host %q is a name inside a network, not a public host", host)
		}
	}
	for _, l := range strings.Split(h, ".") {
		if !hostLabelRe.MatchString(l) {
			return fmt.Errorf("repo host %q is not a valid host name", host)
		}
	}
	// A name that ends in a number, such as 0x7f.1 or 2130706433, is how
	// an address hides from the parser; a real top-level domain starts with
	// a letter.
	if labels := strings.Split(h, "."); labels[len(labels)-1][0] < 'a' {
		return fmt.Errorf("repo host %q is not a valid host name", host)
	}
	return nil
}

// Resolver looks up a host name's addresses.
type Resolver func(ctx context.Context, host string) ([]netip.Addr, error)

// CheckResolved resolves the repository's host and refuses it when any of
// its addresses is not public. It is the early check; the NetworkPolicy of
// the build namespace is the one that holds at clone time, whatever the
// name resolves to then.
func CheckResolved(ctx context.Context, repo string, resolve Resolver) error {
	u, err := url.Parse(repo)
	if err != nil {
		return err
	}
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return checkHost(host)
	}
	if resolve == nil {
		resolve = func(ctx context.Context, h string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		}
	}
	addrs, err := resolve(ctx, host)
	if err != nil {
		return fmt.Errorf("could not look up the repo host %s: %w", host, err)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("the repo host %s has no address", host)
	}
	for _, a := range addrs {
		if !PublicAddr(a) {
			return fmt.Errorf("the repo host %s resolves to %s, which is not a public address", host, a.Unmap())
		}
	}
	return nil
}

// cleanRel checks a path relative to the repository root: no leading
// slash, no "..", only plain characters. dir allows "" and "." for the root.
func cleanRel(field, p string, dir bool) (string, error) {
	if p == "" || p == "." {
		if dir {
			return ".", nil
		}
		return "", fmt.Errorf("%s is empty", field)
	}
	if len(p) > 255 || !filePathRe.MatchString(p) || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%s %q must be a relative path of letters, digits, '.', '_', '-' and '/'", field, p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", fmt.Errorf("%s %q must stay inside the repository", field, p)
		}
	}
	c := path.Clean(p)
	if !dir && (c == "." || strings.HasSuffix(p, "/")) {
		return "", fmt.Errorf("%s %q must name a file", field, p)
	}
	return c, nil
}

// CheckImage accepts <cluster.RegistryHost>/<team>/<app>:<tag>: exactly two
// lowercase name parts, the repository a build token is scoped to. Images go only to the in-cluster registry.
func CheckImage(image string) error {
	prefix := cluster.RegistryHost + "/"
	if !strings.HasPrefix(image, prefix) {
		return fmt.Errorf("image %q must be in the in-cluster registry: %s<team>/<app>:<tag>", image, prefix)
	}
	rest := strings.TrimPrefix(image, prefix)
	repo, tag, ok := strings.Cut(rest, ":")
	if !ok || !tagRe.MatchString(tag) {
		return fmt.Errorf("image %q needs a tag, such as :<commit>", image)
	}
	if strings.Contains(rest, "@") {
		return fmt.Errorf("image %q must not have a digest; the build makes it", image)
	}
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || len(repo) > 200 {
		return fmt.Errorf("image %q must be named exactly <team>/<app>", image)
	}
	for _, p := range parts {
		if !pathComponentRe.MatchString(p) {
			return fmt.Errorf("image %q has a bad name part %q: use lowercase letters, digits, '.', '_' and '-'", image, p)
		}
	}
	if !registryauth.ValidRepository(repo) {
		return fmt.Errorf("image %q must be named exactly <team>/<app>", image)
	}
	return nil
}

var (
	// neverPrefixes and privatePrefixes are the ranges a build never
	// reaches, the same lists as the console's dial guard: loopback,
	// link-local and metadata, multicast, reserved, private, shared and
	// documentation ranges.
	neverPrefixes = prefixes(
		"0.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/4", "240.0.0.0/4",
		"100.100.100.200/32", "::/96", "fe80::/10", "ff00::/8", "fd00:ec2::254/128",
	)
	privatePrefixes = prefixes(
		"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "192.0.0.0/24",
		"198.18.0.0/15", "192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24",
		"fc00::/7", "2001::/32", "2001:db8::/32", "64:ff9b:1::/48", "64:ff9b::/96", "2002::/16",
	)
)

func prefixes(ps ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ps))
	for i, p := range ps {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

// PublicAddr reports whether a build may reach ip: it is in none of the
// never or private ranges (NAT64 and 6to4, which carry an IPv4 address
// inside, are refused whole).
func PublicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return false
	}
	for _, p := range neverPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	for _, p := range privatePrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}
