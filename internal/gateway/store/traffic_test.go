package store

import (
	"context"
	"testing"
)

// Each app's traffic per UTC day adds up across writes; the month reads
// the sum and the first day held; the prune drops days before its cut.
func TestAppTrafficDays(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if err := s.AddAppTrafficDays(ctx, []AppTrafficDay{
		{AppID: "a1", Day: "2026-11-30", BytesIn: 5, BytesOut: 50, Requests: 1},
		{AppID: "a1", Day: "2026-12-02", BytesIn: 100, BytesOut: 1000, Requests: 3},
		{AppID: "a2", Day: "2026-12-02", BytesIn: 7, BytesOut: 70, Requests: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAppTrafficDays(ctx, []AppTrafficDay{
		{AppID: "a1", Day: "2026-12-02", BytesIn: 1, BytesOut: 10, Requests: 1},
		{AppID: "a1", Day: "2026-12-05", BytesIn: 2, BytesOut: 20, Requests: 1},
	}); err != nil {
		t.Fatal(err)
	}
	m, err := s.AppTrafficMonth(ctx, "a1", "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	if m.BytesIn != 103 || m.BytesOut != 1030 || m.Requests != 5 || m.First != "2026-12-02" {
		t.Fatalf("month %+v", m)
	}
	if m, err := s.AppTrafficMonth(ctx, "a3", "2026-12-01"); err != nil || m.First != "" || m.BytesIn != 0 {
		t.Fatalf("an app with nothing: %+v %v", m, err)
	}
	n, err := s.PruneAppTrafficDays(ctx, "2026-12-02")
	if err != nil || n != 1 {
		t.Fatalf("pruned %d %v", n, err)
	}
	if m, _ := s.AppTrafficMonth(ctx, "a1", "2026-11-01"); m.First != "2026-12-02" || m.BytesIn != 103 {
		t.Fatalf("after the prune: %+v", m)
	}
}
