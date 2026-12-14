package console

import (
	"html"
	"strings"
	"testing"
)

// The add form says, before it is sent, the address the site will get
// (from the plan, under the domain the gateway serves), the pattern for
// another name, and what pressing Install does.
func TestTemplateFormShowsAddress(t *testing.T) {
	_, a, _, _, id := templateSetup(t)
	form := html.UnescapeString(a.do("GET", "/installs/"+id+"/market/templates/web-app-postgres/install", nil).Body.String())
	for _, want := range []string{addFormAddress, "web-app-postgres.example.com", addFormPattern, "<name>.example.com", addFormOnline} {
		if !strings.Contains(form, want) {
			t.Errorf("the add form lacks %q", want)
		}
	}
	assertOrder(t, form, `id="tmpl-name"`, "web-app-postgres.example.com", addFormOnline, "class=\"install-go\"")
}
