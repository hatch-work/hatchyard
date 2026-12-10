package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// No audit.visible_days means retain_days: a self-hosted server shows
// every record it keeps, as before.
func TestVisibleDaysDefault(t *testing.T) {
	for _, in := range []string{"", "audit:\n  retain_days: 30\n"} {
		p, err := ParsePolicy([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		if p.VisibleDays() != p.Audit.RetainDays {
			t.Fatalf("%q: visible %d, retain %d", in, p.VisibleDays(), p.Audit.RetainDays)
		}
	}
	b, err := yaml.Marshal(DefaultPolicy(""))
	if err != nil || strings.Contains(string(b), "visible_days") {
		t.Fatalf("the default policy names visible_days: %s, %v", b, err)
	}
}

// visible_days must be 1 to retain_days; anything else makes the policy
// unusable, with a plain message.
func TestVisibleDaysValidation(t *testing.T) {
	p, err := ParsePolicy([]byte("audit:\n  retain_days: 90\n  visible_days: 7\n"))
	if err != nil || p.VisibleDays() != 7 || p.Audit.RetainDays != 90 {
		t.Fatalf("%+v, %v", p, err)
	}
	if p, err := ParsePolicy([]byte("audit:\n  visible_days: 90\n")); err != nil || p.VisibleDays() != 90 {
		t.Fatalf("visible equal to the default retain: %+v, %v", p, err)
	}
	for _, in := range []string{
		"audit:\n  retain_days: 7\n  visible_days: 30\n",
		"audit:\n  visible_days: 91\n",
		"audit:\n  visible_days: -1\n",
		"audit:\n  visible_days: seven\n",
	} {
		if _, err := ParsePolicy([]byte(in)); err == nil {
			t.Errorf("%q was read", in)
		} else if !strings.Contains(in, "seven") && !strings.Contains(err.Error(), "audit.visible_days") {
			t.Errorf("%q: %v", in, err)
		}
	}
	if err := ValidateVisibleDays(7, 90); err != nil {
		t.Fatal(err)
	}
	if err := ValidateVisibleDays(91, 90); err == nil || !strings.Contains(err.Error(), "from 1 to 90") {
		t.Fatalf("visible over retain: %v", err)
	}
	if err := ValidateVisibleDays(0, 90); err == nil {
		t.Fatal("0 days was taken")
	}
}

// WithVisibleDays keeps the rest of the file; a value above the file's
// retain_days is refused.
func TestWithVisibleDays(t *testing.T) {
	in := "# Ours.\naudit:\n    retain_days: 90 # keep\napps:\n    max_size: small\n"
	out, err := WithVisibleDays([]byte(in), 7)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParsePolicy(out)
	if err != nil || p.VisibleDays() != 7 || p.Audit.RetainDays != 90 || p.MaxSize() != "small" {
		t.Fatalf("%+v, %v:\n%s", p, err, out)
	}
	for _, keep := range []string{"# Ours.", "# keep"} {
		if !strings.Contains(string(out), keep) {
			t.Errorf("lost %q:\n%s", keep, out)
		}
	}
	if _, err := WithVisibleDays([]byte(in), 91); err == nil || !strings.Contains(err.Error(), "visible_days") {
		t.Fatalf("91 of 90 days: %v", err)
	}
	if _, err := WithVisibleDays(nil, 0); err == nil {
		t.Fatal("0 days was saved")
	}
	// Lowering retain_days under the saved visible_days alone is refused.
	if _, err := WithRetainDays(out, 5); err == nil {
		t.Fatal("retain_days went under visible_days")
	}
}

// WithChange sets every setting together, so lowering or raising both
// days in one change works whatever the order would have been.
func TestWithChangeTogether(t *testing.T) {
	in := []byte("audit:\n  retain_days: 90\n  visible_days: 30\n")
	out, err := WithChange(in, PolicyChange{RetainDays: 7, VisibleDays: 7, MaxSize: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParsePolicy(out)
	if err != nil || p.Audit.RetainDays != 7 || p.VisibleDays() != 7 || p.MaxSize() != "medium" {
		t.Fatalf("%+v, %v", p, err)
	}
	out, err = WithChange(out, PolicyChange{RetainDays: 400, VisibleDays: 365})
	if err != nil {
		t.Fatal(err)
	}
	if p, err = ParsePolicy(out); err != nil || p.Audit.RetainDays != 400 || p.VisibleDays() != 365 {
		t.Fatalf("%+v, %v", p, err)
	}
	if _, err := WithChange(out, PolicyChange{}); err == nil {
		t.Fatal("an empty change was taken")
	}
	if _, err := WithChange(out, PolicyChange{RetainDays: 30, VisibleDays: 31}); err == nil {
		t.Fatal("visible over retain was saved")
	}
}
