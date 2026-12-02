package openapi

import "testing"

func TestSnakeCase(t *testing.T) {
	cases := map[string]string{
		"repoCreate":            "repo_create",
		"repoCreatePullRequest": "repo_create_pull_request",
		"repoGetByID":           "repo_get_by_id",
		"getHTTPSUrl":           "get_https_url",
		"orgCreate":             "org_create",
		"repo2fa":               "repo2fa",
	}
	for in, want := range cases {
		if got := SnakeCase(in); got != want {
			t.Errorf("SnakeCase(%q) = %q, want %q", in, got, want)
		}
	}
}
