package model

import (
	"slices"
	"testing"
)

func TestNormalizeAccess(t *testing.T) {
	for _, tc := range []struct {
		access  string
		members []int64
		want    string
		wantM   []int64
		bad     bool
	}{
		{"", nil, AccessAnyone, []int64{}, false},
		{"anyone", []int64{3}, AccessAnyone, []int64{3}, false}, // the list is kept for later
		{" Members ", []int64{9, 2, 9}, AccessMembers, []int64{2, 9}, false},
		{"members", nil, AccessMembers, []int64{}, false},
		{"networks", nil, "", nil, true},
		{"members", []int64{0}, "", nil, true},
		{"members", []int64{-4}, "", nil, true},
	} {
		got, m, err := NormalizeAccess(tc.access, tc.members)
		if (err != nil) != tc.bad {
			t.Fatalf("NormalizeAccess(%q, %v) error = %v, want bad %v", tc.access, tc.members, err, tc.bad)
		}
		if tc.bad {
			continue
		}
		if got != tc.want || !slices.Equal(m, tc.wantM) {
			t.Errorf("NormalizeAccess(%q, %v) = %q %v, want %q %v", tc.access, tc.members, got, m, tc.want, tc.wantM)
		}
	}
	many := make([]int64, MaxMembers+1)
	for i := range many {
		many[i] = int64(i + 1)
	}
	if _, _, err := NormalizeAccess("members", many); err == nil {
		t.Fatal("more than MaxMembers members were taken")
	}
}

func TestAccessAllows(t *testing.T) {
	team := "41"
	everyone := App{Access: AccessMembers, MemberScope: MemberScopeTeam, Members: []int64{7}}
	some := App{Access: AccessMembers, MemberScope: MemberScopeListed, Members: []int64{7, 12}}
	nobody := App{Access: AccessMembers, MemberScope: MemberScopeListed, Members: []int64{}}
	for _, tc := range []struct {
		name string
		app  App
		c    DoorClaims
		want bool
	}{
		{"anyone needs nothing", App{Access: AccessAnyone}, DoorClaims{}, true},
		{"empty access reads as anyone", App{}, DoorClaims{}, true},
		{"a member of the team, everyone", everyone, DoorClaims{Sub: "5", TeamID: team, Role: "developer"}, true},
		{"another team", everyone, DoorClaims{Sub: "5", TeamID: "42", Role: "admin"}, false},
		{"no team", everyone, DoorClaims{Sub: "5", Role: "admin"}, false},
		{"no team on the server", everyone, DoorClaims{Sub: "5", TeamID: "", Role: "admin"}, false},
		{"on the list", some, DoorClaims{Sub: "12", TeamID: team, Role: "contributor"}, true},
		{"not on the list", some, DoorClaims{Sub: "5", TeamID: team, Role: "developer"}, false},
		{"an admin always passes", some, DoorClaims{Sub: "5", TeamID: team, Role: "admin"}, true},
		{"a sub that is not a number", some, DoorClaims{Sub: "12x", TeamID: team, Role: "developer"}, false},
		{"an unknown role on everyone", everyone, DoorClaims{Sub: "5", TeamID: team, Role: "owner"}, false},
		{"no sub", everyone, DoorClaims{TeamID: team, Role: "developer"}, false},
		{"team scope ignores the list", everyone, DoorClaims{Sub: "5", TeamID: team, Role: "developer"}, true},
		{"empty scope reads as team", App{Access: AccessMembers}, DoorClaims{Sub: "5", TeamID: team, Role: "developer"}, true},
		{"listed, nobody: a developer is refused", nobody, DoorClaims{Sub: "5", TeamID: team, Role: "developer"}, false},
		{"listed, nobody: a contributor is refused", nobody, DoorClaims{Sub: "5", TeamID: team, Role: "contributor"}, false},
		{"listed, nobody: an admin passes", nobody, DoorClaims{Sub: "5", TeamID: team, Role: "admin"}, true},
	} {
		srvTeam := team
		if tc.name == "no team on the server" {
			srvTeam = ""
		}
		if got := AccessAllows(tc.app, srvTeam, tc.c); got != tc.want {
			t.Errorf("%s: AccessAllows = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestOpenPathMatch(t *testing.T) {
	open := []string{"/script.js", "/api/send", "/api/v1/webhooks/"}
	for _, tc := range []struct {
		uri  string
		want bool
	}{
		{"/script.js", true},
		{"/script.js?v=2", true},
		{"/script.jsx", false},
		{"/api/send", true},
		{"/api/send/", true},
		{"/api/sendmore", false},
		{"/api/v1/webhooks/abc", true},
		{"/api/v1/webhooks", false},
		{"/", false},
		{"", false},
		// Path tricks never reach an open path.
		{"/api/send/../admin", false},
		{"/api/send/.../admin", false},
		{"/api/send/./x", false},
		{"/api/v1/webhooks/..", false},
		{"/api/v1/webhooks/%2e%2e/admin", false},
		{"/api/v1/webhooks/%2E%2E/admin", false},
		{"/api/v1/webhooks/a%2fb", false},
		{"/api//send", false},
		{"//api/send", false},
		{"/api/send;jsessionid=1", false},
		{"/api\\send", false},
		{"/api/send\x00", false},
		{"/api/v1/webhooks/é", false},
		{"api/send", false},
		{"/api/send#x", false},
	} {
		if got := OpenPathMatch(open, tc.uri); got != tc.want {
			t.Errorf("OpenPathMatch(%q) = %v, want %v", tc.uri, got, tc.want)
		}
	}
	if OpenPathMatch(nil, "/script.js") {
		t.Error("no open paths matched a path")
	}
}

func TestCheckOpenPath(t *testing.T) {
	for _, p := range []string{"/script.js", "/api/v1/webhooks/", "/status/"} {
		if err := CheckOpenPath(p); err != nil {
			t.Errorf("CheckOpenPath(%q) = %v", p, err)
		}
	}
	for _, p := range []string{"", "/", "script.js", "/a/../b", "/a//b", "/a*", "/a%2f", "/a?b", "/a b", "/.hatchyard/door/x", "/a/.../b", "/...", "/a/./b", "/api/..../"} {
		if err := CheckOpenPath(p); err == nil {
			t.Errorf("CheckOpenPath(%q) took it", p)
		}
	}
}

func TestSafeReturnPath(t *testing.T) {
	for in, want := range map[string]string{
		"/":                      "/",
		"/admin?x=1":             "/admin?x=1",
		"":                       "/",
		"//evil.example":         "/",
		"/\\evil.example":        "/",
		"https://evil.example/":  "/",
		"evil":                   "/",
		"/a\nb":                  "/",
		"/.hatchyard/door/start": "/",
		"/%2f/evil.example":      "/%2f/evil.example",
		"/ok#frag":               "/ok",
		"\\\\evil.example":       "/",
		"/\tx":                   "/",
	} {
		if got := SafeReturnPath(in); got != want {
			t.Errorf("SafeReturnPath(%q) = %q, want %q", in, got, want)
		}
	}
}
