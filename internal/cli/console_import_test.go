package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/console"
	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/mail/mailtest"
)

const importCSV = "company_id,company_name,short_name,email,name,hatch_role,delegate,proposed_role\n" +
	"c-1,Acme Bakery,acme,alice@example.com,Alice,owner,,admin\n" +
	"c-1,Acme Bakery,acme,bob@example.com,,member,,developer\n" +
	"c-2,alice@example.org,,carol@example.org,,owner,,admin\n"

// importSetup is a console environment with an empty database and mail
// going to a recorder (nil: mail not set up).
func importSetup(t *testing.T, rec *mailtest.Recorder) string {
	t.Helper()
	dir := consoleEnv(t)
	st, err := console.OpenStore(os.Getenv("HATCHYARD_CONSOLE_DB"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	old := importMailer
	t.Cleanup(func() { importMailer = old })
	importMailer = func() (mail.Sender, error) {
		if rec == nil {
			return nil, nil
		}
		return rec, nil
	}
	return dir
}

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// consoleRows counts the teams and accounts in the console database.
func consoleRows(t *testing.T) (teams, accounts int) {
	t.Helper()
	st, err := console.OpenStore(os.Getenv("HATCHYARD_CONSOLE_DB"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	all, err := st.AllTeams()
	if err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"alice@example.com", "bob@example.com", "carol@example.org"} {
		if _, err := st.AccountByEmail(email); err == nil {
			accounts++
		}
	}
	return len(all), accounts
}

var linkTokenRE = regexp.MustCompile(`/password/reset/([A-Za-z0-9_-]{43})`)

// Brief 1, 2 and 13 through the command: the answer is JSON on stdout, a
// re-run's is byte-identical with no mail, and no token or link is ever
// printed.
func TestConsoleImportCommand(t *testing.T) {
	rec := &mailtest.Recorder{}
	dir := importSetup(t, rec)
	file := writeFile(t, dir, "people.csv", importCSV)
	code, out, stderr := runCLI("console", "import", file)
	if code != 0 {
		t.Fatalf("import: exit=%d stderr=%q", code, stderr)
	}
	var ans struct {
		Teams    []map[string]string `json:"teams"`
		Accounts []map[string]string `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(out), &ans); err != nil {
		t.Fatalf("stdout is not the JSON answer: %v\n%s", err, out)
	}
	if len(ans.Teams) != 2 || ans.Teams[0]["short_name"] != "acme" || ans.Teams[1]["short_name"] != "alice" || len(ans.Accounts) != 3 {
		t.Fatalf("answer %s", out)
	}
	if !strings.Contains(stderr, "Imported 3 of 3 rows: made 2 teams, 3 accounts and 0 memberships for existing accounts; 0 rows refused; 3 set-your-password emails sent, 0 failed.") {
		t.Fatalf("summary %q", stderr)
	}
	sent := rec.Sent()
	if len(sent) != 3 {
		t.Fatalf("%d mails", len(sent))
	}
	for _, m := range sent {
		l := linkTokenRE.FindStringSubmatch(m.Text)
		if l == nil {
			t.Fatalf("no link in %q", m.Text)
		}
		if strings.Contains(out+stderr, l[1]) {
			t.Fatal("a token was printed")
		}
	}
	if strings.Contains(out+stderr, "/password/reset") {
		t.Fatal("a link was printed")
	}

	rec.Reset()
	code, again, stderr := runCLI("console", "import", file)
	if code != 0 || again != out {
		t.Fatalf("re-run: exit=%d stderr=%q\n%s\n%s", code, stderr, out, again)
	}
	if len(rec.Sent()) != 0 {
		t.Fatal("a re-run sent mail")
	}
	if teams, accounts := consoleRows(t); teams != 2 || accounts != 3 {
		t.Fatalf("%d teams, %d accounts", teams, accounts)
	}
}

// A refused row exits 1, and the others are still imported.
func TestConsoleImportRefusedRow(t *testing.T) {
	dir := importSetup(t, nil)
	file := writeFile(t, dir, "people.csv", importCSV+"c-3,Gamma,,not-an-email,,,,admin\n")
	code, out, stderr := runCLI("console", "import", "--no-mail", file)
	if code != 1 || !strings.Contains(stderr, `line 5: email "not-an-email" is not a valid email address; correct it`) ||
		!strings.Contains(stderr, "1 row refused") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(out, `"teams"`) {
		t.Fatalf("no answer: %q", out)
	}
	if teams, accounts := consoleRows(t); teams != 2 || accounts != 3 {
		t.Fatalf("%d teams, %d accounts", teams, accounts)
	}
}

// Brief 8: a bad header, too large a file or too many rows exits 2 and
// changes nothing: the database is not even opened.
func TestConsoleImportFileErrors(t *testing.T) {
	dir := importSetup(t, &mailtest.Recorder{})
	header := "company_id,company_name,short_name,email,name,hatch_role,delegate,proposed_role\n"
	var many strings.Builder
	many.WriteString(header)
	for i := 0; i <= console.MaxImportRows; i++ {
		many.WriteString("c-1,Acme,,p" + strings.Repeat("x", i%5) + "@example.com,,,,admin\n")
	}
	for name, c := range map[string]struct{ body, want string }{
		"header":   {"email,company_id\n", "first line must be exactly company_id,company_name,short_name,email,name,hatch_role,delegate,proposed_role"},
		"large":    {header + strings.Repeat("x", console.MaxImportBytes), "larger than 10 MB"},
		"many":     {many.String(), "more than 20000 rows"},
		"missing":  {"", "could not be opened"},
		"invalid":  {header + "c-1,\"Acme,,a@example.com,,,,admin\n", "not valid CSV"},
		"not utf8": {header + "c-1,Acme\xff,,a@example.com,,,,admin\n", "not UTF-8"},
		// A quote error in the first field once made Go's csv panic in FieldPos.
		"quote in first field": {header + "c\"1,Acme,,a@example.com,,,,admin\n", "not valid CSV: line 2"},
	} {
		before, err := os.ReadFile(os.Getenv("HATCHYARD_CONSOLE_DB"))
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "absent.csv")
		if name != "missing" {
			file = writeFile(t, dir, name+".csv", c.body)
		}
		code, out, stderr := runCLI("console", "import", file)
		if code != 2 || !strings.Contains(stderr, c.want) || !strings.Contains(stderr, "Nothing was changed.") || out != "" ||
			strings.Contains(stderr, "panic") {
			t.Errorf("%s: exit=%d stdout=%q stderr=%q", name, code, out, stderr)
		}
		if after, err := os.ReadFile(os.Getenv("HATCHYARD_CONSOLE_DB")); err != nil || string(after) != string(before) {
			t.Errorf("%s: the database file changed (%v)", name, err)
		}
	}
	for _, args := range [][]string{{}, {"a.csv", "b.csv"}, {"--bogus", "a.csv"}} {
		if code, _, _ := runCLI(append([]string{"console", "import"}, args...)...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	if teams, accounts := consoleRows(t); teams != 0 || accounts != 0 {
		t.Fatalf("%d teams, %d accounts", teams, accounts)
	}
}

// Without a database the command makes none.
func TestConsoleImportNeedsDatabase(t *testing.T) {
	dir := consoleEnv(t)
	file := writeFile(t, dir, "people.csv", importCSV)
	code, _, stderr := runCLI("console", "import", "--no-mail", file)
	if code != 2 || !strings.Contains(stderr, "no console database") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "console.db")); !os.IsNotExist(err) {
		t.Fatal("import made a database")
	}
}

// Brief 10: mail not set up and no --no-mail exits 2 and changes nothing;
// with --no-mail the import goes ahead and sends nothing.
func TestConsoleImportMailNotSetUp(t *testing.T) {
	dir := importSetup(t, nil)
	file := writeFile(t, dir, "people.csv", importCSV)
	code, out, stderr := runCLI("console", "import", file)
	if code != 2 || !strings.Contains(stderr, "mail is not set up") || !strings.Contains(stderr, "--no-mail") || out != "" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if teams, accounts := consoleRows(t); teams != 0 || accounts != 0 {
		t.Fatalf("%d teams, %d accounts", teams, accounts)
	}
	code, _, stderr = runCLI("console", "import", "--no-mail", file)
	if code != 0 || !strings.Contains(stderr, "no set-your-password emails sent (--no-mail)") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	if teams, accounts := consoleRows(t); teams != 2 || accounts != 3 {
		t.Fatalf("%d teams, %d accounts", teams, accounts)
	}
}

// Brief 12: --dry-run changes nothing and sends nothing; new ones are
// listed on stderr only.
func TestConsoleImportDryRun(t *testing.T) {
	rec := &mailtest.Recorder{}
	dir := importSetup(t, rec)
	file := writeFile(t, dir, "people.csv", importCSV)
	code, out, stderr := runCLI("console", "import", "--dry-run", file)
	if code != 0 || out != "{\n  \"teams\": [],\n  \"accounts\": []\n}\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if !strings.Contains(stderr, "dry run: line 2: would make account alice@example.com") ||
		!strings.Contains(stderr, "Dry run, nothing was changed: 3 of 3 rows would be imported") {
		t.Fatalf("stderr %q", stderr)
	}
	if teams, accounts := consoleRows(t); teams != 0 || accounts != 0 || len(rec.Sent()) != 0 {
		t.Fatalf("%d teams, %d accounts, %d mails", teams, accounts, len(rec.Sent()))
	}
}

// The help names the command, and says "Forgot your password?" is the
// fallback.
func TestConsoleImportHelp(t *testing.T) {
	_, _, stderr := runCLI("console", "import")
	if !strings.Contains(stderr, "hatchyard console import [--dry-run] [--no-mail] [--rename-issued] FILE.csv") || !strings.Contains(stderr, `"Forgot your password?"`) ||
		!strings.Contains(stderr, "  --rename-issued  ") {
		t.Fatalf("help %q", stderr)
	}
	_, _, stderr = runCLI("console", "--help")
	if !strings.Contains(stderr, "hatchyard console import") {
		t.Fatalf("console help %q", stderr)
	}
}
