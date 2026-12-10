package kube

import "testing"

func TestParseUsage(t *testing.T) {
	b := []byte(`{"kind":"PodMetricsList","items":[
		{"metadata":{"name":"web-1"},"containers":[{"name":"web","usage":{"cpu":"12345678n","memory":"100Mi"}},{"name":"side","usage":{"cpu":"2m","memory":"28Mi"}}]},
		{"metadata":{"name":"db-0"},"containers":[{"name":"db","usage":{"cpu":"1u","memory":"64Ki"}}]}]}`)
	cpu, mem, err := parseUsage(b)
	if err != nil {
		t.Fatal(err)
	}
	// 12.3m rounds up to 13m; 1u to 1m.
	if cpu != 13+2+1 || mem != 128<<20+64<<10 {
		t.Fatalf("used %d m, %d bytes", cpu, mem)
	}
	if cpu, mem, err := parseUsage([]byte(`{"items":[]}`)); err != nil || cpu != 0 || mem != 0 {
		t.Fatalf("no pods: %d, %d, %v", cpu, mem, err)
	}
	if _, _, err := parseUsage([]byte("nope")); err == nil {
		t.Fatal("a bad answer was read")
	}
}
