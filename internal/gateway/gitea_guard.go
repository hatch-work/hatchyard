package gateway

// Guards on Gitea tools that the scopes alone cannot express.
//
// gitea:propose lets a caller change a repository only away from its
// default branch: make and delete branches, change files on a branch, open
// pull requests and comment. A caller that holds propose but none of
// write, merge or admin is refused any of those on the default branch:
// a file change with no branch or new_branch (Gitea then writes to the
// default branch), or one whose branch or new_branch is it, a branch
// made with its name, and deleting it. The default branch is read with
// gitea.repo_get, kept for defaultBranchTTL.
//
// gitea.repo_migrate, for every caller: clone_addr (and lfs_endpoint)
// must be https and resolve only to public addresses, so a migration
// cannot read a service on the server, its network or the cloud's
// metadata address.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/templates"
)

const (
	// GiteaProposeGrant changes a repository away from its default branch
	// only.
	GiteaProposeGrant = "gitea:propose"
	// defaultBranchTTL is how long a repository's default branch is kept.
	defaultBranchTTL = 30 * time.Second
)

// giteaBranchWriters are the gitea grants that may write to a default
// branch.
var giteaBranchWriters = []string{"gitea:write", "gitea:merge", "gitea:admin"}

// giteaProposeTools are the tools the propose guard looks at.
var giteaProposeTools = map[string]bool{
	"gitea.repo_create_branch": true,
	"gitea.repo_delete_branch": true,
	"gitea.repo_change_files":  true,
	"gitea.repo_create_file":   true,
	"gitea.repo_update_file":   true,
}

// defaultBranches caches repositories' default branches.
type defaultBranches struct {
	mu sync.Mutex
	m  map[string]cachedBranch
}

type cachedBranch struct {
	name string
	at   time.Time
}

// guardTool refuses a call the key's scopes allow but a guard does not;
// nil lets it go on.
func (g *Gateway) guardTool(ctx context.Context, key Key, tool Tool, args json.RawMessage) error {
	if err := g.guardOwners(tool.Name, args); err != nil {
		return err
	}
	switch {
	case tool.Name == "gitea.repo_migrate":
		return g.guardMigrate(ctx, args)
	case giteaProposeTools[tool.Name] && proposesOnly(key):
		return g.guardDefaultBranch(ctx, tool.Name, args)
	}
	return nil
}

// proposesOnly reports whether key holds gitea:propose and no grant that
// may write to a default branch.
func proposesOnly(key Key) bool {
	propose := false
	for _, gr := range key.Grants {
		if gr == GiteaProposeGrant {
			propose = true
		}
		for _, w := range giteaBranchWriters {
			if gr == w {
				return false
			}
		}
	}
	return propose
}

// giteaArgs are the arguments the guards read.
type giteaArgs struct {
	Owner  string `json:"owner"`
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Body   struct {
		Branch        string `json:"branch"`
		NewBranch     string `json:"new_branch"`
		NewBranchName string `json:"new_branch_name"`
		CloneAddr     string `json:"clone_addr"`
		LFSEndpoint   string `json:"lfs_endpoint"`
	} `json:"body"`
}

const proposeRefusal = "this key may propose changes only: it may not write to %s, the default branch of %s/%s. Work on another branch and open a pull request; a person with write or merge access merges it"

// guardDefaultBranch refuses a propose-only call that writes to the
// repository's default branch.
func (g *Gateway) guardDefaultBranch(ctx context.Context, tool string, args json.RawMessage) error {
	var a giteaArgs
	if err := json.Unmarshal(args, &a); err != nil || a.Owner == "" || a.Repo == "" {
		return errors.New("the call names no repository: owner and repo are required")
	}
	var targets []string
	switch tool {
	case "gitea.repo_delete_branch":
		targets = []string{a.Branch}
	case "gitea.repo_create_branch":
		targets = []string{a.Body.NewBranchName}
	default:
		// Gitea writes to new_branch when it is set, else to branch,
		// else to the default branch.
		if a.Body.NewBranch != "" {
			targets = []string{a.Body.NewBranch}
		} else {
			targets = []string{a.Body.Branch}
		}
	}
	def, err := g.giteaDefaultBranch(ctx, a.Owner, a.Repo)
	if err != nil {
		return fmt.Errorf("the default branch of %s/%s could not be read, so nothing was changed: %w", a.Owner, a.Repo, err)
	}
	for _, b := range targets {
		if b = strings.TrimPrefix(strings.TrimSpace(b), "refs/heads/"); b == "" || b == def {
			return fmt.Errorf(proposeRefusal, def, a.Owner, a.Repo)
		}
	}
	return nil
}

// giteaDefaultBranch is the repository's default branch, from the cache
// or from gitea.repo_get.
func (g *Gateway) giteaDefaultBranch(ctx context.Context, owner, repo string) (string, error) {
	k := strings.ToLower(owner + "/" + repo)
	now := g.now()
	c := &g.giteaDefaults
	c.mu.Lock()
	if b, ok := c.m[k]; ok && now.Sub(b.at) < defaultBranchTTL {
		c.mu.Unlock()
		return b.name, nil
	}
	c.mu.Unlock()
	tool, ok := g.Tool("gitea.repo_get")
	if !ok {
		return "", errors.New("gitea.repo_get is not registered")
	}
	in, _ := json.Marshal(map[string]string{"owner": owner, "repo": repo})
	out, err := g.Execute(ctx, tool, in)
	if err != nil {
		return "", err
	}
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if json.Unmarshal(out, &r) != nil || r.DefaultBranch == "" {
		return "", errors.New("Gitea gave no default branch")
	}
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]cachedBranch{}
	}
	if len(c.m) > 1000 {
		clear(c.m)
	}
	c.m[k] = cachedBranch{name: r.DefaultBranch, at: now}
	c.mu.Unlock()
	return r.DefaultBranch, nil
}

// guardMigrate checks gitea.repo_migrate's addresses.
func (g *Gateway) guardMigrate(ctx context.Context, args json.RawMessage) error {
	var a giteaArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return errors.New("the arguments are not valid")
	}
	if err := g.checkPublicHTTPS(ctx, "clone_addr", a.Body.CloneAddr); err != nil {
		return err
	}
	if a.Body.LFSEndpoint != "" {
		return g.checkPublicHTTPS(ctx, "lfs_endpoint", a.Body.LFSEndpoint)
	}
	return nil
}

// lookupError is checkPublicHTTPS's answer that the address's name could
// not be looked up, which may pass.
type lookupError struct{ msg string }

func (e *lookupError) Error() string { return e.msg }

// checkPublicHTTPS refuses an address that is not https, carries a user
// name or password, or whose host resolves to any address that is not
// public.
func (g *Gateway) checkPublicHTTPS(ctx context.Context, field, addr string) error {
	u, err := url.Parse(addr)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("%s must be an https address, such as https://git.example.com/team/repo.git", field)
	}
	if u.User != nil {
		return fmt.Errorf("%s must not hold a user name or password: send them as auth_username and auth_token", field)
	}
	host := u.Hostname()
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip}
	} else {
		lookup := g.lookupIP
		if lookup == nil {
			lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if addrs, err = lookup(ctx, host); err != nil || len(addrs) == 0 {
			return &lookupError{msg: fmt.Sprintf("%s: the name %s could not be looked up", field, host)}
		}
	}
	for _, ip := range addrs {
		if !templates.IsPublicAddr(ip) {
			return fmt.Errorf("%s must be a public address: %s is on this server, its network or a private range, which a migration may not read", field, host)
		}
	}
	return nil
}
