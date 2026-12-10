package config

import (
	"strings"
	"testing"
)

// WithRetainDays sets audit.retain_days and keeps everything else in the
// file, comments included.
func TestWithRetainDays(t *testing.T) {
	in := "# Our policy.\nscans:\n    block_on: high # stricter than the default\n    notify:\n        - me@example.com\naudit:\n    retain_days: 90\nlimits:\n    calls_per_minute: 300\n"
	out, err := WithRetainDays([]byte(in), 7)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParsePolicy(out)
	if err != nil {
		t.Fatal(err)
	}
	if p.Audit.RetainDays != 7 || p.Scans.BlockOn != "high" || p.Limits.CallsPerMinute != 300 || len(p.Scans.Notify) != 1 {
		t.Fatalf("policy %+v from:\n%s", p, out)
	}
	for _, keep := range []string{"# Our policy.", "# stricter than the default", "me@example.com"} {
		if !strings.Contains(string(out), keep) {
			t.Errorf("lost %q:\n%s", keep, out)
		}
	}
}

// A file without the setting, without audit, with an empty audit, or
// empty altogether gets it added.
func TestWithRetainDaysAdds(t *testing.T) {
	for _, in := range []string{
		"",
		"scans:\n  block_on: none\n",
		"audit:\n",
		"audit: {}\n",
		"audit:\n  other: 1\n",
	} {
		out, err := WithRetainDays([]byte(in), 30)
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		p, err := ParsePolicy(out)
		if err != nil || p.Audit.RetainDays != 30 {
			t.Fatalf("%q gave %q: %+v, %v", in, out, p, err)
		}
	}
}

// A bad value, or a file that is not usable, is refused.
func TestWithRetainDaysRefuses(t *testing.T) {
	for _, days := range []int{0, -1, MaxRetainDays + 1} {
		if _, err := WithRetainDays(nil, days); err == nil || !strings.Contains(err.Error(), "from 1 to 3650") {
			t.Errorf("%d days: %v", days, err)
		}
	}
	for _, in := range []string{
		"scans:\n  block_on: maybe\n",
		"audit: 7\n",
		"audit:\n  retain_days: [7]\n",
		"- a\n- b\n",
		"audit: [\n",
	} {
		if _, err := WithRetainDays([]byte(in), 7); err == nil {
			t.Errorf("%q was rewritten", in)
		}
	}
	if err := ValidateRetainDays(7); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRetainDays(MaxRetainDays); err != nil {
		t.Fatal(err)
	}
}
