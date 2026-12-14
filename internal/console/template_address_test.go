package console

import (
	"html"
	"strings"
	"testing"
)

// The add form says, before it is sent, the address the site will get
// (from the plan, under the domain the gateway serves), the pattern for
// another name, and, on a form that builds and deploys, what pressing
// Install does. console.js updates the address as the name is typed.
func TestTemplateFormShowsAddress(t *testing.T) {
	_, a, _, _, id := templateSetup(t)
	form := html.UnescapeString(a.do("GET", "/installs/"+id+"/market/templates/web-app-postgres/install", nil).Body.String())
	for _, want := range []string{addFormAddress, "web-app-postgres.example.com", addFormPattern, "<name>.example.com", addFormOnline,
		`data-addresses`, `data-address="<name>.example.com"`} {
		if !strings.Contains(form, want) {
			t.Errorf("the add form lacks %q", want)
		}
	}
	assertOrder(t, form, `id="tmpl-name"`, "web-app-postgres.example.com", addFormOnline, "class=\"install-go\"")
	if !allowedScriptTag(form) {
		t.Error("the form has a script other than the first-party ones")
	}
	js, err := scriptFS.ReadFile("static/console.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[data-addresses]", "[data-address]", `.split("<name>").join(name)`, ".textContent"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("console.js lacks %s", want)
		}
	}

	// A set of ready-made apps builds nothing: no line saying it does.
	kit := a.do("GET", "/installs/"+id+"/market/templates/marketing-kit/install", nil).Body.String()
	if strings.Contains(kit, addFormOnline) {
		t.Error("a template that builds nothing says it builds")
	}
}
