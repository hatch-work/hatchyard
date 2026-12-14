package console

// Building blocks a template needs (its needs_platform, and what those
// require) that the workspace lacks: Deploy installs them as its first
// steps (owner decision 2026-12-09), each queued exactly the way the
// Platform section queues one (an install request of kind bundle, action
// add) and waited for until the workspace lists it with its tools. A
// failure stops the run; blocks already installed stay, and Try again
// carries on from the failed one. The code calls them bundles; people read
// "building blocks".

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// runBlock installs one building block the plan found missing. Its ref is
// the id of its install request once queued.
const runBlock = "block"

// canAddBlocks reports whether the signed-in member may install building
// blocks: the Platform section's rule for installing a tool (queueRequest:
// admins and developers).
func (s *Server) canAddBlocks(r *http.Request) bool { return s.canDeploy(r) }

// blockMinutes is roughly how long installing each block takes on a
// server of the default size, for the form's estimate. Unknown blocks
// count as blockMinutesOther.
var blockMinutes = map[string]int{"gitea": 4, "registry": 2, "rollouts": 2, "argocd": 4, "jenkins": 8}

const blockMinutesOther = 5

// serverSize is a server's CPUs and memory in GB.
type serverSize struct{ cpus, gb int }

// blockNeeds is the smallest server each block is installed on: Jenkins
// builds in the cluster and needs 4 CPUs (docs/console.md); the others
// fit the smallest size a workspace is set up on (docs/install.md).
var blockNeeds = map[string]serverSize{
	"gitea": {2, 4}, "registry": {2, 4}, "rollouts": {2, 4}, "argocd": {2, 4}, "jenkins": {4, 8},
}

// sizeSlug reads CPUs and memory from a DigitalOcean size slug such as
// s-4vcpu-8gb; false for one it cannot read (then nothing is checked).
var sizeSlug = regexp.MustCompile(`(?:^|-)(\d{1,3})vcpu-(\d{1,4})gb(?:-|$)`)

func parseSizeSlug(slug string) (serverSize, bool) {
	m := sizeSlug.FindStringSubmatch(slug)
	if m == nil {
		return serverSize{}, false
	}
	c, _ := strconv.Atoi(m[1])
	g, _ := strconv.Atoi(m[2])
	return serverSize{c, g}, c > 0 && g > 0
}

// planBlocks are the building blocks a plan installs first, by bundle name.
func planBlocks(p *templates.Plan) []string {
	var out []string
	if p == nil {
		return nil
	}
	for _, st := range p.Steps {
		if st.Kind == templates.StepPlatform {
			out = append(out, st.Bundle)
		}
	}
	return out
}

// blockNames are the blocks' names for people, joined in plain words.
func blockNames(blocks []string) string {
	names := make([]string, len(blocks))
	for i, b := range blocks {
		names[i] = platformTitle(b)
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// blocksTime is the form's estimate for installing blocks.
func blocksTime(blocks []string) string {
	n := 0
	for _, b := range blocks {
		m, ok := blockMinutes[b]
		if !ok {
			m = blockMinutesOther
		}
		n += m
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("about %d minutes", n)
}

// blocksProblem is a plain sentence when the person cannot have the
// blocks installed: their role, or a server too small for one of them.
// Only a server the console ordered has a size it knows.
func (s *Server) blocksProblem(r *http.Request, in *Install, blocks []string) string {
	if len(blocks) == 0 {
		return ""
	}
	if !s.canAddBlocks(r) {
		return "This template needs " + blockNames(blocks) + ", which this workspace does not have yet. Deploy installs them first, and only admins and developers of your team can install building blocks. Ask one of them to deploy it."
	}
	if b, need, have, small := s.tooSmall(r, in, blocks); small {
		if !s.teamSeesSizes(r) {
			return "This template needs " + platformTitle(b) + ", which needs more room than this workspace has, so nothing was started. Deploy the template on another workspace, or ask us for more room."
		}
		return fmt.Sprintf("This template needs %s, which needs a server with at least %s and %d GB of memory. This workspace's server has %s and %d GB, so nothing was started. Deploy the template on a workspace with a larger server.",
			platformTitle(b), plural(need.cpus, "CPU", "CPUs"), need.gb, plural(have.cpus, "CPU", "CPUs"), have.gb)
	}
	return ""
}

// tooSmall finds the first block the workspace's server is too small for,
// with the size it needs and the size the server has. Only a server the
// console ordered has a size it knows; any other is never too small.
func (s *Server) tooSmall(r *http.Request, in *Install, blocks []string) (string, serverSize, serverSize, bool) {
	slug, err := s.store.OrderSizeOf(member(r).TeamID, in.ID)
	if err != nil {
		return "", serverSize{}, serverSize{}, false
	}
	have, ok := parseSizeSlug(slug)
	if !ok {
		return "", serverSize{}, serverSize{}, false
	}
	for _, b := range blocks {
		need, ok := blockNeeds[b]
		if ok && (have.cpus < need.cpus || have.gb < need.gb) {
			return b, need, have, true
		}
	}
	return "", serverSize{}, serverSize{}, false
}

// blocksFirst are the building blocks the Platform section installs before
// bundle: what it requires at any depth that have does not hold, in the
// order Deploy installs them (templates.PlatformOrder, from the same
// catalog requires).
func (s *Server) blocksFirst(bundle string, have func(string) bool) []string {
	var out []string
	for _, b := range templates.PlatformOrder([]string{bundle}, s.blockRequires()) {
		if b != bundle && !have(b) {
			out = append(out, b)
		}
	}
	return out
}

// firstWords says in plain words what installing bundle installs first:
// "Installing Gitea first, then Jenkins."; "" when nothing is.
func firstWords(first []string, bundle string) string {
	if len(first) == 0 {
		return ""
	}
	return "Installing " + blockNames(first) + " first, then " + platformTitle(bundle) + "."
}

// blockSteps are the runner's steps for the plan's blocks, first.
func blockSteps(p *templates.Plan) []templateStep {
	var out []templateStep
	for _, b := range planBlocks(p) {
		out = append(out, templateStep{Idx: len(out), Kind: runBlock, Title: "Install " + platformTitle(b), State: "waiting"})
	}
	return out
}

// stepBlock installs the block the step names: done as soon as the
// workspace lists it (installed and its tools registered), whoever
// installed it; otherwise it queues the install once and follows it.
func (s *Server) stepBlock(ctx context.Context, ops templateOps, p *templates.Plan, steps []templateStep, sp templateStep) stepResult {
	blocks := planBlocks(p)
	n := nth(steps, sp)
	if n >= len(blocks) {
		return stepResult{state: "failed", ref: sp.Ref, detail: "The plan has no such building block; this is a bug in hatchyard."}
	}
	b := blocks[n]
	name := platformTitle(b)
	have, err := ops.ListBundles(ctx)
	if err != nil {
		return stepResult{state: "running", ref: sp.Ref, detail: "The workspace could not be reached; trying again."}
	}
	for _, x := range have {
		if x.Name == b {
			return stepResult{state: "done", ref: sp.Ref, detail: name + " is installed and its tools are ready."}
		}
	}
	if sp.Ref == "" {
		q, err := queueAsMember(ctx, ops, gateway.InstallInput{Kind: "bundle", Action: "add", Bundle: b, RequestedBy: "console:template"})
		if client.StatusCode(err) == http.StatusConflict {
			return stepResult{state: "running", detail: "Waiting for another request for " + name + " to finish."}
		}
		if err != nil {
			return stepResult{state: "failed", detail: "The workspace did not take the request to install " + name + ": " + plainErr(err) +
				" Try again; if it says the same, install " + name + " from the Platform section to see more."}
		}
		return stepResult{state: "running", ref: q.ID, detail: "Queued; waiting for the workspace's installer to pick up " + name + "."}
	}
	reqs, err := ops.ListInstalls(ctx, 100)
	if err != nil {
		return stepResult{state: "running", ref: sp.Ref, detail: "The workspace could not be reached; trying again."}
	}
	q, found := requestOf(reqs, sp.Ref)
	switch {
	case found && q.State == "failed":
		why := plainRequestMessage(lastLine(q.Message))
		if why == "" {
			why = "the installer gave no reason"
		}
		return stepResult{state: "failed", ref: sp.Ref, detail: name + " could not be installed: " + shorten(sentence(why)) +
			" The building blocks installed before it stay installed. Fix the cause, then try again from this step."}
	case found && q.State == "running":
		d := "The workspace's installer is installing " + name + "."
		if q.Progress != "" {
			d = name + ": " + shorten(q.Progress)
		}
		return stepResult{state: "running", ref: sp.Ref, detail: d}
	case found && q.State == "done":
		return stepResult{state: "running", ref: sp.Ref, detail: name + " is installed; waiting for its tools to be ready."}
	case found:
		return stepResult{state: "running", ref: sp.Ref, detail: "Queued; waiting for the workspace's installer to pick up " + name + "."}
	}
	return stepResult{state: "running", ref: sp.Ref, detail: "Waiting for the workspace's queue."}
}

// neverReachedCluster reports whether an install stopped before its
// cluster part was asked for: nothing of it is in the workspace but its
// record.
func (s *Server) neverReachedCluster(id string) bool {
	steps, err := s.store.TemplateSteps(id)
	if err != nil {
		panic(err)
	}
	for _, sp := range steps {
		if sp.Kind == runCluster {
			return sp.State == "waiting" && sp.Ref == ""
		}
	}
	return false
}
