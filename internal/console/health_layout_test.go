package console

import (
	"context"
	"html"
	"os"
	"strings"
	"testing"
)

// The Health page opens with its summary; a problem only the customer can
// fix comes first, in full, ahead of the console's other problems and of
// Find a reference; sections with nothing open are rows of one Checks card.
func TestHealthLayoutCustomerFirstQuietFolded(t *testing.T) {
	e, a := healthEnv(t)
	body := html.UnescapeString(a.do("GET", "/admin/health", nil).Body.String())
	if !strings.Contains(body, healthAllPass) || strings.Contains(body, healthCustomerSub) {
		t.Fatalf("an empty page: no %q, or a customer card", healthAllPass)
	}
	for _, line := range []string{healthStuckQuiet, healthOrdersQuiet, healthInstallsQuiet, healthUnreachQuiet, healthBackupsQuiet, healthErrorsQuiet, healthConsoleQuiet} {
		if !strings.Contains(body, line) {
			t.Errorf("Checks lacks %q", line)
		}
	}
	checks := strings.Index(body, "<h2>"+healthChecksTitle+"</h2>")
	if find := strings.Index(body, "Find a reference"); checks < 0 || find < 0 || find > checks {
		t.Errorf("Find a reference (%d) is not above Checks (%d)", find, checks)
	}

	ctx := context.Background()
	e.srv.raiseProblem(ctx, "net-conn:x:c1", problemNetConnectorOffline, 0, "the connector Warehouse has not been seen for 3 hours.")
	e.srv.raiseProblem(ctx, "mail", problemMailOff, 0, "mail is not set up.")
	body = html.UnescapeString(a.do("GET", "/admin/health", nil).Body.String())
	cust, cons := strings.Index(body, "<h2>"+healthCustomerTitle+"</h2>"), strings.Index(body, "<h2>"+healthConsoleTitle+"</h2>")
	find := strings.Index(body, "Find a reference")
	if !strings.Contains(body, "2 open problems") || cust < 0 || cons < cust || find < cons {
		t.Fatalf("order: customer %d, console %d, find %d", cust, cons, find)
	}
	sec := body[cust:]
	sec = sec[:strings.Index(sec, "</section>")]
	if !strings.Contains(sec, problemLabel(problemNetConnectorOffline)) || strings.Contains(sec, problemLabel(problemMailOff)) {
		t.Errorf("the customer card: %s", sec)
	}
}

// The full cards' titles are the Checks rows' titles.
func TestHealthTitlesMatchTemplate(t *testing.T) {
	b, err := os.ReadFile("templates/health.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{healthConsoleTitle, healthStuckTitle, healthOrdersTitle, healthInstallsTitle, healthUnreachTitle, healthBackupsTitle, healthErrorsTitle} {
		if !strings.Contains(string(b), "<h2>"+title+"</h2>") {
			t.Errorf("health.html has no card titled %q", title)
		}
	}
	if !strings.Contains(string(b), "<h2>Problems on {{.Name}}</h2>") || healthServerPrefix != "Problems on " {
		t.Error("a server's card title and its Checks row differ")
	}
}
