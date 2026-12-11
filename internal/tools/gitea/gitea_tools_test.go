package gitea

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/tools/openapi"
)

// The tools that let an AI read a repository's tree, history and reviews and
// change many files at once are generated with sane inputs and are scoped.
func TestGiteaReviewAndEditTools(t *testing.T) {
	m := manifest(t)
	ops, err := openapi.Generate(fixture(t), m.Tools.OpenAPI.Include)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]openapi.Operation{}
	for _, o := range ops {
		byName[o.Name] = o
	}
	type want struct {
		scope, method string
		required      []string
		body          bool
	}
	cases := map[string]want{
		"repo_get_contents_list":          {"read", "GET", []string{"owner", "repo"}, false},
		"get_tree":                        {"read", "GET", []string{"owner", "repo", "sha"}, false},
		"repo_get_raw_file":               {"read", "GET", []string{"owner", "repo", "filepath"}, false},
		"repo_get_all_commits":            {"read", "GET", []string{"owner", "repo"}, false},
		"repo_get_single_commit":          {"read", "GET", []string{"owner", "repo", "sha"}, false},
		"repo_get_branch":                 {"read", "GET", []string{"owner", "repo", "branch"}, false},
		"list_forks":                      {"read", "GET", []string{"owner", "repo"}, false},
		"repo_get_pull_request_files":     {"read", "GET", []string{"owner", "repo", "index"}, false},
		"repo_list_pull_reviews":          {"read", "GET", []string{"owner", "repo", "index"}, false},
		"repo_get_combined_status_by_ref": {"read", "GET", []string{"owner", "repo", "ref"}, false},
		"repo_change_files":               {"write", "POST", []string{"owner", "repo"}, true},
		"repo_delete_file":                {"write", "DELETE", []string{"owner", "repo", "filepath"}, true},
		"create_fork":                     {"write", "POST", []string{"owner", "repo"}, true},
		"repo_create_pull_review":         {"write", "POST", []string{"owner", "repo", "index"}, true},
		"repo_edit_pull_request":          {"write", "PATCH", []string{"owner", "repo", "index"}, true},
		"repo_delete_branch":              {"write", "DELETE", []string{"owner", "repo", "branch"}, false},
		"repo_migrate":                    {"write", "POST", nil, true},
	}
	for name, w := range cases {
		op, ok := byName[name]
		if !ok {
			t.Errorf("%s was not generated", name)
			continue
		}
		if !slices.Contains(m.Scopes[w.scope], name) {
			t.Errorf("%s is not in scope %s", name, w.scope)
		}
		if op.Method != w.method {
			t.Errorf("%s method = %s, want %s", name, op.Method, w.method)
		}
		var schema struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(op.InputSchema, &schema); err != nil || schema.Type != "object" {
			t.Errorf("%s: input schema is not an object: %v", name, err)
			continue
		}
		for _, r := range w.required {
			if _, ok := schema.Properties[r]; !ok || !slices.Contains(schema.Required, r) {
				t.Errorf("%s: %q should be a required property (required %v)", name, r, schema.Required)
			}
		}
		hasBody := false
		for _, p := range op.Params {
			if p.In == "body" {
				hasBody = true
			}
		}
		if hasBody != w.body {
			t.Errorf("%s: body param = %v, want %v", name, hasBody, w.body)
		}
		if op.Description == "" {
			t.Errorf("%s has no description", name)
		}
	}
}

// propose changes away from the default branch and opens pull requests;
// merge lands them. write stays a superset of both, so a key with write
// keeps every tool it had.
func TestGiteaProposeAndMergeScopes(t *testing.T) {
	m := manifest(t)
	want := map[string][]string{
		"propose": {"repo_create_branch", "repo_change_files", "repo_create_file", "repo_update_file", "repo_create_pull_request", "issue_create_comment", "repo_delete_branch"},
		"merge":   {"repo_merge_pull_request", "repo_edit_pull_request"},
	}
	for scope, tools := range want {
		got := slices.Clone(m.Scopes[scope])
		slices.Sort(got)
		w := slices.Clone(tools)
		slices.Sort(w)
		if !slices.Equal(got, w) {
			t.Errorf("scope %s = %v, want %v", scope, got, w)
		}
		for _, tool := range tools {
			if !slices.Contains(m.Scopes["write"], tool) {
				t.Errorf("%s is in %s but not in write: write must stay a superset", tool, scope)
			}
		}
	}
}
