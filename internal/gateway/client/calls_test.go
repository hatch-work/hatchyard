package client_test

import (
	"context"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The dashboard's reads through the client: every filter field reaches the
// gateway, pages chain through Next, and the numbers come back whole.
func TestClientCallPageAndStats(t *testing.T) {
	c, g := harness(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	for i := range 3 {
		g.Record(ctx, gateway.Call{At: at.Add(time.Duration(i) * time.Minute), KeyName: "claude", Tool: "gitea.repo_get", Status: gateway.StatusOK, DurationMS: int64(10 * (i + 1))})
	}
	g.Record(ctx, gateway.Call{At: at.Add(5 * time.Minute), KeyName: "claude", Tool: "gitea.repo_delete", Status: gateway.StatusRefused})
	g.Record(ctx, gateway.Call{At: at.Add(6 * time.Minute), KeyName: "ci", Tool: "argocd.app_sync", Status: gateway.StatusUpstreamError, UpstreamStatus: 502, DurationMS: 70})

	f := gateway.CallFilter{KeyName: "claude", Bundle: "gitea", Result: gateway.ResultOK, Since: at.Add(-time.Minute), Until: at.Add(time.Hour), Limit: 2}
	page, err := c.CallPage(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Calls) != 2 || page.Next == "" || page.InstallID == "" || page.Calls[0].DurationMS != 30 || !page.Calls[0].Allowed || page.Calls[0].Bundle != "gitea" {
		t.Fatalf("first page = %+v", page)
	}
	f.Before = page.Next
	page, err = c.CallPage(ctx, f)
	if err != nil || len(page.Calls) != 1 || page.Next != "" || page.Calls[0].DurationMS != 10 {
		t.Fatalf("second page = %+v, %v", page, err)
	}
	page, err = c.CallPage(ctx, gateway.CallFilter{Tool: "argocd.app_sync"})
	if err != nil || len(page.Calls) != 1 || page.Calls[0].UpstreamStatus != 502 || page.Calls[0].Result != gateway.ResultError {
		t.Fatalf("by tool = %+v, %v", page, err)
	}

	st, err := c.CallStats(ctx, gateway.CallFilter{Since: at.Add(-time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if st.Totals.Calls != 5 || st.Totals.Denied != 1 || st.Totals.Errors != 1 || len(st.Tools) != 3 || len(st.Days) == 0 || st.RetainDays != 90 {
		t.Fatalf("stats = %+v", st)
	}
	if _, err := c.CallPage(ctx, gateway.CallFilter{Result: "fine"}); client.StatusCode(err) != 400 {
		t.Fatalf("a bad result: %v", err)
	}
}
