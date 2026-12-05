package console

import "testing"

// Tools of upstream kind http (argocd.app_get, argocd.app_list) answer
// {"status": 200, "body": ...}; the template steps read the body.
func TestToolAnswerReadsTheBodyOfAnHTTPTool(t *testing.T) {
	got := toolAnswer(`{"status":200,"body":{"metadata":{"annotations":{"hatchyard.dev/deployed-sha":"abc"}}}}`)
	meta, _ := got["metadata"].(map[string]any)
	notes, _ := meta["annotations"].(map[string]any)
	if notes["hatchyard.dev/deployed-sha"] != "abc" {
		t.Fatalf("answer %v", got)
	}
	got = toolAnswer(`{"status":200,"body":{"items":[{"metadata":{"name":"yard-site"}}]}}`)
	if items, _ := got["items"].([]any); len(items) != 1 {
		t.Fatalf("list answer %v", got)
	}
	got = toolAnswer(`{"status":200,"body":[1,2]}`)
	if items, _ := got["items"].([]any); len(items) != 2 {
		t.Fatalf("array body %v", got)
	}
	// Anything else is read as it is.
	got = toolAnswer(`{"status":"done","body":"x","more":1}`)
	if got["more"] == nil {
		t.Fatalf("plain answer %v", got)
	}
	got = toolAnswer(`{"commit":{"id":"abc"}}`)
	if got["commit"] == nil {
		t.Fatalf("plain answer %v", got)
	}
}
