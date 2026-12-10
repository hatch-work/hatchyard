package gateway

import (
	"context"
	"testing"
	"time"
)

// The console's template keys are setup keys only by their exact name
// and an expiry; anything near it stays a member's key.
func TestIsSetupKey(t *testing.T) {
	exp := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name    string
		expires time.Time
		want    bool
	}{
		{"tmpl-plan-0123456789", exp, true},
		{"tmpl-0123456789ab-abcdef", exp, true},
		{"tmpl-0123456789ab-rm-abcdef", exp, true},
		{"tmpl-plan-0123456789", time.Time{}, false},                // never expires
		{"tmpl-0123456789ab-abcdef", time.Time{}, false},            // never expires
		{"tmpl-plan-012345678", exp, false},                         // too short
		{"tmpl-plan-0123456789a", exp, false},                       // too long
		{"tmpl-plan-012345678G", exp, false},                        // not hex
		{"tmpl-0123456789AB-abcdef", exp, false},                    // upper case
		{"tmpl-0123456789ab-xx-abcdef", exp, false},                 // another mark
		{"tmpl-0123456789ab-abcdef-extra", exp, false},              // a suffix
		{"x-tmpl-0123456789ab-abcdef", exp, false},                  // a prefix
		{"tmpl-mysite-abc", exp, false},                             // a loose tmpl- name
		{"template-0123456789ab-abcdef", exp, false},                // another word
		{"tmpl-0123456789ab-rm-abcdef\n", exp, false},               // a trailing newline
		{"tmpl-0123456789ab--abcdef", exp, false},                   // a doubled mark
		{"tmpl-0123456789abc-abcdef", exp, false},                   // 13 digits of ID
		{"tmpl-0123456789ab-abcdef", exp.Add(-2 * time.Hour), true}, // expired still counts
	} {
		k := Key{Name: tc.name, Grants: []string{"gitea:read"}, ExpiresAt: tc.expires}
		if got := IsSetupKey(k); got != tc.want {
			t.Errorf("IsSetupKey(%q, expires %v) = %v, want %v", tc.name, !tc.expires.IsZero(), got, tc.want)
		}
		want := KeyKindMember
		if tc.want {
			want = KeyKindSetup
		}
		if got := KeyKindOf(k, nil); got != want {
			t.Errorf("KeyKindOf(%q) = %q, want %q", tc.name, got, want)
		}
	}
	// The operator and observer grants win over the name.
	op := Key{Name: "tmpl-plan-0123456789", Grants: []string{OperatorGrant}, ExpiresAt: exp}
	if got := KeyKindOf(op, nil); got != KeyKindOperator {
		t.Errorf("an operator key named like a setup key is %q", got)
	}
}

// The console's template keys, made the way the console makes them (to
// expire, then revoked), are left out by exclude=internal and grouped as
// setup; a member's key that only looks like one is still counted.
func TestCallStatsLeaveOutSetupKeys(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tmpl-plan-0123456789", "tmpl-0123456789ab-abcdef", "tmpl-0123456789ab-rm-fedcba"} {
		if _, _, err := g.CreateKeyExpiring(ctx, name, []string{"fake:read"}, 2*time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.RevokeKey(ctx, "tmpl-plan-0123456789"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "tmpl-mysite-abc", "tmpl-fedcba987654-123456"} {
		if _, _, err := g.CreateKey(ctx, name, []string{"fake:read"}); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().UTC().Add(-time.Hour)
	calls := map[string]int{"tmpl-plan-0123456789": 2, "tmpl-0123456789ab-abcdef": 3, "tmpl-0123456789ab-rm-fedcba": 4,
		"claude": 1, "tmpl-mysite-abc": 1, "tmpl-fedcba987654-123456": 1}
	for name, n := range calls {
		for i := range n {
			if err := g.Record(ctx, Call{At: at.Add(time.Duration(i) * time.Minute), KeyName: name, Tool: "fake.echo", Status: StatusOK, DurationMS: 5}); err != nil {
				t.Fatal(err)
			}
		}
	}

	kinds, err := g.KeyKinds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"tmpl-plan-0123456789": KeyKindSetup, "tmpl-0123456789ab-abcdef": KeyKindSetup,
		"tmpl-0123456789ab-rm-fedcba": KeyKindSetup, "claude": KeyKindMember, "tmpl-mysite-abc": KeyKindMember,
		"tmpl-fedcba987654-123456": KeyKindMember}
	for name, kind := range want {
		if kinds[name] != kind {
			t.Errorf("%s is %q, want %q", name, kinds[name], kind)
		}
	}

	members, err := g.CallStats(ctx, CallFilter{ExcludeInternal: true, GroupByKey: true})
	if err != nil || members.Totals.Calls != 3 || len(members.Keys) != 3 {
		t.Fatalf("members only: %+v, keys %+v, %v", members.Totals, members.Keys, err)
	}
	for _, k := range members.Keys {
		if k.Kind != KeyKindMember {
			t.Fatalf("an internal key among members: %+v", k)
		}
	}
	grouped, err := g.CallStats(ctx, CallFilter{GroupByKey: true})
	if err != nil || grouped.Totals.Calls != 12 {
		t.Fatalf("everything: %+v, %v", grouped.Totals, err)
	}
	for _, k := range grouped.Keys {
		if k.Kind != want[k.Key] {
			t.Errorf("grouped %s as %q, want %q", k.Key, k.Kind, want[k.Key])
		}
	}
	page, err := g.CallPage(ctx, CallFilter{ExcludeInternal: true})
	if err != nil || len(page.Calls) != 3 {
		t.Fatalf("page: %d, %v", len(page.Calls), err)
	}
}
