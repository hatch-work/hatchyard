package openapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReviewsCannotApproveButCanCommentAndRequestChanges(t *testing.T) {
	hits := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Write([]byte(`{}`))
	}))
	defer s.Close()
	params := []Param{{"owner", "path"}, {"repo", "path"}, {"index", "path"}, {"body", "body"}}
	u := up(s.URL, "POST", "/repos/{owner}/{repo}/pulls/{index}/reviews", params, nil)
	call := func(event string) error {
		args, _ := json.Marshal(map[string]any{"owner": "o", "repo": "r", "index": 3, "body": map[string]any{"event": event, "body": "ok"}})
		_, err := (Executor{}).Invoke(context.Background(), u, "", args)
		return err
	}
	for _, ev := range []string{"APPROVE", "approve", "Approved", " APPROVED "} {
		if err := call(ev); err == nil || !strings.Contains(err.Error(), "may not approve") {
			t.Errorf("%q: err = %v", ev, err)
		}
	}
	if hits != 0 {
		t.Fatalf("an approval reached Gitea %d times", hits)
	}
	for _, ev := range []string{"COMMENT", "REQUEST_CHANGES", ""} {
		if err := call(ev); err != nil {
			t.Errorf("%q refused: %v", ev, err)
		}
	}
}
