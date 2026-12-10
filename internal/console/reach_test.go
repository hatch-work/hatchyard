package console

import (
	"strings"
	"testing"
)

// A workspace the console cannot read shows calmly: a plain line that it
// is setting up, in no error style, on every page that reads it. Site
// admins see the real problem.
func TestUnreachedWorkspaceIsCalm(t *testing.T) {
	f := newAppTeam(t)
	base := "/installs/" + f.adminIn
	pages := []string{base, base + "/apps", base + "/backups", base + "/apps?view=fit", base + "/market", base + "/keys"}
	f.g.srv.Close()
	for _, p := range pages {
		body := f.admin.do("GET", p, nil).Body.String()
		if !strings.Contains(body, `<p class="hint" role="status">`+settingUpProblem+`</p>`) {
			t.Errorf("%s does not say it is setting up", p)
		}
		if strings.Contains(body, `class="error"`) || strings.Contains(body, "For site admins") {
			t.Errorf("%s shows an error or the admins' detail", p)
		}
		if w := downWords.FindString(pageText(body)); w != "" {
			t.Errorf("%s says %q", p, w)
		}
	}
	if _, err := f.e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE id = ?`, f.adminID); err != nil {
		t.Fatal(err)
	}
	if body := f.admin.do("GET", base+"/apps", nil).Body.String(); !strings.Contains(body, `<p class="hint">For site admins: `) {
		t.Error("a site admin does not see the real problem")
	}
}

// A key the workspace no longer accepts is the customer's to reconnect:
// it asks for their input, in the attention tone, not red.
func TestRefusedKeyNeedsYourInput(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.key = "a key the console does not hold"
	f.g.mu.Unlock()
	body := f.admin.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String()
	if !strings.Contains(body, `<p class="callout callout-warn" role="status"><strong>Needs your input.</strong> `) ||
		!strings.Contains(body, "remove this install and add it again with the new key") {
		t.Errorf("a refused key does not ask for input:\n%s", body)
	}
	if strings.Contains(body, `class="error"`) {
		t.Error("a refused key shows in the error style")
	}
}
