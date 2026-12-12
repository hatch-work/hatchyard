package gateway

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func egressProblems(ps []Problem) []Problem {
	var out []Problem
	for _, p := range openOnly(ps) {
		if p.Kind == model.ProblemEgressRules {
			out = append(out, p)
		}
	}
	return out
}

// The health page says when the Docker runner stopped the apps for want of
// its egress rules, and clears once they are back; a runner it cannot ask
// neither raises nor clears it.
func TestHealthEgress(t *testing.T) {
	h := newHealthHarness(t)
	if ps := egressProblems(h.tick(0)); len(ps) != 0 {
		t.Fatalf("raised with no runner: %+v", ps)
	}
	var mu sync.Mutex
	why, fail := "", error(nil)
	h.g.SetEgressSource(func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return why, fail
	})
	set := func(w string, f error) { mu.Lock(); why, fail = w, f; mu.Unlock() }
	if ps := egressProblems(h.tick(time.Minute)); len(ps) != 0 {
		t.Fatalf("raised with the rules in place: %+v", ps)
	}
	set("Hatchyard could not put its egress rules in place, so it starts no apps", nil)
	ps := egressProblems(h.tick(time.Minute))
	if len(ps) != 1 || !strings.Contains(ps[0].Detail, "starts no apps") {
		t.Fatalf("not raised: %+v", ps)
	}
	set("", errors.New("could not reach the runner"))
	if ps := egressProblems(h.tick(time.Minute)); len(ps) != 1 {
		t.Fatalf("an unreachable runner cleared it: %+v", ps)
	}
	set("", nil)
	if ps := egressProblems(h.tick(time.Minute)); len(ps) != 0 {
		t.Fatalf("not cleared: %+v", ps)
	}
}
