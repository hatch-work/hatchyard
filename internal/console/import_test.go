package console

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/mail/mailtest"
)

// setPasswordLinkRE is the link a set-your-password email holds.
var setPasswordLinkRE = regexp.MustCompile(regexp.QuoteMeta(testPublicURL) + `/password/reset/([A-Za-z0-9_-]{43})\.`)

// importFile is an import file: the header, then rows.
func importFile(rows ...string) string {
	return ImportHeader + "\n" + strings.Join(rows, "\n") + "\n"
}

// importEnv is a console with a mail recorder, and an import that uses its
// clock and cheap password hashing.
type importEnv struct {
	*testEnv
	sent *mailtest.Recorder
}

func newImportEnv(t *testing.T) *importEnv {
	t.Helper()
	e, sent := newResetEnv(t)
	return &importEnv{testEnv: e, sent: sent}
}

func (e *importEnv) options(dry bool, m mail.Sender) ImportOptions {
	return ImportOptions{DryRun: dry, Mail: m, PublicURL: testPublicURL, Now: e.clock.Now, params: cheapParams}
}

// run imports file with mail to the recorder.
func (e *importEnv) run(file string) *ImportReport {
	e.t.Helper()
	return e.runWith(file, e.options(false, e.sent))
}

func (e *importEnv) runWith(file string, opt ImportOptions) *ImportReport {
	e.t.Helper()
	rep, err := ImportCSV(context.Background(), e.store, []byte(file), opt)
	if err != nil {
		e.t.Fatalf("import: %v", err)
	}
	return rep
}

// answerJSON is the report's answer as the command prints it.
func answerJSON(t *testing.T, rep *ImportReport) string {
	t.Helper()
	b, err := json.MarshalIndent(rep.Answer, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// tables are the tables an import may change.
var importTables = []string{"teams", "accounts", "memberships", "company_teams", "password_resets", "audit"}

func (e *importEnv) counts() map[string]int {
	out := map[string]int{}
	for _, tb := range importTables {
		out[tb] = rowCount(e.t, e.testEnv, tb)
	}
	return out
}

func (e *importEnv) mustTeamOf(companyID string) Team {
	e.t.Helper()
	var id int64
	if err := e.store.db.QueryRow(`SELECT team_id FROM company_teams WHERE company_id = ?`, companyID).Scan(&id); err != nil {
		e.t.Fatalf("company %s: %v", companyID, err)
	}
	tm, err := e.store.Team(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return tm
}

func (e *importEnv) mustAccount(email string) Account {
	e.t.Helper()
	a, err := e.store.AccountByEmail(email)
	if err != nil {
		e.t.Fatalf("account %s: %v", email, err)
	}
	return a
}

// setPasswordToken is the token in the set-your-password email to email.
func setPasswordToken(t *testing.T, sent []mail.Message, email string) string {
	t.Helper()
	for _, m := range sent {
		if m.To != email {
			continue
		}
		if m.Subject != "Set your Hatchyard password" {
			t.Fatalf("subject %q", m.Subject)
		}
		link := setPasswordLinkRE.FindStringSubmatch(m.Text)
		if link == nil {
			t.Fatalf("no link in the mail: %q", m.Text)
		}
		want := "A Hatchyard account was made for you. Open this link within 7 days to choose your password: " + testPublicURL +
			"/password/reset/" + link[1] + `. If the link has expired, use "Forgot your password?" on the Hatchyard sign-in page to get a new one.`
		if m.Text != want {
			t.Fatalf("mail text %q, want %q", m.Text, want)
		}
		return link[1]
	}
	t.Fatalf("no mail to %s", email)
	return ""
}

// noSecrets fails when any token mailed so far, or any link, is in the
// report's words.
func noSecrets(t *testing.T, rep *ImportReport, sent []mail.Message) {
	t.Helper()
	text := strings.Join(rep.Refused, "\n") + strings.Join(rep.Warnings, "\n") + strings.Join(rep.Planned, "\n") +
		strings.Join(rep.MailFailures, "\n") + answerJSON(t, rep)
	if strings.Contains(text, "/password/reset") {
		t.Fatalf("the report holds a link: %s", text)
	}
	for _, m := range sent {
		if l := setPasswordLinkRE.FindStringSubmatch(m.Text); l != nil && strings.Contains(text, l[1]) {
			t.Fatal("the report holds a token")
		}
	}
}

var freshFile = importFile(
	"c-100,Acme Bakery,acme,alice@example.com,Alice Baker,owner,,admin",
	"c-100,Acme Bakery,acme,Bob@Example.com,,member,yes,developer",
	"c-200,Beta Studio,,carol@example.com,,owner,,admin",
	"c-200,Beta Studio,,dave@example.com,Dave,member,,contributor",
)

// Brief 1: a fresh import makes the teams, accounts and memberships, and
// the answer's sub is the ID token's subject.
func TestImportFresh(t *testing.T) {
	e := newImportEnv(t)
	secret := e.addClient(oidcHatch)
	rep := e.run(freshFile)
	if len(rep.Refused) != 0 || len(rep.Warnings) != 0 || len(rep.MailFailures) != 0 {
		t.Fatalf("refused %v warnings %v failures %v", rep.Refused, rep.Warnings, rep.MailFailures)
	}
	if rep.TeamsMade != 2 || rep.AccountsMade != 4 || rep.MembersAdded != 0 || rep.MailSent != 4 {
		t.Fatalf("report %+v", rep)
	}
	acme, beta := e.mustTeamOf("c-100"), e.mustTeamOf("c-200")
	if acme.Name != "Acme Bakery" || acme.ShortName != "acme" || beta.Name != "Beta Studio" || beta.ShortName != "beta-studio" {
		t.Fatalf("teams %+v %+v", acme, beta)
	}
	want := map[string]struct {
		team Team
		role Role
		name string
	}{
		"alice@example.com": {acme, RoleAdmin, "Alice Baker"},
		"bob@example.com":   {acme, RoleDeveloper, ""},
		"carol@example.com": {beta, RoleAdmin, ""},
		"dave@example.com":  {beta, RoleContributor, "Dave"},
	}
	var accounts []ImportAccount
	for _, email := range []string{"alice@example.com", "bob@example.com", "carol@example.com", "dave@example.com"} {
		w := want[email]
		a := e.mustAccount(email)
		if a.Admin || a.Disabled || a.Name != w.name {
			t.Errorf("%s: %+v", email, a)
		}
		m, err := e.store.MembershipOf(a.ID)
		if err != nil || m.TeamID != w.team.ID || m.Role != w.role {
			t.Errorf("%s: membership %+v %v", email, m, err)
		}
		// Nobody imported has an end date, contributors included.
		if !m.Expires.IsZero() {
			t.Errorf("%s: membership end %v", email, m.Expires)
		}
		// The password is a real hash nobody knows: no password matches.
		if !strings.HasPrefix(a.PasswordHash, "$argon2id$") || VerifyPassword(a.PasswordHash, "") {
			t.Errorf("%s: password hash %q", email, a.PasswordHash)
		}
		accounts = append(accounts, ImportAccount{Email: email, Sub: strconv.FormatInt(a.ID, 10)})
	}
	wantAnswer := ImportAnswer{
		Teams: []ImportTeam{
			{CompanyID: "c-100", TeamID: strconv.FormatInt(acme.ID, 10), ShortName: "acme"},
			{CompanyID: "c-200", TeamID: strconv.FormatInt(beta.ID, 10), ShortName: "beta-studio"},
		},
		Accounts: accounts,
	}
	wantJSON, _ := json.MarshalIndent(wantAnswer, "", "  ")
	if got := answerJSON(t, rep); got != string(wantJSON) {
		t.Fatalf("answer\n%s\nwant\n%s", got, wantJSON)
	}
	// Exactly these keys, all strings.
	var raw map[string][]map[string]any
	if err := json.Unmarshal([]byte(answerJSON(t, rep)), &raw); err != nil || len(raw) != 2 {
		t.Fatalf("answer shape: %v %v", raw, err)
	}
	for _, row := range append(raw["teams"], raw["accounts"]...) {
		for k, v := range row {
			if _, ok := v.(string); !ok {
				t.Errorf("%s is %T", k, v)
			}
		}
	}

	// Alice sets her password through the mailed link, signs in to Hatch,
	// and the ID token's sub and team short name are the answer's.
	tok := setPasswordToken(t, e.sent.Sent(), "alice@example.com")
	b := e.browser("192.0.2.150")
	if rec := b.setNewPassword(b.openReset(tok), newPassword); rec.Code != http.StatusOK {
		t.Fatalf("set password: %d %s", rec.Code, rec.Body.String())
	}
	b.mustSignIn("alice@example.com", newPassword)
	code := (&oidcEnv{testEnv: e.testEnv}).mustCode(b, nil).Get("code")
	claims := e.idClaims(mustTokens(t, e.postToken(codeForm(code), "hatch", secret)).IDToken)
	if claims["sub"] != rep.Answer.Accounts[0].Sub || claims["team_short_name"] != rep.Answer.Teams[0].ShortName {
		t.Fatalf("ID token sub %v team %v, answer %+v", claims["sub"], claims["team_short_name"], rep.Answer)
	}
	noSecrets(t, rep, e.sent.Sent())
}

// Brief 2: the same file again gives a byte-identical answer, makes
// nothing and sends no mail.
func TestImportRerunIsIdentical(t *testing.T) {
	e := newImportEnv(t)
	first := e.run(freshFile)
	before := e.counts()
	e.sent.Reset()
	e.clock.Advance(time.Hour)
	again := e.run(freshFile)
	if answerJSON(t, first) != answerJSON(t, again) {
		t.Fatalf("answers differ:\n%s\n%s", answerJSON(t, first), answerJSON(t, again))
	}
	if after := e.counts(); !mapsEqual(before, after) {
		t.Fatalf("rows changed: %v -> %v", before, after)
	}
	if n := len(e.sent.Sent()); n != 0 {
		t.Fatalf("%d mails on a re-run", n)
	}
	if again.TeamsMade+again.AccountsMade+again.MembersAdded+again.MailSent != 0 || len(again.Refused)+len(again.Warnings) != 0 {
		t.Fatalf("re-run report %+v", again)
	}
}

func mapsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Brief 3: a given short name is kept; a taken one refuses every row of
// its company and the other companies are still imported; an invalid one
// is refused.
func TestImportShortNames(t *testing.T) {
	e := newImportEnv(t)
	e.addAccount("owner@example.org", "a long test password", false) // team "owner"
	rep := e.run(importFile(
		"c-1,Kept Name,kept-1,a@example.com,,,,admin",
		"c-2,Taken,owner,b@example.com,,,,admin",
		"c-2,Taken,owner,c@example.com,,,,developer",
		"c-3,Bad,Bad_Name,d@example.com,,,,admin",
		"c-4,Dashes,-x-,e@example.com,,,,admin",
		"c-5,Two,kept-1,f@example.com,,,,admin",
	))
	if tm := e.mustTeamOf("c-1"); tm.ShortName != "kept-1" {
		t.Fatalf("short name %q", tm.ShortName)
	}
	want := []string{
		"line 3: short name owner is already used by another team; choose another, or leave short_name empty to have one made",
		"line 4: short name owner is already used by another team; choose another, or leave short_name empty to have one made",
		`line 5: short name "Bad_Name" is not allowed: use 3 to 40 lower-case letters, digits and single dashes, with no dash at either end`,
		`line 6: short name "-x-" is not allowed: use 3 to 40 lower-case letters, digits and single dashes, with no dash at either end`,
		"line 7: short name kept-1 is also asked for by company c-1; give each company its own short name",
	}
	if strings.Join(rep.Refused, "\n") != strings.Join(want, "\n") {
		t.Fatalf("refused:\n%s\nwant\n%s", strings.Join(rep.Refused, "\n"), strings.Join(want, "\n"))
	}
	if rep.TeamsMade != 1 || len(rep.Answer.Teams) != 1 || len(rep.Answer.Accounts) != 1 {
		t.Fatalf("report %+v", rep)
	}
	for _, email := range []string{"b@example.com", "c@example.com", "d@example.com", "e@example.com", "f@example.com"} {
		if _, err := e.store.AccountByEmail(email); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s was made: %v", email, err)
		}
	}
	// The mapped team keeps its short name: another one in the file refuses
	// the company and changes nothing.
	rep = e.run(importFile("c-1,Kept Name,other-name,a@example.com,,,,admin"))
	if strings.Join(rep.Refused, "\n") != "line 2: short name other-name does not match the team's existing short name kept-1; give kept-1 or leave short_name empty" {
		t.Fatalf("refused %v", rep.Refused)
	}
	// Nor is the team renamed.
	rep = e.run(importFile("c-1,New Name,,a@example.com,,,,admin"))
	if len(rep.Refused) != 0 {
		t.Fatalf("refused %v", rep.Refused)
	}
	if tm := e.mustTeamOf("c-1"); tm.Name != "Kept Name" || tm.ShortName != "kept-1" {
		t.Fatalf("team %+v", tm)
	}
}

// Brief 4: an empty short name follows the console's own rule.
func TestImportEmptyShortNameFromEmail(t *testing.T) {
	e := newImportEnv(t)
	rep := e.run(importFile("c-1,alice@example.com,,alice@example.com,,,,admin"))
	if len(rep.Refused) != 0 || rep.Answer.Teams[0].ShortName != "alice" {
		t.Fatalf("report %+v", rep)
	}
}

// Brief 5: an existing account is kept: its password works, its name and
// flags stay, and it gets no mail. The console keeps every account in one
// team, so it joins only when it is in none.
func TestImportKeepsExistingAccount(t *testing.T) {
	e := newImportEnv(t)
	id := e.addAccount("kept@example.com", "a long test password", false)
	if err := e.store.SetName(id, "Kept Person"); err != nil {
		t.Fatal(err)
	}
	// It left its own team.
	if _, err := e.store.db.Exec(`DELETE FROM memberships WHERE account_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	before := e.mustAccount("kept@example.com")
	rep := e.run(importFile(
		"c-1,Acme,,new@example.com,,,,admin",
		"c-1,Acme,,kept@example.com,Another Name,,,developer",
	))
	if len(rep.Refused) != 0 || rep.AccountsMade != 1 || rep.MembersAdded != 1 || rep.MailSent != 1 {
		t.Fatalf("report %+v", rep)
	}
	after := e.mustAccount("kept@example.com")
	if after.PasswordHash != before.PasswordHash || after.Name != "Kept Person" || after.Admin || after.Disabled {
		t.Fatalf("account changed: %+v", after)
	}
	if m, err := e.store.MembershipOf(id); err != nil || m.TeamID != e.mustTeamOf("c-1").ID || m.Role != RoleDeveloper {
		t.Fatalf("membership %+v %v", m, err)
	}
	for _, m := range e.sent.Sent() {
		if m.To == "kept@example.com" {
			t.Fatal("the existing account was mailed")
		}
	}
	e.browser("192.0.2.151").mustSignIn("kept@example.com", "a long test password")
	if rep.Answer.Accounts[0].Email != "kept@example.com" || rep.Answer.Accounts[0].Sub != strconv.FormatInt(id, 10) {
		t.Fatalf("answer %+v", rep.Answer)
	}
}

// An existing account imported as a contributor joins with no end date,
// and keeps access past 90 days.
func TestImportExistingContributorHasNoEnd(t *testing.T) {
	e := newImportEnv(t)
	id := e.addAccount("kept@example.com", "a long test password", false)
	if _, err := e.store.db.Exec(`DELETE FROM memberships WHERE account_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	rep := e.run(importFile(
		"c-1,Acme,,new@example.com,,,,admin",
		"c-1,Acme,,kept@example.com,,,,contributor",
	))
	if len(rep.Refused) != 0 || rep.MembersAdded != 1 {
		t.Fatalf("report %+v", rep)
	}
	m, err := e.store.MembershipOf(id)
	if err != nil || m.Role != RoleContributor || !m.Expires.IsZero() {
		t.Fatalf("membership %+v %v, want a contributor with no end", m, err)
	}
	e.clock.Advance(91 * 24 * time.Hour)
	b := e.browser("192.0.2.152")
	b.mustSignIn("kept@example.com", "a long test password")
	if rec := b.do("GET", "/credentials", nil); rec.Code != http.StatusOK {
		t.Fatalf("after 91 days: %d", rec.Code)
	}
}

// An account already in another team is refused: the console keeps every
// account in exactly one team. Nothing about it changes.
func TestImportRefusesAccountInAnotherTeam(t *testing.T) {
	e := newImportEnv(t)
	id := e.addAccount("busy@example.com", "a long test password", false)
	own, _ := e.store.MembershipOf(id)
	rep := e.run(importFile(
		"c-1,Acme,,boss@example.com,,,,admin",
		"c-1,Acme,,busy@example.com,,,,developer",
	))
	want := "line 3: busy@example.com is already in another team; an account can be in only one team on this console, so remove them from that team first or leave this row out"
	if strings.Join(rep.Refused, "\n") != want {
		t.Fatalf("refused %v", rep.Refused)
	}
	if m, _ := e.store.MembershipOf(id); m.TeamID != own.TeamID || m.Role != RoleAdmin {
		t.Fatalf("membership changed: %+v", m)
	}
	if len(rep.Answer.Accounts) != 1 || rep.Answer.Accounts[0].Email != "boss@example.com" {
		t.Fatalf("answer %+v", rep.Answer)
	}
}

// Brief 6: one person in two companies. The console keeps every account in
// one team (memberships_one_team), so the person gets one account in the
// first company's team, and the other company's row is refused with the
// line it conflicts with.
func TestImportPersonInTwoCompanies(t *testing.T) {
	e := newImportEnv(t)
	rep := e.run(importFile(
		"c-2,Second,,both@example.com,,,,developer",
		"c-2,Second,,lead2@example.com,,,,admin",
		"c-1,First,,both@example.com,,,,admin",
	))
	want := "line 2: both@example.com is also listed for company c-1 on line 4; an account can be in only one team on this console, so list them under one company only"
	if strings.Join(rep.Refused, "\n") != want {
		t.Fatalf("refused %v", rep.Refused)
	}
	if n := rowCount(t, e.testEnv, "accounts"); n != 2 {
		t.Fatalf("%d accounts", n)
	}
	a := e.mustAccount("both@example.com")
	if m, _ := e.store.MembershipOf(a.ID); m.TeamID != e.mustTeamOf("c-1").ID {
		t.Fatalf("membership %+v", m)
	}
	if len(rep.Answer.Teams) != 2 || len(rep.Answer.Accounts) != 2 {
		t.Fatalf("answer %+v", rep.Answer)
	}
}

// Brief 7: an existing membership keeps its role, with a warning.
func TestImportKeepsMembershipRole(t *testing.T) {
	e := newImportEnv(t)
	e.run(freshFile)
	rep := e.run(strings.Replace(freshFile, "Bob@Example.com,,member,yes,developer", "bob@example.com,,member,yes,admin", 1))
	if len(rep.Refused) != 0 || len(rep.Warnings) != 1 ||
		rep.Warnings[0] != "line 3: bob@example.com stays developer in company c-100's team; the file asks for admin, which the import does not change" {
		t.Fatalf("report %+v", rep)
	}
	if m, _ := e.store.MembershipOf(e.mustAccount("bob@example.com").ID); m.Role != RoleDeveloper {
		t.Fatalf("role %s", m.Role)
	}
}

// Brief 8: a bad header, too large a file or too many rows changes nothing.
func TestImportFileErrors(t *testing.T) {
	e := newImportEnv(t)
	before := e.counts()
	many := make([]string, MaxImportRows+1)
	for i := range many {
		many[i] = "c-1,Acme,,p" + strconv.Itoa(i) + "@example.com,,,,admin"
	}
	for name, file := range map[string]string{
		"empty":        "",
		"other header": "company,company_name,short_name,email,name,hatch_role,delegate,proposed_role\nc-1,Acme,,a@example.com,,,,admin\n",
		"reordered":    "company_name,company_id,short_name,email,name,hatch_role,delegate,proposed_role\n",
		"too large":    ImportHeader + "\n" + strings.Repeat("x", MaxImportBytes),
		"too many":     importFile(many...),
		"bad quotes":   importFile(`c-1,"Acme,,a@example.com,,,,admin`),
		"quote in id":  importFile(`c"1,Acme,,a@example.com,,,,admin`),
		"after quote":  importFile(`"c-1"x,Acme,,a@example.com,,,,admin`),
		"not utf-8":    importFile("c-1,Acme\xff,,a@example.com,,,,admin"),
	} {
		_, err := ImportCSV(context.Background(), e.store, []byte(file), e.options(false, e.sent))
		var fe *ImportFileError
		if !errors.As(err, &fe) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Exactly the limit is fine.
	rep := e.runWith(importFile(many[:MaxImportRows]...), e.options(true, nil))
	if rep.Rows != MaxImportRows {
		t.Fatalf("%d rows", rep.Rows)
	}
	if after := e.counts(); !mapsEqual(before, after) || len(e.sent.Sent()) != 0 {
		t.Fatalf("changed: %v -> %v", before, after)
	}
}

// Brief 9: a bad email, role, name or company name refuses its row, with
// the line number.
func TestImportRowChecks(t *testing.T) {
	rlo := string(rune(0x202E)) // right-to-left override
	e := newImportEnv(t)
	rep := e.run(importFile(
		"c-1,Acme,,ok@example.com,,,,admin",
		"c-1,Acme,,not-an-email,,,,developer",
		"c-1,Acme,,role@example.com,,,,owner",
		"c-1,Acme,,name@example.com,Mallory"+rlo+"gnp.exe,,,developer",
		"c-2,Evil"+rlo+"Co,,evil@example.com,,,,admin",
		`"c-1","Acme","","quoted@example.com","Line`+"\n"+`Break",,,developer`,
		",Acme,,noid@example.com,,,,admin",
		"c-1,Acme,,ok@example.com,,,,developer",
		"c-1,Acme,,,,,,developer",
		"c-1,Acme,,empty-role@example.com,,,,",
		"c-3,,,noname@example.com,,,,admin",
		"c-1,Acme,,short@example.com,,,admin",
	))
	want := []string{
		`line 3: email "not-an-email" is not a valid email address; correct it`,
		`line 4: proposed_role "owner" must be admin, developer or contributor`,
		"line 5: name is longer than 100 characters or holds a hidden or control character; correct it or leave it empty",
		"line 6: company_name holds a hidden or control character; remove it",
		"line 7: name is longer than 100 characters or holds a hidden or control character; correct it or leave it empty",
		"line 9: company_id is empty; fill it in",
		"line 10: ok@example.com is already listed for company c-1 on line 2; remove the repeated row",
		"line 11: email is empty; fill it in",
		"line 12: proposed_role is empty; give admin, developer or contributor",
		"line 13: company_name is empty; fill it in",
		"line 14: it has 7 fields, and every row needs 8; check its commas and quotes",
	}
	if strings.Join(rep.Refused, "\n") != strings.Join(want, "\n") {
		t.Fatalf("refused:\n%s\nwant\n%s", strings.Join(rep.Refused, "\n"), strings.Join(want, "\n"))
	}
	if rep.Rows != 12 || rep.RowsRefused != 11 || len(rep.Answer.Accounts) != 1 {
		t.Fatalf("report %+v", rep)
	}
}

// A company whose rows disagree is refused whole, and so is a new team
// with no admin.
func TestImportCompanyChecks(t *testing.T) {
	e := newImportEnv(t)
	rep := e.run(importFile(
		"c-1,Acme,,a@example.com,,,,admin",
		"c-1,Acme Ltd,,b@example.com,,,,developer",
		"c-2,Beta,,c@example.com,,,,developer",
		"c-3,Gamma,,d@example.com,,,,admin",
	))
	want := []string{
		"line 2: the rows of company c-1 give different company names or short names; every row of a company must give the same ones",
		"line 3: the rows of company c-1 give different company names or short names; every row of a company must give the same ones",
		"line 4: company c-2 has no one with proposed_role admin who can be added; a new team needs an admin, so give at least one of its people proposed_role admin",
	}
	if strings.Join(rep.Refused, "\n") != strings.Join(want, "\n") {
		t.Fatalf("refused:\n%s", strings.Join(rep.Refused, "\n"))
	}
	if rep.TeamsMade != 1 || rowCount(t, e.testEnv, "company_teams") != 1 {
		t.Fatalf("report %+v", rep)
	}
}

// Brief 10 (store half): with no mail, the import goes ahead and sends
// nothing. The command's half is in internal/cli.
func TestImportWithoutMail(t *testing.T) {
	e := newImportEnv(t)
	rep := e.runWith(freshFile, e.options(false, nil))
	if rep.AccountsMade != 4 || rep.MailSent != 0 || len(e.sent.Sent()) != 0 || rowCount(t, e.testEnv, "password_resets") != 0 {
		t.Fatalf("report %+v", rep)
	}
}

// Brief 11: the link works after 2 hours, so it is not the reset link's
// hour, and not after 7 days and a minute. Using it sets the password
// through the reset flow (setPasswordTx).
func TestImportSetPasswordLinkLasts7Days(t *testing.T) {
	e := newImportEnv(t)
	e.run(freshFile)
	alice := setPasswordToken(t, e.sent.Sent(), "alice@example.com")
	bob := setPasswordToken(t, e.sent.Sent(), "bob@example.com")

	e.clock.Advance(2 * time.Hour)
	b := e.browser("192.0.2.160")
	if rec := b.setNewPassword(b.openReset(alice), newPassword); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Your password was changed") {
		t.Fatalf("after 2 hours: %d %s", rec.Code, rec.Body.String())
	}
	b.mustSignIn("alice@example.com", newPassword)
	if n := len(e.auditRows("password_reset_used")); n != 1 {
		t.Fatalf("%d password_reset_used lines", n)
	}

	e.clock.Advance(inviteLife - 2*time.Hour + time.Minute)
	b2 := e.browser("192.0.2.161")
	if rec := b2.do("GET", "/password/reset/"+bob, nil); rec.Code != http.StatusGone {
		t.Fatalf("after 7 days and a minute: %d", rec.Code)
	}
}

// A failed send is reported with the email and why, never the link; the
// account stays, and a re-run sends nothing.
func TestImportMailFailure(t *testing.T) {
	e := newImportEnv(t)
	e.sent.FailWith(errors.New("the mail server said no"))
	rep := e.run(freshFile)
	if rep.MailSent != 0 || len(rep.MailFailures) != 4 || rep.AccountsMade != 4 {
		t.Fatalf("report %+v", rep)
	}
	if rep.MailFailures[0] != `the set-your-password email to alice@example.com was not sent: the mail server said no; they can use "Forgot your password?" on the sign-in page` {
		t.Fatalf("failure %q", rep.MailFailures[0])
	}
	noSecrets(t, rep, nil)
	e.sent.FailWith(nil)
	if rep := e.run(freshFile); rep.MailSent != 0 || len(e.sent.Sent()) != 0 {
		t.Fatalf("re-run mailed: %+v", rep)
	}
}

// Brief 12: a dry run changes nothing and sends nothing; its answer has
// only what already exists, and the rest is planned.
func TestImportDryRun(t *testing.T) {
	e := newImportEnv(t)
	e.run(importFile("c-100,Acme Bakery,acme,alice@example.com,Alice Baker,owner,,admin"))
	e.sent.Reset()
	before := e.counts()
	rep := e.runWith(freshFile, e.options(true, e.sent))
	if after := e.counts(); !mapsEqual(before, after) || len(e.sent.Sent()) != 0 {
		t.Fatalf("dry run changed: %v -> %v, %d mails", before, after, len(e.sent.Sent()))
	}
	acme := e.mustTeamOf("c-100")
	alice := e.mustAccount("alice@example.com")
	wantJSON, _ := json.MarshalIndent(ImportAnswer{
		Teams:    []ImportTeam{{CompanyID: "c-100", TeamID: strconv.FormatInt(acme.ID, 10), ShortName: "acme"}},
		Accounts: []ImportAccount{{Email: "alice@example.com", Sub: strconv.FormatInt(alice.ID, 10)}},
	}, "", "  ")
	if got := answerJSON(t, rep); got != string(wantJSON) {
		t.Fatalf("answer %s", got)
	}
	wantPlan := []string{
		"line 3: would make account bob@example.com in company c-100's team, as developer",
		`would make team "Beta Studio" for company c-200, short name made from its name`,
		"line 4: would make account carol@example.com in company c-200's team, as admin",
		"line 5: would make account dave@example.com in company c-200's team, as contributor",
	}
	if strings.Join(rep.Planned, "\n") != strings.Join(wantPlan, "\n") {
		t.Fatalf("planned:\n%s", strings.Join(rep.Planned, "\n"))
	}
	if rep.TeamsMade != 1 || rep.AccountsMade != 3 {
		t.Fatalf("report %+v", rep)
	}
	// An empty database: an empty answer, with both lists present.
	e2 := newImportEnv(t)
	if got := answerJSON(t, e2.runWith(freshFile, e2.options(true, nil))); got != "{\n  \"teams\": [],\n  \"accounts\": []\n}" {
		t.Fatalf("empty answer %s", got)
	}
}

// Two imports at once, through two connections as two processes would
// have, make each team and account once.
func TestImportConcurrent(t *testing.T) {
	e := newImportEnv(t)
	var dbPath string
	if err := e.store.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&dbPath); err != nil {
		t.Fatal(err)
	}
	other, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	reps := make([]*ImportReport, 2)
	errs := make([]error, 2)
	for i, st := range []*Store{e.store, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reps[i], errs[i] = ImportCSV(context.Background(), st, []byte(freshFile), e.options(false, nil))
		}()
	}
	wg.Wait()
	for i := range errs {
		if errs[i] != nil || len(reps[i].Refused) != 0 {
			t.Fatalf("import %d: %v %+v", i, errs[i], reps[i])
		}
	}
	if answerJSON(t, reps[0]) != answerJSON(t, reps[1]) {
		t.Fatal("the two answers differ")
	}
	if n := rowCount(t, e.testEnv, "teams"); n != 2 {
		t.Fatalf("%d teams", n)
	}
	if n := rowCount(t, e.testEnv, "accounts"); n != 4 {
		t.Fatalf("%d accounts", n)
	}
	if reps[0].AccountsMade+reps[1].AccountsMade != 4 {
		t.Fatalf("made %d + %d accounts", reps[0].AccountsMade, reps[1].AccountsMade)
	}
}

// A file saved with a UTF-8 byte order mark, as some spreadsheets do, is
// read the same.
func TestImportByteOrderMark(t *testing.T) {
	e := newImportEnv(t)
	rep := e.run("\xEF\xBB\xBF" + importFile("c-1,Acme,,a@example.com,,,,admin"))
	if len(rep.Refused) != 0 || len(rep.Answer.Teams) != 1 {
		t.Fatalf("report %+v", rep)
	}
}

// A console address given with a trailing slash still gives a link with
// one slash before /password/reset.
func TestImportLinkWithTrailingSlash(t *testing.T) {
	e := newImportEnv(t)
	opt := e.options(false, e.sent)
	opt.PublicURL = testPublicURL + "/"
	e.runWith(importFile("c-1,Acme,,a@example.com,,,,admin"), opt)
	tok := setPasswordToken(t, e.sent.Sent(), "a@example.com")
	if strings.Contains(e.sent.Sent()[0].Text, "//password") {
		t.Fatalf("double slash: %q", e.sent.Sent()[0].Text)
	}
	b := e.browser("192.0.2.170")
	if rec := b.setNewPassword(b.openReset(tok), newPassword); rec.Code != http.StatusOK {
		t.Fatalf("set password: %d", rec.Code)
	}
}

// The email's "7 days" is inviteLife's.
func TestImportMailSaysInviteLife(t *testing.T) {
	if inviteLife != 7*24*time.Hour || inviteLifeText != "7 days" {
		t.Fatalf("inviteLife %v, text %q", inviteLife, inviteLifeText)
	}
}

// An import file is used once.
func TestImportFileUsedOnce(t *testing.T) {
	e := newImportEnv(t)
	f, err := ParseImport([]byte(importFile("c-1,Acme,,a@example.com,,,,admin")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(context.Background(), e.store, f, e.options(true, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := Import(context.Background(), e.store, f, e.options(true, nil)); err == nil {
		t.Fatal("a parsed file was imported twice")
	}
}

// soloAccount is an account that signed up on its own: the only member and
// admin of a team named after its email. It returns the account and team.
func (e *importEnv) soloAccount(email string) (int64, int64) {
	e.t.Helper()
	id := e.addAccount(email, "a long test password", false)
	m, err := e.store.MembershipOf(id)
	if err != nil || m.Role != RoleAdmin {
		e.t.Fatalf("own team %+v %v", m, err)
	}
	return id, m.TeamID
}

// A company with no team takes over the own team of the admin it lists,
// when that admin is the team's only member: the team is renamed, gets the
// file's short name and is recorded for the company. The others join it.
func TestImportAdoptsSoleAdminTeam(t *testing.T) {
	e := newImportEnv(t)
	id, team := e.soloAccount("owner@example.com")
	rep := e.run(importFile(
		"c-1,Acme Bakery,acme,new@example.com,,,,developer",
		"c-1,Acme Bakery,acme,owner@example.com,,,,admin",
	))
	if len(rep.Refused) != 0 || len(rep.Warnings) != 0 {
		t.Fatalf("refused %v warnings %v", rep.Refused, rep.Warnings)
	}
	if rep.TeamsAdopted != 1 || rep.TeamsMade != 0 || rep.AccountsMade != 1 || rep.MembersAdded != 0 {
		t.Fatalf("report %+v", rep)
	}
	tm := e.mustTeamOf("c-1")
	if tm.ID != team || tm.Name != "Acme Bakery" || tm.ShortName != "acme" {
		t.Fatalf("team %+v, want team %d renamed", tm, team)
	}
	if m, _ := e.store.MembershipOf(id); m.TeamID != team || m.Role != RoleAdmin {
		t.Fatalf("owner membership %+v", m)
	}
	if m, _ := e.store.MembershipOf(e.mustAccount("new@example.com").ID); m.TeamID != team || m.Role != RoleDeveloper {
		t.Fatalf("new membership %+v", m)
	}
	if n := rowCount(t, e.testEnv, "teams"); n != 1 {
		t.Fatalf("%d teams", n)
	}
	want := ImportTeam{CompanyID: "c-1", TeamID: strconv.FormatInt(team, 10), ShortName: "acme", Adopted: true}
	if len(rep.Answer.Teams) != 1 || rep.Answer.Teams[0] != want {
		t.Fatalf("answer %+v", rep.Answer.Teams)
	}
	if !strings.Contains(answerJSON(t, rep), `"adopted": true`) {
		t.Fatalf("answer %s", answerJSON(t, rep))
	}
	if n := len(e.auditRows("team_adopted")); n != 1 {
		t.Fatalf("%d team_adopted lines", n)
	}
	// Only the made account is mailed.
	if sent := e.sent.Sent(); len(sent) != 1 || sent[0].To != "new@example.com" {
		t.Fatalf("mails %+v", sent)
	}
}

// When the file's short name is another team's, the adopted team keeps its
// own, and the report says so.
func TestImportAdoptKeepsTakenShortName(t *testing.T) {
	e := newImportEnv(t)
	e.addAccount("acme@example.org", "a long test password", false) // team "acme"
	_, team := e.soloAccount("owner@example.com")                   // team "owner"
	rep := e.run(importFile("c-1,Acme Bakery,acme,owner@example.com,,,,admin"))
	if len(rep.Refused) != 0 || rep.TeamsAdopted != 1 {
		t.Fatalf("report %+v", rep)
	}
	want := "company c-1's team keeps short name owner: short name acme is already used by another team"
	if strings.Join(rep.Warnings, "\n") != want {
		t.Fatalf("warnings %v", rep.Warnings)
	}
	if tm := e.mustTeamOf("c-1"); tm.ID != team || tm.Name != "Acme Bakery" || tm.ShortName != "owner" {
		t.Fatalf("team %+v", tm)
	}
	if rep.Answer.Teams[0].ShortName != "owner" {
		t.Fatalf("answer %+v", rep.Answer)
	}
	// A second run changes nothing and refuses nothing.
	before := e.counts()
	again := e.run(importFile("c-1,Acme Bakery,acme,owner@example.com,,,,admin"))
	if len(again.Refused) != 0 || again.TeamsAdopted+again.TeamsMade != 0 || strings.Join(again.Warnings, "\n") != want {
		t.Fatalf("re-run %+v", again)
	}
	if after := e.counts(); !mapsEqual(before, after) {
		t.Fatalf("rows changed: %v -> %v", before, after)
	}
}

// A second run finds the adopted team through the company's record and
// changes nothing.
func TestImportAdoptRerunChangesNothing(t *testing.T) {
	e := newImportEnv(t)
	_, team := e.soloAccount("owner@example.com")
	file := importFile(
		"c-1,Acme Bakery,acme,owner@example.com,,,,admin",
		"c-1,Acme Bakery,acme,dev@example.com,,,,developer",
	)
	first := e.run(file)
	if len(first.Refused) != 0 || first.TeamsAdopted != 1 {
		t.Fatalf("first %+v", first)
	}
	before := e.counts()
	e.sent.Reset()
	e.clock.Advance(time.Hour)
	again := e.run(file)
	if len(again.Refused)+len(again.Warnings) != 0 ||
		again.TeamsAdopted+again.TeamsMade+again.AccountsMade+again.MembersAdded+again.MailSent != 0 {
		t.Fatalf("re-run %+v", again)
	}
	if after := e.counts(); !mapsEqual(before, after) || len(e.sent.Sent()) != 0 {
		t.Fatalf("rows changed: %v -> %v", before, after)
	}
	want := ImportTeam{CompanyID: "c-1", TeamID: strconv.FormatInt(team, 10), ShortName: "acme"}
	if len(again.Answer.Teams) != 1 || again.Answer.Teams[0] != want {
		t.Fatalf("answer %+v", again.Answer.Teams)
	}
	if tm := e.mustTeamOf("c-1"); tm.Name != "Acme Bakery" || tm.ShortName != "acme" {
		t.Fatalf("team %+v", tm)
	}
}

// A dry run says it would take the team over, and changes nothing.
func TestImportAdoptDryRun(t *testing.T) {
	e := newImportEnv(t)
	_, team := e.soloAccount("owner@example.com")
	before := e.counts()
	rep := e.runWith(importFile(
		"c-1,Acme Bakery,acme,owner@example.com,,,,admin",
		"c-1,Acme Bakery,acme,dev@example.com,,,,developer",
	), e.options(true, e.sent))
	if after := e.counts(); !mapsEqual(before, after) || len(e.sent.Sent()) != 0 {
		t.Fatalf("dry run changed: %v -> %v", before, after)
	}
	wantPlan := []string{
		`line 2: would take over the team of owner@example.com for company c-1, renamed "Acme Bakery", short name acme`,
		"line 3: would make account dev@example.com in company c-1's team, as developer",
	}
	if strings.Join(rep.Planned, "\n") != strings.Join(wantPlan, "\n") {
		t.Fatalf("planned:\n%s", strings.Join(rep.Planned, "\n"))
	}
	if len(rep.Refused) != 0 || rep.TeamsAdopted != 1 || rep.TeamsMade != 0 || rep.AccountsMade != 1 {
		t.Fatalf("report %+v", rep)
	}
	tm, err := e.store.Team(team)
	if err != nil || tm.Name != "owner@example.com" || tm.ShortName != "owner" {
		t.Fatalf("team %+v %v", tm, err)
	}
	// The answer lists the team it would take over, marked planned, with
	// the short name it would have.
	want := ImportTeam{CompanyID: "c-1", TeamID: strconv.FormatInt(team, 10), ShortName: "acme", Adopted: true, Planned: true}
	if len(rep.Answer.Teams) != 1 || rep.Answer.Teams[0] != want {
		t.Fatalf("answer %+v", rep.Answer.Teams)
	}
	if !strings.Contains(answerJSON(t, rep), `"planned": true`) {
		t.Fatalf("answer %s", answerJSON(t, rep))
	}
	// The real run then does what the dry run said.
	applied := e.run(importFile(
		"c-1,Acme Bakery,acme,owner@example.com,,,,admin",
		"c-1,Acme Bakery,acme,dev@example.com,,,,developer",
	))
	if got := applied.Answer.Teams; len(got) != 1 || got[0].TeamID != want.TeamID || got[0].ShortName != want.ShortName || !got[0].Adopted || got[0].Planned {
		t.Fatalf("real answer %+v", got)
	}
}

// A short name already issued to a sign-in client stays: apps use it. The
// team is still renamed and recorded for the company, in a dry run and a
// real run alike.
func TestImportAdoptKeepsIssuedShortName(t *testing.T) {
	for name, tc := range map[string]func(e *importEnv, id int64){
		"grant": func(e *importEnv, id int64) {
			e.addClient(oidcHatch)
			now := ts(e.clock.Now())
			if _, err := e.store.db.Exec(`INSERT INTO oauth_grants (id, client_id, account_id, scope, auth_time, created_at, last_used_at)
				VALUES ('g-1', 'hatch', ?, 'openid', ?, ?, ?)`, id, now, now, now); err != nil {
				t.Fatal(err)
			}
		},
		"access token": func(e *importEnv, id int64) {
			e.addClient(oidcHatch)
			now := ts(e.clock.Now())
			if _, err := e.store.db.Exec(`INSERT INTO oauth_grants (id, client_id, account_id, scope, auth_time, created_at, last_used_at)
				VALUES ('g-1', 'hatch', ?, 'openid', ?, ?, ?)`, id, now, now, now); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.db.Exec(`INSERT INTO oauth_access_tokens (token_hash, grant_id, account_id, scope, expires_at)
				VALUES ('t-1', 'g-1', ?, 'openid', ?)`, id, now); err != nil {
				t.Fatal(err)
			}
			// The grant alone would do; take it away to test the token.
			if _, err := e.store.db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.db.Exec(`DELETE FROM oauth_grants`); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newImportEnv(t)
			id, team := e.soloAccount("owner@example.com")
			tc(e, id)
			file := importFile("c-1,Acme Bakery,acme,owner@example.com,,,,admin")
			note := "company c-1's team keeps short name owner: apps already use it"
			dry := e.runWith(file, e.options(true, nil))
			if len(dry.Refused) != 0 || strings.Join(dry.Warnings, "\n") != note ||
				len(dry.Answer.Teams) != 1 || dry.Answer.Teams[0].ShortName != "owner" || !dry.Answer.Teams[0].Planned {
				t.Fatalf("dry run %+v", dry)
			}
			rep := e.run(file)
			if len(rep.Refused) != 0 || rep.TeamsAdopted != 1 || strings.Join(rep.Warnings, "\n") != note {
				t.Fatalf("report %+v", rep)
			}
			if tm := e.mustTeamOf("c-1"); tm.ID != team || tm.Name != "Acme Bakery" || tm.ShortName != "owner" {
				t.Fatalf("team %+v", tm)
			}
			if rep.Answer.Teams[0].ShortName != "owner" {
				t.Fatalf("answer %+v", rep.Answer)
			}
		})
	}
}

// A team that cannot be taken over is refused as before, with why.
func TestImportAdoptRefusals(t *testing.T) {
	refusal := func(why string) string {
		return "line 2: owner@example.com is already in another team, which cannot become company c-1's team because " + why +
			"; an account can be in only one team on this console, so remove them from that team first or leave this row out"
	}
	for name, tc := range map[string]struct {
		setup func(e *importEnv, id, team int64)
		why   string
	}{
		"another member": {func(e *importEnv, id, team int64) {
			other := e.addAccount("other@example.com", "a long test password", false)
			if _, err := e.store.db.Exec(`UPDATE memberships SET team_id = ?, role = 'contributor' WHERE account_id = ?`, team, other); err != nil {
				t.Fatal(err)
			}
		}, "that team has other members"},
		"not admin": {func(e *importEnv, id, team int64) {
			if _, err := e.store.db.Exec(`UPDATE memberships SET role = 'developer' WHERE account_id = ?`, id); err != nil {
				t.Fatal(err)
			}
		}, "they are not that team's admin"},
		"open invite": {func(e *importEnv, id, team int64) {
			now := e.clock.Now()
			if err := e.store.CreateTeamInvite(hashToken("an-invite"), "", id, team, RoleDeveloper, 0, now, now.Add(inviteLife)); err != nil {
				t.Fatal(err)
			}
		}, "that team has open invites"},
		"another company": {func(e *importEnv, id, team int64) {
			if _, err := e.store.db.Exec(`INSERT INTO company_teams (company_id, team_id, created_at) VALUES ('c-9', ?, ?)`, team, ts(e.clock.Now())); err != nil {
				t.Fatal(err)
			}
		}, "that team is already company c-9's team"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newImportEnv(t)
			id, team := e.soloAccount("owner@example.com")
			tc.setup(e, id, team)
			before := e.counts()
			rep := e.run(importFile("c-1,Acme Bakery,acme,owner@example.com,,,,admin"))
			if strings.Join(rep.Refused, "\n") != refusal(tc.why) {
				t.Fatalf("refused %v", rep.Refused)
			}
			if rep.TeamsAdopted+rep.TeamsMade != 0 || len(rep.Answer.Teams) != 0 {
				t.Fatalf("report %+v", rep)
			}
			if after := e.counts(); !mapsEqual(before, after) {
				t.Fatalf("rows changed: %v -> %v", before, after)
			}
			if tm, _ := e.store.Team(team); tm.Name != "owner@example.com" {
				t.Fatalf("team renamed: %+v", tm)
			}
		})
	}
}

// signedInToApp gives account id an app sign-in: a grant with an access
// token, a refresh token and an unused code, so its team's short name
// counts as issued.
func (e *importEnv) signedInToApp(id int64) {
	e.t.Helper()
	e.addClient(oidcHatch)
	now := e.clock.Now()
	later := ts(now.Add(time.Hour))
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO oauth_grants (id, client_id, account_id, scope, auth_time, created_at, last_used_at) VALUES ('g-1', 'hatch', ?, 'openid', ?, ?, ?)`,
			[]any{id, ts(now), ts(now), ts(now)}},
		{`INSERT INTO oauth_access_tokens (token_hash, grant_id, account_id, scope, expires_at) VALUES ('t-1', 'g-1', ?, 'openid', ?)`, []any{id, later}},
		{`INSERT INTO oauth_refresh_tokens (token_hash, grant_id, created_at) VALUES ('r-1', 'g-1', ?)`, []any{ts(now)}},
		{`INSERT INTO oauth_codes (code_hash, grant_id, redirect_uri, code_challenge, expires_at) VALUES ('c-1', 'g-1', 'https://app.example.com/cb', 'x', ?)`,
			[]any{later}},
	} {
		if _, err := e.store.db.Exec(q.sql, q.args...); err != nil {
			e.t.Fatal(err)
		}
	}
}

// oauthCounts are the rows of the sign-in tables, and how many grants are
// revoked.
func (e *importEnv) oauthCounts() map[string]int {
	e.t.Helper()
	out := map[string]int{}
	for _, tb := range []string{"oauth_grants", "oauth_access_tokens", "oauth_refresh_tokens", "oauth_codes"} {
		out[tb] = rowCount(e.t, e.testEnv, tb)
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM oauth_grants WHERE revoked_at IS NOT NULL`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	out["revoked"] = n
	return out
}

func (e *importEnv) renameOptions(dry bool) ImportOptions {
	opt := e.options(dry, nil)
	opt.RenameIssued = true
	return opt
}

// With RenameIssued, a team taken over in this run swaps an issued short
// name for the file's, and its members' app sign-ins end: their tokens go,
// their grants are revoked, so an unused code is refused. A dry run says
// so and changes nothing; a re-run changes nothing.
func TestImportRenameIssuedShortName(t *testing.T) {
	e := newImportEnv(t)
	id, team := e.soloAccount("owner@example.com")
	e.signedInToApp(id)
	file := importFile("c-1,Acme Bakery,acme,owner@example.com,,,,admin")

	// Without the option the issued name is kept.
	plain := e.runWith(file, e.options(true, nil))
	if strings.Join(plain.Warnings, "\n") != "company c-1's team keeps short name owner: apps already use it" ||
		plain.Answer.Teams[0].ShortName != "owner" {
		t.Fatalf("without the option %+v", plain)
	}

	before, beforeAuth := e.counts(), e.oauthCounts()
	dry := e.runWith(file, e.renameOptions(true))
	if after, afterAuth := e.counts(), e.oauthCounts(); !mapsEqual(before, after) || !mapsEqual(beforeAuth, afterAuth) {
		t.Fatalf("dry run changed: %v %v -> %v %v", before, beforeAuth, after, afterAuth)
	}
	wantPlan := "company c-1's team would replace short name owner with acme; sign-ins to apps would be ended so they pick up the new name"
	if len(dry.Refused)+len(dry.Warnings) != 0 || !slices.Contains(dry.Planned, wantPlan) ||
		len(dry.Answer.Teams) != 1 || dry.Answer.Teams[0].ShortName != "acme" || !dry.Answer.Teams[0].Planned {
		t.Fatalf("dry run %+v", dry)
	}
	if tm, err := e.store.Team(team); err != nil || tm.ShortName != "owner" {
		t.Fatalf("team after dry run %+v %v", tm, err)
	}

	rep := e.runWith(file, e.renameOptions(false))
	note := "company c-1's team: replaced short name owner with acme; sign-ins to apps were ended so they pick up the new name"
	if len(rep.Refused) != 0 || rep.TeamsAdopted != 1 || strings.Join(rep.Warnings, "\n") != note {
		t.Fatalf("report %+v", rep)
	}
	if tm := e.mustTeamOf("c-1"); tm.ID != team || tm.Name != "Acme Bakery" || tm.ShortName != "acme" {
		t.Fatalf("team %+v", tm)
	}
	if want := (ImportTeam{CompanyID: "c-1", TeamID: strconv.FormatInt(team, 10), ShortName: "acme", Adopted: true}); rep.Answer.Teams[0] != want {
		t.Fatalf("answer %+v", rep.Answer.Teams)
	}
	if !strings.Contains(answerJSON(t, rep), `"short_name": "acme"`) {
		t.Fatalf("answer %s", answerJSON(t, rep))
	}
	auth := e.oauthCounts()
	if auth["oauth_access_tokens"] != 0 || auth["oauth_refresh_tokens"] != 0 || auth["oauth_grants"] != 1 || auth["revoked"] != 1 {
		t.Fatalf("sign-ins %v", auth)
	}
	_, err := e.store.ExchangeCode("c-1", "hatch", "https://app.example.com/cb", func(string) bool { return true },
		issued{AccessHash: "t-2", RefreshHash: "r-2"}, nil, e.clock.Now())
	var d grantDenied
	if !errors.As(err, &d) || d.Reason != "revoked" {
		t.Fatalf("unused code: %v", err)
	}

	// A re-run, with or without the option, changes nothing.
	for _, opt := range []ImportOptions{e.renameOptions(false), e.options(false, nil)} {
		before, beforeAuth := e.counts(), e.oauthCounts()
		again := e.runWith(file, opt)
		if len(again.Refused)+len(again.Warnings) != 0 || again.TeamsAdopted+again.TeamsMade+again.AccountsMade+again.MembersAdded != 0 {
			t.Fatalf("re-run %+v", again)
		}
		if after, afterAuth := e.counts(), e.oauthCounts(); !mapsEqual(before, after) || !mapsEqual(beforeAuth, afterAuth) {
			t.Fatalf("re-run changed: %v %v -> %v %v", before, beforeAuth, after, afterAuth)
		}
		if again.Answer.Teams[0].ShortName != "acme" {
			t.Fatalf("re-run answer %+v", again.Answer)
		}
	}
}

// Without the option a real run keeps the issued name and the sign-ins;
// the team is then the company's, so a later run with the option leaves
// it alone too.
func TestImportRenameIssuedSkipsMappedTeam(t *testing.T) {
	e := newImportEnv(t)
	id, team := e.soloAccount("owner@example.com")
	e.signedInToApp(id)
	file := importFile("c-1,Acme Bakery,acme,owner@example.com,,,,admin")
	beforeAuth := e.oauthCounts()
	if rep := e.runWith(file, e.options(false, nil)); rep.TeamsAdopted != 1 || rep.Answer.Teams[0].ShortName != "owner" {
		t.Fatalf("report %+v", rep)
	}
	// The file's short name no longer matches the mapped team's, so the
	// run refuses it as it would without the option; nothing is renamed.
	rep := e.runWith(file, e.renameOptions(false))
	if rep.TeamsAdopted != 0 || slices.ContainsFunc(rep.Warnings, func(w string) bool { return strings.Contains(w, "replaced") }) {
		t.Fatalf("with the option %+v", rep)
	}
	if tm := e.mustTeamOf("c-1"); tm.ID != team || tm.ShortName != "owner" {
		t.Fatalf("team %+v", tm)
	}
	if afterAuth := e.oauthCounts(); !mapsEqual(beforeAuth, afterAuth) {
		t.Fatalf("sign-ins changed: %v -> %v", beforeAuth, afterAuth)
	}
}

// A short name another team holds is never taken, even with the option:
// the team keeps its issued one, and the sign-ins stay.
func TestImportRenameIssuedKeepsTakenName(t *testing.T) {
	e := newImportEnv(t)
	if _, other := e.soloAccount("acme@example.com"); other == 0 {
		t.Fatal("no other team")
	}
	id, team := e.soloAccount("owner@example.com")
	e.signedInToApp(id)
	file := importFile("c-1,Acme Bakery,acme,owner@example.com,,,,admin")
	note := "company c-1's team keeps short name owner: short name acme is already used by another team"
	beforeAuth := e.oauthCounts()
	dry := e.runWith(file, e.renameOptions(true))
	if strings.Join(dry.Warnings, "\n") != note || dry.Answer.Teams[0].ShortName != "owner" || len(dry.Planned) != 1 {
		t.Fatalf("dry run %+v", dry)
	}
	rep := e.runWith(file, e.renameOptions(false))
	if len(rep.Refused) != 0 || rep.TeamsAdopted != 1 || strings.Join(rep.Warnings, "\n") != note || rep.Answer.Teams[0].ShortName != "owner" {
		t.Fatalf("report %+v", rep)
	}
	if tm := e.mustTeamOf("c-1"); tm.ID != team || tm.ShortName != "owner" {
		t.Fatalf("team %+v", tm)
	}
	if afterAuth := e.oauthCounts(); !mapsEqual(beforeAuth, afterAuth) {
		t.Fatalf("sign-ins changed: %v -> %v", beforeAuth, afterAuth)
	}
}
