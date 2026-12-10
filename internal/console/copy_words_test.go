package console

import (
	"html"
	"regexp"
	"strings"
	"testing"
)

// The key to-do on a self-run workspace is in customer words: no gateway,
// operator key, box or install.
func TestKeyRefusedCustomerWords(t *testing.T) {
	if m := regexp.MustCompile(`(?i)gateway|operator|\bbox\b|\binstall\b`).FindString(keyRefused); m != "" {
		t.Errorf("keyRefused says %q: %s", m, keyRefused)
	}
	if !strings.Contains(keyRefused, "team admin") || !strings.Contains(keyRefused, "settings") {
		t.Errorf("keyRefused does not say who fixes it and where: %s", keyRefused)
	}
}

// The API keys page and the MCP address wait use the professional words.
func TestKeysPageWords(t *testing.T) {
	f := newAppTeam(t)
	body := f.admin.do("GET", "/installs/"+f.adminIn+"/keys", nil).Body.String()
	text := html.UnescapeString(visibleText(body))
	for _, want := range []string{"An MCP client gets one address and one key", "Create API key"} {
		if !strings.Contains(text, want) {
			t.Errorf("the keys page lacks %q", want)
		}
	}
	if m := regexp.MustCompile(`Your AI gets|Make the key|\bMade\b`).FindString(text); m != "" {
		t.Errorf("the keys page still says %q", m)
	}
	if k, _ := templateFS.ReadFile("templates/keys.html"); !strings.Contains(string(k), "<th>Created</th>") || strings.Contains(string(k), "<th>Made</th>") {
		t.Error("the keys table's column is not Created")
	}
	b, _ := templateFS.ReadFile("templates/base.html")
	if strings.Contains(string(b), "Your AI address") || !strings.Contains(string(b), "The MCP address is being set up.") {
		t.Error("the MCP address wait still says Your AI address")
	}
}
