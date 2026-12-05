package gateway

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

const testRepoKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func TestBackupStatusRoutes(t *testing.T) {
	h := newAppsHarness(t)
	code, m, raw := h.do(t, h.operator, "GET", "/api/backups", nil)
	if code != 200 || m["configured"] != false {
		t.Fatalf("before any report: %d %s", code, raw)
	}
	st := map[string]any{"configured": true, "target": "bucket b at x.example.com", "key_fingerprint": "abcd-ef01-2345",
		"items": []map[string]any{{"id": "app:0123456789abcdef0123456789abcdef", "title": "db", "how": "database dump", "last_snapshot": "deadbeefcafe", "restorable": true}}}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/backups/status", st); code != http.StatusForbidden {
		t.Fatalf("an operator key reported status: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.agent, "POST", "/api/backups/status", st); code != http.StatusNoContent {
		t.Fatalf("agent report: %d %s", code, raw)
	}
	code, m, raw = h.do(t, h.operator, "GET", "/api/backups", nil)
	if code != 200 || m["configured"] != true || !strings.Contains(raw, "database dump") || m["reported_at"] == nil {
		t.Fatalf("after the report: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.agent, "GET", "/api/backups", nil); code != http.StatusForbidden {
		t.Errorf("the agent key read the operator route: %d", code)
	}
	bad := map[string]any{"items": []map[string]any{{"id": "../etc"}}}
	if code, _, _ := h.do(t, h.agent, "POST", "/api/backups/status", bad); code != http.StatusBadRequest {
		t.Errorf("a bad item id was stored: %d", code)
	}
	// A secret-looking token in an error is scrubbed before it is kept.
	st["items"] = []map[string]any{{"id": "gitea", "last_error": "denied for sk-live-abcdefghijklmnopqrstuvwxyz"}}
	h.do(t, h.agent, "POST", "/api/backups/status", st)
	if _, _, raw := h.do(t, h.operator, "GET", "/api/backups", nil); strings.Contains(raw, "abcdefghijklmnopqrstuvwxyz") {
		t.Errorf("a token was kept: %s", raw)
	}
}

func TestBackupKeyHandoffOnce(t *testing.T) {
	h := newAppsHarness(t)
	k := map[string]any{"key": testRepoKey, "fingerprint": "abcd-ef01-2345"}
	if code, _, _ := h.do(t, h.operator, "PUT", "/api/backups/key", k); code != http.StatusForbidden {
		t.Fatalf("an operator key put the backup key: %d", code)
	}
	if code, _, raw := h.do(t, h.agent, "PUT", "/api/backups/key", map[string]any{"key": "short", "fingerprint": "x"}); code != http.StatusBadRequest {
		t.Fatalf("a bad key was kept: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.agent, "PUT", "/api/backups/key", k); code != http.StatusNoContent {
		t.Fatalf("put: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.agent, "POST", "/api/backups/key/take", nil); code != http.StatusForbidden {
		t.Fatal("the agent key took the backup key")
	}
	code, m, raw := h.do(t, h.operator, "POST", "/api/backups/key/take", nil)
	if code != 200 || m["key"] != testRepoKey {
		t.Fatalf("take: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.operator, "POST", "/api/backups/key/take", nil); code != http.StatusNotFound {
		t.Fatalf("a second take: %d", code)
	}
	// The audit log names the fingerprint, never the key.
	calls, _ := h.g.store.ListCalls(CallFilter{Limit: 100})
	for _, c := range calls {
		if strings.Contains(c.ArgsSummary+c.Error, testRepoKey) {
			t.Fatalf("the audit log holds the key: %+v", c)
		}
	}
}

func TestBackupDBCopy(t *testing.T) {
	h := newAppsHarness(t)
	get := func(key string) (int, []byte) {
		req, _ := http.NewRequest("GET", h.srv.URL+"/api/backups/db", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == 200 && resp.ContentLength != int64(len(b)) {
			t.Errorf("Content-Length %d, body %d bytes", resp.ContentLength, len(b))
		}
		return resp.StatusCode, b
	}
	if code, _ := get(h.operator); code != http.StatusForbidden {
		t.Fatalf("an operator key copied the database: %d", code)
	}
	code, b := get(h.agent)
	if code != 200 || !bytes.HasPrefix(b, []byte("SQLite format 3\x00")) {
		t.Fatalf("copy: %d, %d bytes", code, len(b))
	}
}

func TestBackupRequestsInTheQueue(t *testing.T) {
	h := newAppsHarness(t)
	ok := map[string]any{"kind": "backup", "action": "restore", "set": map[string]string{"item": "app:0123456789abcdef0123456789abcdef", "snapshot": strings.Repeat("d", 64)}, "requested_by": "admin@example.com"}
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", ok)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("queue restore: %d %s", code, raw)
	}
	if m["kind"] != "backup" || m["bundle"] != BackupBundle || m["action"] != "restore" {
		t.Errorf("request %s", raw)
	}
	// One backup request at a time.
	now := map[string]any{"kind": "backup", "action": "now"}
	if code, _, _ := h.do(t, h.operator, "POST", "/api/installs", now); code != http.StatusConflict {
		t.Errorf("a second backup request: %d", code)
	}
	for name, in := range map[string]map[string]any{
		"bad item":        {"kind": "backup", "action": "restore", "set": map[string]string{"item": "x;rm -rf"}},
		"bad snapshot":    {"kind": "backup", "action": "restore", "set": map[string]string{"item": "gitea", "snapshot": "--delete"}},
		"restore no item": {"kind": "backup", "action": "restore"},
		"restore newest":  {"kind": "backup", "action": "restore", "set": map[string]string{"item": "gitea"}},
		"short snapshot":  {"kind": "backup", "action": "restore", "set": map[string]string{"item": "gitea", "snapshot": "deadbeef"}},
		"extra setting":   {"kind": "backup", "action": "now", "set": map[string]string{"path": "/"}},
		"add as backup":   {"kind": "backup", "action": "add"},
		"restore bundle":  {"kind": "bundle", "action": "restore", "bundle": "gitea"},
		"purge":           {"kind": "backup", "action": "now", "purge": true},
	} {
		if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", in); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
}
