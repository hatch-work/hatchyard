package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// prGitea is fakeGitea whose pull request tools act on prs: create opens
// the next number, edit sets the state its body names, get reads it (404
// for one not in prs).
type prGitea struct {
	mu    sync.Mutex
	next  int64
	prs   map[int64]giteaPR
	gets  atomic.Int32
	reply string // when set, create answers this instead
}

func (f *prGitea) bundle() Bundle {
	b := fakeGitea(&atomic.Int32{})
	for i, tl := range b.Tools {
		switch tl.Name {
		case giteaCreatePR:
			b.Tools[i].Handler = func(_ HandlerContext, _ json.RawMessage) (json.RawMessage, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				if f.reply != "" {
					return json.RawMessage(f.reply), nil
				}
				f.next++
				pr := giteaPR{Number: f.next, HTMLURL: fmt.Sprintf("https://git.example.com/team/site/pulls/%d", f.next), State: "open"}
				f.prs[f.next] = pr
				out, _ := json.Marshal(pr)
				return out, nil
			}
		case giteaEditPR:
			b.Tools[i].Handler = func(_ HandlerContext, args json.RawMessage) (json.RawMessage, error) {
				var a struct {
					Index int64
					Body  struct{ State string }
				}
				json.Unmarshal(args, &a)
				f.mu.Lock()
				defer f.mu.Unlock()
				pr := f.prs[a.Index]
				pr.State = a.Body.State
				f.prs[a.Index] = pr
				out, _ := json.Marshal(pr)
				return out, nil
			}
		case giteaMergePR:
			b.Tools[i].Handler = func(_ HandlerContext, _ json.RawMessage) (json.RawMessage, error) { return json.RawMessage(``), nil }
		}
	}
	get := Tool{Name: giteaGetPR, Description: "get", InputSchema: json.RawMessage(`{"type":"object"}`),
		Handler: func(_ HandlerContext, args json.RawMessage) (json.RawMessage, error) {
			f.gets.Add(1)
			var a struct{ Index int64 }
			json.Unmarshal(args, &a)
			f.mu.Lock()
			defer f.mu.Unlock()
			pr, ok := f.prs[a.Index]
			if !ok {
				return nil, &UpstreamError{Status: http.StatusNotFound}
			}
			out, _ := json.Marshal(pr)
			return out, nil
		}}
	b.Tools = append(b.Tools, get)
	b.Scopes["read"] = append(b.Scopes["read"], giteaGetPR)
	return b
}

type proposalHarness struct {
	giteaHarness
	gitea *prGitea
	clock *time.Time
}

func newProposalHarness(t *testing.T) proposalHarness {
	t.Helper()
	h := newAPIHarness(t)
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	h.g.opts.Now = func() time.Time { return now }
	f := &prGitea{prs: map[int64]giteaPR{}}
	if err := h.g.RegisterBundle(context.Background(), f.bundle()); err != nil {
		t.Fatal(err)
	}
	return proposalHarness{giteaHarness: giteaHarness{apiHarness: h, repoGets: &atomic.Int32{}}, gitea: f, clock: &now}
}

func (h proposalHarness) list(t *testing.T) []GiteaProposal {
	t.Helper()
	code, _, raw := h.do(t, h.operator, http.MethodGet, "/api/admin/gitea-proposals", nil)
	var v GiteaProposals
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &v) != nil {
		t.Fatalf("list: %d %s", code, raw)
	}
	return v.Proposals
}

// A propose-only caller's pull request is recorded and listed until it is
// merged or closed, whoever merges or closes it.
func TestGiteaProposalsRecordedAndEnded(t *testing.T) {
	h := newProposalHarness(t)
	proposer := h.session(t, "proposer", "gitea:propose", "gitea:read")
	writer := h.session(t, "writer", "gitea:write")
	merger := h.session(t, "merger", "gitea:merge")
	for i := 0; i < 2; i++ {
		if text, isErr := callText(t, proposer, giteaCreatePR, repoArgs("body", map[string]any{"head": "feature", "base": "main"})); isErr {
			t.Fatalf("create: %s", text)
		}
	}
	// A writer's pull request is not a proposal: it needs no review here.
	if text, isErr := callText(t, writer, giteaCreatePR, repoArgs("body", map[string]any{"head": "x", "base": "main"})); isErr {
		t.Fatalf("writer create: %s", text)
	}
	ps := h.list(t)
	if len(ps) != 2 || ps[0].Repo != "team/site" || ps[0].Number != 1 || ps[0].State != ProposalOpen ||
		ps[0].URL != "https://git.example.com/team/site/pulls/1" || ps[0].KeyName != "proposer" || ps[1].Number != 2 {
		t.Fatalf("list %+v", ps)
	}
	// Merged through the gateway by a person with merge access.
	if text, isErr := callText(t, merger, giteaMergePR, repoArgs("index", 1, "body", map[string]any{"Do": "merge"})); isErr {
		t.Fatalf("merge: %s", text)
	}
	// Closed through the gateway.
	if text, isErr := callText(t, merger, giteaEditPR, repoArgs("index", 2, "body", map[string]any{"state": "closed"})); isErr {
		t.Fatalf("close: %s", text)
	}
	ps = h.list(t)
	if len(ps) != 2 || ps[0].State != ProposalMerged || ps[0].ClosedAt.IsZero() || ps[1].State != ProposalClosed {
		t.Fatalf("after merge and close %+v", ps)
	}
	if n := h.gitea.gets.Load(); n != 0 {
		t.Fatalf("Gitea was read %d times for fresh rows", n)
	}
	// Ended ones leave the list after a week, and the table after 30 days.
	*h.clock = h.clock.Add(ProposalsListedClosed + time.Minute)
	if ps := h.list(t); len(ps) != 0 {
		t.Fatalf("a week later %+v", ps)
	}
}

// An open pull request merged or closed in Gitea's own pages is found by
// the light check when the list is read.
func TestGiteaProposalsCheckedInGitea(t *testing.T) {
	h := newProposalHarness(t)
	proposer := h.session(t, "proposer", "gitea:propose")
	for i := 0; i < 3; i++ {
		if text, isErr := callText(t, proposer, giteaCreatePR, repoArgs("body", map[string]any{"head": "f", "base": "main"})); isErr {
			t.Fatalf("create: %s", text)
		}
	}
	h.gitea.mu.Lock()
	h.gitea.prs[1] = giteaPR{Number: 1, State: "closed", Merged: true}
	h.gitea.prs[2] = giteaPR{Number: 2, State: "closed"}
	delete(h.gitea.prs, 3) // gone with its repository
	h.gitea.mu.Unlock()
	// Not yet due: nothing is read.
	if ps := h.list(t); ps[0].State != ProposalOpen || h.gitea.gets.Load() != 0 {
		t.Fatalf("checked too soon: %+v %d", ps, h.gitea.gets.Load())
	}
	*h.clock = h.clock.Add(proposalCheckEvery + time.Second)
	ps := h.list(t)
	if len(ps) != 3 || ps[0].State != ProposalMerged || ps[1].State != ProposalClosed || ps[2].State != ProposalClosed {
		t.Fatalf("after the check %+v", ps)
	}
	if n := h.gitea.gets.Load(); n != 3 {
		t.Fatalf("Gitea was read %d times, want 3", n)
	}
	// Ended ones are not read again.
	*h.clock = h.clock.Add(proposalCheckEvery + time.Second)
	h.list(t)
	if n := h.gitea.gets.Load(); n != 3 {
		t.Fatalf("ended pull requests were read again: %d", n)
	}
}

// An answer with no number, or a repository name Gitea would not have, is
// not recorded; an address that is not http(s) is dropped.
func TestGiteaProposalsOddAnswers(t *testing.T) {
	h := newProposalHarness(t)
	proposer := h.session(t, "proposer", "gitea:propose")
	h.gitea.reply = `{"state":"open"}`
	callText(t, proposer, giteaCreatePR, repoArgs("body", map[string]any{}))
	h.gitea.reply = `{"number":7,"html_url":"javascript:alert(1)","state":"open"}`
	callText(t, proposer, giteaCreatePR, map[string]any{"owner": "../x", "repo": "site", "body": map[string]any{}})
	callText(t, proposer, giteaCreatePR, map[string]any{"owner": "..", "repo": "site", "body": map[string]any{}})
	callText(t, proposer, giteaCreatePR, repoArgs("body", map[string]any{}))
	ps := h.list(t)
	if len(ps) != 1 || ps[0].Number != 7 || ps[0].URL != "" {
		t.Fatalf("list %+v", ps)
	}
}

// Only an operator key reads the list.
func TestGiteaProposalsOperatorOnly(t *testing.T) {
	h := newProposalHarness(t)
	if code, _, _ := h.do(t, h.reader, http.MethodGet, "/api/admin/gitea-proposals", nil); code != http.StatusForbidden {
		t.Fatalf("reader: %d", code)
	}
	if code, body, _ := h.do(t, h.operator, http.MethodGet, "/api/admin/gitea-proposals", nil); code != http.StatusOK || body["proposals"] == nil {
		t.Fatalf("operator: %d %v", code, body)
	}
}
