package catalog

import (
	"testing"

	"github.com/hatch-work/hatchyard/internal/listing"
)

func TestToolCounts(t *testing.T) {
	cases := []struct {
		name        string
		scopes      map[string][]string
		read, write int
	}{
		{"none", nil, 0, 0},
		{"read only", map[string][]string{"read": {"a", "b"}}, 2, 0},
		{"each scope its own", map[string][]string{"read": {"a"}, "write": {"b", "c"}, "admin": {"d"}}, 1, 3},
		// The apps bundle's scopes include the ones below them: each tool
		// counts once, under the least right.
		{"nested", map[string][]string{"read": {"list", "get"}, "deploy": {"list", "get", "install"}, "admin": {"list", "get", "install", "remove"}}, 2, 2},
		{"unknown scope after known", map[string][]string{"zzz": {"a"}, "write": {"a"}}, 0, 1},
	}
	for _, c := range cases {
		if r, w := toolCounts(c.scopes); r != c.read || w != c.write {
			t.Errorf("%s: %d read, %d write; want %d, %d", c.name, r, w, c.read, c.write)
		}
	}
}

func TestScopeOrder(t *testing.T) {
	order := []string{"read", "write", "build", "deploy", "admin", "aaa", "zzz"}
	for i := range order {
		for j := range order {
			if got := scopeLess(order[i], order[j]); got != (i < j) {
				t.Errorf("scopeLess(%s, %s) = %v", order[i], order[j], got)
			}
		}
	}
}

func TestWorse(t *testing.T) {
	cases := []struct {
		a, b listing.Scan
		want bool
	}{
		{listing.Scan{Critical: 1}, listing.Scan{High: 50}, true},
		{listing.Scan{High: 2}, listing.Scan{High: 1, Medium: 9}, true},
		{listing.Scan{Low: 1}, listing.Scan{}, true},
		{listing.Scan{}, listing.Scan{}, false},
		{listing.Scan{Medium: 1}, listing.Scan{High: 1}, false},
	}
	for _, c := range cases {
		if got := worse(&c.a, &c.b); got != c.want {
			t.Errorf("worse(%+v, %+v) = %v", c.a, c.b, got)
		}
	}
}

func TestTrustOf(t *testing.T) {
	cases := []struct {
		shipped, verified bool
		trust             Trust
		origin            Origin
	}{
		{true, true, TrustVerified, OriginShipped},
		{true, false, TrustCommunity, OriginShipped},
		// Not shipped: a manifest's own say-so earns nothing.
		{false, true, TrustPrivate, OriginTeam},
		{false, false, TrustPrivate, OriginTeam},
	}
	for _, c := range cases {
		if tr, o := trustOf(c.shipped, c.verified); tr != c.trust || o != c.origin {
			t.Errorf("shipped %v, verified %v: %s, %s", c.shipped, c.verified, tr, o)
		}
	}
}
