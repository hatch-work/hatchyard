package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// WithMaxSize sets apps.max_size and keeps everything else in the file,
// comments and audit.retain_days included.
func TestWithMaxSize(t *testing.T) {
	in := "# Our policy.\nscans:\n    block_on: high # stricter\naudit:\n    retain_days: 7\n"
	out, err := WithMaxSize([]byte(in), "small")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParsePolicy(out)
	if err != nil {
		t.Fatal(err)
	}
	if p.Apps.MaxSize != "small" || p.MaxSize() != "small" || p.Audit.RetainDays != 7 || p.Scans.BlockOn != "high" {
		t.Fatalf("policy %+v from:\n%s", p, out)
	}
	for _, keep := range []string{"# Our policy.", "# stricter"} {
		if !strings.Contains(string(out), keep) {
			t.Errorf("lost %q:\n%s", keep, out)
		}
	}
	// Both settings, one after the other.
	out, err = WithRetainDays(out, 30)
	if err != nil {
		t.Fatal(err)
	}
	if out, err = WithMaxSize(out, "medium"); err != nil {
		t.Fatal(err)
	}
	if p, err = ParsePolicy(out); err != nil || p.Apps.MaxSize != "medium" || p.Audit.RetainDays != 30 {
		t.Fatalf("%+v, %v:\n%s", p, err, out)
	}
}

// A file without apps, or an empty one, gets it added; no setting means
// large.
func TestWithMaxSizeAdds(t *testing.T) {
	for _, in := range []string{"", "apps:\n", "apps: {}\n", "audit:\n  retain_days: 7\n"} {
		out, err := WithMaxSize([]byte(in), "medium")
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		p, err := ParsePolicy(out)
		if err != nil || p.MaxSize() != "medium" {
			t.Fatalf("%q gave %q: %+v, %v", in, out, p, err)
		}
	}
	p, err := ParsePolicy([]byte("audit:\n  retain_days: 7\n"))
	if err != nil || p.MaxSize() != "large" {
		t.Fatalf("%+v, %v", p, err)
	}
	var nilPolicy *Policy
	if nilPolicy.MaxSize() != "large" {
		t.Fatal("a missing policy limits sizes")
	}
	// The default policy says nothing about sizes.
	b, err := yaml.Marshal(DefaultPolicy(""))
	if err != nil || strings.Contains(string(b), "apps") {
		t.Fatalf("%s, %v", b, err)
	}
}

// A bad size, or a file that is not usable, is refused.
func TestWithMaxSizeRefuses(t *testing.T) {
	for _, size := range []string{"", "huge", "Small", " small"} {
		if _, err := WithMaxSize(nil, size); err == nil || !strings.Contains(err.Error(), "small, medium or large") {
			t.Errorf("%q: %v", size, err)
		}
	}
	for _, in := range []string{"apps:\n  max_size: tiny\n", "apps: 7\n", "apps:\n  max_size: [small]\n", "audit: [\n"} {
		if _, err := WithMaxSize([]byte(in), "small"); err == nil {
			t.Errorf("%q was rewritten", in)
		}
	}
	if _, err := ParsePolicy([]byte("apps:\n  max_size: tiny\n")); err == nil || !strings.Contains(err.Error(), "apps.max_size") {
		t.Fatalf("a bad max_size was read: %v", err)
	}
	if SizeRank("small") != 0 || SizeRank("large") != 2 || SizeRank("x") != -1 {
		t.Fatal("size ranks")
	}
}
