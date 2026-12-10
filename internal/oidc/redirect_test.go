package oidc

import (
	"strings"
	"testing"
)

func TestCheckRedirectURI(t *testing.T) {
	cases := []struct {
		raw  string
		dev  bool
		good bool
	}{
		{"https://hatch.example.com/api/auth/callback/hatchyard", false, true},
		{"https://hatch.example.com/api/auth/callback/hatchyard", true, true},
		{"https://hatch.example.com/cb?from=hatchyard", false, true},
		{"http://localhost:3100/cb", true, true},
		{"http://127.0.0.1:3100/cb", true, true},
		{"http://localhost/cb", true, true},
		{"http://hatch.example.com/cb", false, false},
		{"http://hatch.example.com/cb", true, false},
		{"http://localhost/cb", false, false},
		{"http://127.0.0.1:3100/cb", false, false},
		{"http://localhost.example.com/cb", true, false},
		{"http://127.0.0.2/cb", true, false},
		{"https://hatch.example.com/cb#x", false, false},
		{"https://hatch.example.com/cb#", false, false},
		{"https://u:p@hatch.example.com/cb", false, false},
		{"https://u@hatch.example.com/cb", false, false},
		{"https://*.example.com/cb", false, false},
		{"https://hatch.example.com/*", false, false},
		{"/cb", false, false},
		{"https:///cb", false, false},
		{"https://:443/cb", false, false},
		{"https:hatch.example.com/cb", false, false},
		{"ftp://hatch.example.com/cb", true, false},
		{"", false, false},
		{"https://hatch.example.com/" + strings.Repeat("a", 2100), false, false},
	}
	for _, tc := range cases {
		err := CheckRedirectURI(tc.raw, tc.dev)
		if (err == nil) != tc.good {
			t.Errorf("CheckRedirectURI(%q, dev=%v) = %v, want good=%v", tc.raw, tc.dev, err, tc.good)
		}
	}
	if err := CheckRedirectURI("http://hatch.example.com/x", false); err == nil || !strings.Contains(err.Error(), "Redirect addresses must be https") {
		t.Errorf("plain http: %v", err)
	}
}
