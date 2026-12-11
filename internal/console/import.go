package console

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/mail"
)

// Importing companies and people (hatchyard console import). Another app,
// such as Hatch, writes a CSV of (company, person) rows; each company
// becomes a team (company_teams maps its id to the team, so a re-run finds
// it again) and each person an account and a membership in that team. The
// answer gives each company's team id and short name, and each person's
// sub, for the app to link its own records.
//
// The whole file is checked first, with no side effects. Then each company
// is saved in its own transaction, which takes the write lock before it
// reads anything, so two imports at once cannot make a team or an account
// twice. A refused company does not undo the others.
//
// The console keeps every account in exactly one team (the unique index
// memberships_one_team), so a person already in another team, or listed
// for two companies, is refused for all but one of them.
//
// New accounts get a password nobody knows (the hash of random bytes that
// are thrown away) and, after the commit, a set-your-password email: a
// password reset link (reset.go) that works for inviteLife.

const (
	// MaxImportBytes and MaxImportRows bound an import file.
	MaxImportBytes = 10 << 20
	MaxImportRows  = 20000
	// maxCompanyID bounds a company id.
	maxCompanyID = 200

	setPasswordSubject = "Set your Hatchyard password"
)

// ImportHeader is the header line an import file must start with, exactly.
const ImportHeader = "company_id,company_name,short_name,email,name,hatch_role,delegate,proposed_role"

// importHeader is ImportHeader's fields.
var importHeader = strings.Split(ImportHeader, ",")

// inviteLifeText is inviteLife in words, for the set-your-password email.
var inviteLifeText = strconv.Itoa(int(inviteLife/(24*time.Hour))) + " days"

// setPasswordMailText is the set-your-password email's body.
func setPasswordMailText(link string) string {
	return "A Hatchyard account was made for you. Open this link within " + inviteLifeText + " to choose your password: " + link +
		". If the link has expired, use \"Forgot your password?\" on the Hatchyard sign-in page to get a new one."
}

// ImportFileError is a problem with the import file as a whole. Nothing
// was changed.
type ImportFileError struct{ msg string }

func (e *ImportFileError) Error() string { return e.msg }

func fileErr(format string, a ...any) error { return &ImportFileError{msg: fmt.Sprintf(format, a...)} }

// ImportOptions are how an import runs.
type ImportOptions struct {
	// DryRun checks everything and changes nothing.
	DryRun bool
	// Mail sends the set-your-password emails; nil sends none.
	Mail mail.Sender
	// PublicURL is the console's address, for the link. Needed with Mail.
	PublicURL string
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// params hash the unusable passwords; zero is passwordParams (tests
	// use cheap ones).
	params argonParams
}

// ImportAnswer is the import's JSON answer. Both lists are sorted, the
// teams by company_id and the accounts by email, and never null.
type ImportAnswer struct {
	Teams    []ImportTeam    `json:"teams"`
	Accounts []ImportAccount `json:"accounts"`
}

// ImportTeam is a company's team.
type ImportTeam struct {
	CompanyID string `json:"company_id"`
	TeamID    string `json:"team_id"`
	ShortName string `json:"short_name"`
}

// ImportAccount is a person's account: sub is the ID token's subject.
type ImportAccount struct {
	Email string `json:"email"`
	Sub   string `json:"sub"`
}

// ImportReport is what an import did, or with DryRun would do.
type ImportReport struct {
	Answer ImportAnswer
	// Refused are the refused rows, "line N: reason", by line.
	Refused []string
	// Warnings are kept differences, such as a member whose role stays.
	Warnings []string
	// Planned (dry run only) are the teams, accounts and memberships an
	// import would make.
	Planned []string
	// MailFailures are the emails that could not be sent, with why.
	MailFailures []string

	Rows, RowsRefused                     int
	TeamsMade, AccountsMade, MembersAdded int
	MailSent                              int
}

// importRow is one row of the file.
type importRow struct {
	line                                   int
	companyID, companyName, shortName, raw string
	email, name                            string
	role                                   Role
	refused                                string // a reason: the row is refused
	personRefused                          string // refused by a team conflict (recomputed)

	// Read from the database while checking.
	acctID       int64 // 0: no account
	acctDisabled bool
	memberTeam   int64 // 0: in no team
	memberRole   Role
}

func (r *importRow) ok() bool { return r.refused == "" && r.personRefused == "" }

// importCompany is one company of the file.
type importCompany struct {
	id, name, shortName string
	rows                []*importRow
	refused             string
	// The company's team, when it already has one.
	teamID    int64
	teamShort string
	teamName  string
}

func (c *importCompany) okRows() []*importRow {
	var out []*importRow
	if c.refused != "" {
		return nil
	}
	for _, r := range c.rows {
		if r.ok() {
			out = append(out, r)
		}
	}
	return out
}

// ImportCSV checks data, an import file, and unless opt.DryRun applies
// it and mails the accounts it made. An *ImportFileError means nothing
// was changed. Refused rows are in the report, not the error.
func ImportCSV(ctx context.Context, st *Store, data []byte, opt ImportOptions) (*ImportReport, error) {
	f, err := ParseImport(data)
	if err != nil {
		return nil, err
	}
	return Import(ctx, st, f, opt)
}

// ImportFile is an import file that has been read and checked on its own,
// before any database is opened. It is used once, by Import.
type ImportFile struct {
	rows []*importRow
	used bool
}

// ParseImport reads and checks data, an import file: its size, encoding,
// header, row count and each row's fields. A problem with the file as a
// whole is an *ImportFileError.
func ParseImport(data []byte) (*ImportFile, error) {
	rows, err := readImportRows(data)
	if err != nil {
		return nil, err
	}
	return &ImportFile{rows: rows}, nil
}

// Import checks f against the database and, unless opt.DryRun, applies it
// and mails the accounts it made. Refused rows are in the report, not the
// error.
func Import(ctx context.Context, st *Store, f *ImportFile, opt ImportOptions) (*ImportReport, error) {
	if f.used {
		return nil, errors.New("an import file can be imported only once; parse it again")
	}
	f.used = true
	rows := f.rows
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.params == (argonParams{}) {
		opt.params = passwordParams
	}
	if opt.Mail != nil && !opt.DryRun {
		if err := CheckPublicURL(opt.PublicURL); err != nil {
			return nil, fileErr("the set-your-password emails need the console's address: %v", err)
		}
		// The console stores its address without a trailing slash.
		opt.PublicURL = strings.TrimRight(opt.PublicURL, "/")
	}
	companies := checkImportRows(rows)
	if err := st.lookupImport(companies, rows); err != nil {
		return nil, err
	}
	settleImport(companies)
	rep := &ImportReport{Rows: len(rows)}
	if opt.DryRun {
		planImport(companies, rep)
	} else {
		created := st.applyImport(ctx, companies, opt, rep)
		st.mailImported(ctx, created, opt, rep)
	}
	byID := map[string]*importCompany{}
	for _, c := range companies {
		byID[c.id] = c
	}
	for _, r := range rows {
		reason := r.refused
		if c := byID[r.companyID]; reason == "" && c != nil && c.refused != "" {
			reason = c.refused
		}
		if reason == "" {
			reason = r.personRefused
		}
		if reason != "" {
			rep.Refused = append(rep.Refused, fmt.Sprintf("line %d: %s", r.line, reason))
		}
	}
	rep.RowsRefused = len(rep.Refused)
	rep.Answer = importAnswer(companies)
	return rep, nil
}

// readImportRows parses the file: its size, encoding, header and row
// count. A problem here is an *ImportFileError.
func readImportRows(data []byte) ([]*importRow, error) {
	if len(data) > MaxImportBytes {
		return nil, fileErr("the file is larger than 10 MB; split it into smaller files")
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}) // a UTF-8 byte order mark
	if !utf8.Valid(data) {
		return nil, fileErr("the file is not UTF-8 text; save it as UTF-8 and try again")
	}
	cr := csv.NewReader(bytes.NewReader(data))
	cr.FieldsPerRecord = len(importHeader)
	head, err := cr.Read()
	if errors.Is(err, io.EOF) {
		return nil, fileErr("the file is empty; its first line must be the header %s", ImportHeader)
	}
	if err != nil || !slices.Equal(head, importHeader) {
		return nil, fileErr("the file's first line must be exactly %s", ImportHeader)
	}
	var rows []*importRow
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		// A parse error comes before FieldPos: a row that fails in its
		// first field has no field positions, and FieldPos would panic.
		if err != nil && !errors.Is(err, csv.ErrFieldCount) {
			var pe *csv.ParseError
			if errors.As(err, &pe) {
				return nil, fileErr("the file is not valid CSV: line %d: %v; fix the quotes on that line", pe.StartLine, pe.Err)
			}
			return nil, fileErr("the file is not valid CSV: %v", err)
		}
		line, _ := cr.FieldPos(0)
		if len(rows) == MaxImportRows {
			return nil, fileErr("the file has more than %d rows; split it into smaller files", MaxImportRows)
		}
		r := &importRow{line: line}
		if err != nil {
			r.refused = fmt.Sprintf("it has %d fields, and every row needs %d; check its commas and quotes", len(rec), len(importHeader))
		} else {
			r.companyID = strings.TrimSpace(rec[0])
			r.companyName = strings.Join(strings.Fields(rec[1]), " ")
			r.shortName = strings.TrimSpace(rec[2])
			r.raw = rec[3]
			r.email = normalizeEmail(rec[3])
			r.name = rec[4]
			r.role = Role(strings.TrimSpace(rec[7]))
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// checkImportRows checks each row on its own and each company's rows
// together, and groups the rows by company, sorted by company id.
func checkImportRows(rows []*importRow) []*importCompany {
	firstLine := map[[2]string]int{}
	for _, r := range rows {
		if r.refused != "" {
			continue
		}
		name, nameOK := cleanPersonName(r.name)
		switch {
		case r.companyID == "":
			r.refused = "company_id is empty; fill it in"
		case utf8.RuneCountInString(r.companyID) > maxCompanyID:
			r.refused = fmt.Sprintf("company_id is longer than %d characters; shorten it", maxCompanyID)
		case hasHiddenChar(r.companyID):
			r.refused = "company_id holds a hidden or control character; remove it"
		case r.companyName == "":
			r.refused = "company_name is empty; fill it in"
		case teamNameProblem(r.companyName) != "":
			if utf8.RuneCountInString(r.companyName) > maxTeamName {
				r.refused = fmt.Sprintf("company_name is longer than %d characters; shorten it", maxTeamName)
			} else {
				r.refused = "company_name holds a hidden or control character; remove it"
			}
		case strings.TrimSpace(r.raw) == "":
			r.refused = "email is empty; fill it in"
		case !validEmail(r.email):
			r.refused = fmt.Sprintf("email %q is not a valid email address; correct it", r.raw)
		case !nameOK:
			r.refused = fmt.Sprintf("name is longer than %d characters or holds a hidden or control character; correct it or leave it empty", maxName)
		case r.role == "":
			r.refused = "proposed_role is empty; give admin, developer or contributor"
		case !r.role.Valid():
			r.refused = fmt.Sprintf("proposed_role %q must be admin, developer or contributor", string(r.role))
		}
		if r.refused != "" {
			continue
		}
		r.name = name
		key := [2]string{r.companyID, r.email}
		if first, ok := firstLine[key]; ok {
			r.refused = fmt.Sprintf("%s is already listed for company %s on line %d; remove the repeated row", r.email, r.companyID, first)
			continue
		}
		firstLine[key] = r.line
	}

	byID := map[string]*importCompany{}
	for _, r := range rows {
		if r.companyID == "" {
			continue
		}
		c := byID[r.companyID]
		if c == nil {
			c = &importCompany{id: r.companyID, name: r.companyName, shortName: r.shortName}
			byID[r.companyID] = c
		}
		if r.companyName != c.name || r.shortName != c.shortName {
			c.refused = fmt.Sprintf("the rows of company %s give different company names or short names; every row of a company must give the same ones", c.id)
		}
		c.rows = append(c.rows, r)
	}
	var out []*importCompany
	for _, c := range byID {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *importCompany) int { return strings.Compare(a.id, b.id) })
	return out
}

// lookupImport reads, without changing anything, each company's team and
// each person's account and membership, and checks the short names.
func (s *Store) lookupImport(companies []*importCompany, rows []*importRow) error {
	wanted := map[string]string{} // short name -> company that asked first
	for _, c := range companies {
		err := s.db.QueryRow(`SELECT t.id, t.name, COALESCE(t.short_name, '') FROM company_teams ct JOIN teams t ON t.id = ct.team_id
			WHERE ct.company_id = ?`, c.id).Scan(&c.teamID, &c.teamName, &c.teamShort)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if c.refused != "" {
			continue
		}
		if c.teamID != 0 {
			if c.shortName != "" && c.shortName != c.teamShort {
				c.refused = shortNameMismatch(c.shortName, c.teamShort)
			}
			continue
		}
		if c.shortName == "" {
			continue
		}
		if !validShortName(c.shortName) {
			c.refused = fmt.Sprintf("short name %q is not allowed: use 3 to 40 lower-case letters, digits and single dashes, with no dash at either end", c.shortName)
			continue
		}
		var taken int
		err = s.db.QueryRow(`SELECT 1 FROM teams WHERE short_name = ?`, c.shortName).Scan(&taken)
		if err == nil {
			c.refused = shortNameTaken(c.shortName)
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if other, ok := wanted[c.shortName]; ok {
			c.refused = fmt.Sprintf("short name %s is also asked for by company %s; give each company its own short name", c.shortName, other)
			continue
		}
		wanted[c.shortName] = c.id
	}
	type person struct {
		id       int64
		disabled bool
		team     int64
		role     Role
	}
	seen := map[string]*person{}
	for _, r := range rows {
		if r.refused != "" {
			continue
		}
		p := seen[r.email]
		if p == nil {
			p = &person{}
			a, err := s.AccountByEmail(r.email)
			switch {
			case errors.Is(err, ErrNotFound):
			case err != nil:
				return err
			default:
				p.id, p.disabled = a.ID, a.Disabled
				var role string
				err := s.db.QueryRow(`SELECT team_id, role FROM memberships WHERE account_id = ?`, a.ID).Scan(&p.team, &role)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				p.role = Role(role)
			}
			seen[r.email] = p
		}
		r.acctID, r.acctDisabled, r.memberTeam, r.memberRole = p.id, p.disabled, p.team, p.role
	}
	return nil
}

// settleImport refuses the people who would be in two teams, and the new
// teams that would have no admin, until nothing changes.
func settleImport(companies []*importCompany) {
	for {
		claimed := map[string]*importRow{} // email -> the row that takes it
		for _, c := range companies {
			for _, r := range c.rows {
				r.personRefused = ""
				if r.refused != "" || c.refused != "" {
					continue
				}
				switch {
				case r.memberTeam != 0 && (c.teamID == 0 || r.memberTeam != c.teamID):
					r.personRefused = inAnotherTeam(r.email)
				case r.memberTeam != 0:
					// Already a member of this company's team.
				default:
					if first, ok := claimed[r.email]; ok {
						r.personRefused = fmt.Sprintf("%s is also listed for company %s on line %d; an account can be in only one team on this console, so list them under one company only",
							r.email, first.companyID, first.line)
						continue
					}
					claimed[r.email] = r
				}
			}
		}
		changed := false
		for _, c := range companies {
			if c.refused != "" || c.teamID != 0 {
				continue
			}
			ok := c.okRows()
			if len(ok) == 0 {
				continue
			}
			if !slices.ContainsFunc(ok, func(r *importRow) bool { return r.role == RoleAdmin && !r.acctDisabled }) {
				c.refused = noAdmin(c.id)
				changed = true
			}
		}
		if !changed {
			return
		}
	}
}

// planImport fills a dry run's report: what would be made.
func planImport(companies []*importCompany, rep *ImportReport) {
	for _, c := range companies {
		ok := c.okRows()
		if len(ok) == 0 {
			continue
		}
		if c.teamID == 0 {
			short := "made from its name"
			if c.shortName != "" {
				short = c.shortName
			}
			rep.Planned = append(rep.Planned, fmt.Sprintf("would make team %q for company %s, short name %s", c.name, c.id, short))
			rep.TeamsMade++
		}
		for _, r := range ok {
			switch {
			case r.acctID == 0:
				rep.Planned = append(rep.Planned, fmt.Sprintf("line %d: would make account %s in company %s's team, as %s", r.line, r.email, c.id, r.role))
				rep.AccountsMade++
			case r.memberTeam == 0:
				rep.Planned = append(rep.Planned, fmt.Sprintf("line %d: would add %s to company %s's team, as %s", r.line, r.email, c.id, r.role))
				rep.MembersAdded++
			case r.memberRole != r.role:
				rep.Warnings = append(rep.Warnings, roleKeptWarning(r, c.id))
			}
		}
	}
}

func roleKeptWarning(r *importRow, companyID string) string {
	return fmt.Sprintf("line %d: %s stays %s in company %s's team; the file asks for %s, which the import does not change",
		r.line, r.email, r.memberRole, companyID, r.role)
}

// The refusals made in more than one place.

func shortNameMismatch(asked, existing string) string {
	return fmt.Sprintf("short name %s does not match the team's existing short name %s; give %s or leave short_name empty", asked, existing, existing)
}

func shortNameTaken(name string) string {
	return fmt.Sprintf("short name %s is already used by another team; choose another, or leave short_name empty to have one made", name)
}

func noAdmin(companyID string) string {
	return fmt.Sprintf("company %s has no one with proposed_role admin who can be added; a new team needs an admin, so give at least one of its people proposed_role admin", companyID)
}

func inAnotherTeam(email string) string {
	return fmt.Sprintf("%s is already in another team; an account can be in only one team on this console, so remove them from that team first or leave this row out", email)
}

// importAnswer is the answer: the teams and accounts of the rows that are
// matched, from the database ids read or made. A dry run gives only the
// ones that already exist.
func importAnswer(companies []*importCompany) ImportAnswer {
	ans := ImportAnswer{Teams: []ImportTeam{}, Accounts: []ImportAccount{}}
	subs := map[string]string{}
	for _, c := range companies {
		ok := c.okRows()
		if len(ok) == 0 {
			continue
		}
		if c.teamID != 0 {
			ans.Teams = append(ans.Teams, ImportTeam{CompanyID: c.id, TeamID: strconv.FormatInt(c.teamID, 10), ShortName: c.teamShort})
		}
		for _, r := range ok {
			if r.acctID != 0 {
				subs[r.email] = subjectOf(r.acctID)
			}
		}
	}
	for email, sub := range subs {
		ans.Accounts = append(ans.Accounts, ImportAccount{Email: email, Sub: sub})
	}
	slices.SortFunc(ans.Accounts, func(a, b ImportAccount) int { return strings.Compare(a.Email, b.Email) })
	return ans
}

// importedAccount is an account the import made, to be mailed.
type importedAccount struct {
	id    int64
	email string
}

// unusablePassword is the hash of 32 random bytes that are never shown or
// kept: a well-formed password hash that no password matches.
func unusablePassword(ctx context.Context, p argonParams) (string, error) {
	secret, err := randomToken()
	if err != nil {
		return "", err
	}
	return hashPasswordWith(ctx, p, secret)
}

// beginWrite begins a transaction whose first statement writes, so it
// takes the database's write lock before it reads anything, as BEGIN
// IMMEDIATE would: a second import waits for the first, then reads what
// it saved.
func (s *Store) beginWrite() (*sql.Tx, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE schema_version SET version = version`); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// applyImport saves each company in its own transaction and returns the
// accounts it made. A company that cannot be saved is refused, row by row.
func (s *Store) applyImport(ctx context.Context, companies []*importCompany, opt ImportOptions, rep *ImportReport) []importedAccount {
	var created []importedAccount
	for _, c := range companies {
		ok := c.okRows()
		if len(ok) == 0 {
			continue
		}
		// Hash outside the transaction: it is slow, and the transaction
		// holds the write lock.
		hashes := map[string]string{}
		for _, r := range ok {
			if r.acctID != 0 {
				continue
			}
			h, err := unusablePassword(ctx, opt.params)
			if err != nil {
				c.refused = fmt.Sprintf("company %s could not be saved: %v; run the import again", c.id, err)
				break
			}
			hashes[r.email] = h
		}
		if c.refused != "" {
			continue
		}
		res, err := s.applyCompany(ctx, c, ok, hashes, opt)
		if err != nil {
			var refusal *companyRefusal
			if errors.As(err, &refusal) {
				c.refused = refusal.reason
			} else {
				c.refused = fmt.Sprintf("company %s could not be saved: %v; run the import again", c.id, err)
			}
			continue
		}
		rep.Warnings = append(rep.Warnings, res.warnings...)
		created = append(created, res.created...)
		if res.teamMade {
			rep.TeamsMade++
		}
		rep.AccountsMade += len(res.created)
		rep.MembersAdded += res.added
	}
	slices.SortFunc(created, func(a, b importedAccount) int { return strings.Compare(a.email, b.email) })
	return created
}

// companyRefusal is a company refused while it was being saved.
type companyRefusal struct{ reason string }

func (e *companyRefusal) Error() string { return e.reason }

type companyResult struct {
	teamMade bool
	created  []importedAccount
	added    int
	warnings []string
}

// applyCompany saves one company: its team, and its rows' accounts and
// memberships, in one transaction. It reads everything again inside the
// transaction, since another import may have saved some of it since the
// check. Rows found to conflict now are refused one by one; a new team
// that would end with no admin refuses the whole company.
func (s *Store) applyCompany(ctx context.Context, c *importCompany, ok []*importRow, hashes map[string]string, opt ImportOptions) (companyResult, error) {
	var res companyResult
	now := opt.Now()
	tx, err := s.beginWrite()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	var teamID int64
	var teamName, short string
	err = tx.QueryRow(`SELECT t.id, t.name, COALESCE(t.short_name, '') FROM company_teams ct JOIN teams t ON t.id = ct.team_id
		WHERE ct.company_id = ?`, c.id).Scan(&teamID, &teamName, &short)
	switch {
	case err == nil:
		if c.shortName != "" && c.shortName != short {
			return res, &companyRefusal{shortNameMismatch(c.shortName, short)}
		}
	case errors.Is(err, sql.ErrNoRows):
		teamName = c.name
		r, err := tx.Exec(`INSERT INTO teams (name, created_at) VALUES (?, ?)`, c.name, ts(now))
		if err != nil {
			return res, err
		}
		if teamID, err = r.LastInsertId(); err != nil {
			return res, err
		}
		if c.shortName != "" {
			var taken int
			err := tx.QueryRow(`SELECT 1 FROM teams WHERE short_name = ?`, c.shortName).Scan(&taken)
			if err == nil {
				return res, &companyRefusal{shortNameTaken(c.shortName)}
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return res, err
			}
			if _, err := tx.Exec(`UPDATE teams SET short_name = ? WHERE id = ?`, c.shortName, teamID); err != nil {
				return res, err
			}
		} else if err := assignShortName(tx, teamID, c.name); err != nil {
			return res, err
		}
		if err := tx.QueryRow(`SELECT short_name FROM teams WHERE id = ?`, teamID).Scan(&short); err != nil {
			return res, err
		}
		if _, err := tx.Exec(`INSERT INTO company_teams (company_id, team_id, created_at) VALUES (?, ?, ?)`, c.id, teamID, ts(now)); err != nil {
			return res, err
		}
		if err := auditTo(tx, 0, "team_imported", "company "+c.id+" became team "+short, now); err != nil {
			return res, err
		}
		res.teamMade = true
	default:
		return res, err
	}

	type outcome struct {
		row          *importRow
		acctID       int64
		refused      string
		memberTeam   int64
		memberRole   Role
		acctDisabled bool
	}
	var outcomes []outcome
	for _, r := range ok {
		o := outcome{row: r}
		a, err := scanAccount(tx.QueryRow(`SELECT `+accountColumns+` FROM accounts WHERE email = ?`, r.email))
		switch {
		case errors.Is(err, ErrNotFound):
			hash := hashes[r.email]
			if hash == "" {
				// Removed since the check: hash it now.
				if hash, err = unusablePassword(ctx, opt.params); err != nil {
					return res, err
				}
			}
			join := &teamJoin{TeamID: teamID, Role: r.role}
			if r.role == RoleContributor {
				join.Expires = now.Add(maxContributorDays * 24 * time.Hour)
			}
			id, err := insertAccount(tx, r.email, hash, false, now, join, "")
			if err != nil {
				return res, err
			}
			if r.name != "" {
				if _, err := tx.Exec(`UPDATE accounts SET name = ? WHERE id = ?`, r.name, id); err != nil {
					return res, err
				}
			}
			if err := auditTo(tx, id, "account_imported", "joined team "+short+" as "+string(r.role), now); err != nil {
				return res, err
			}
			o.acctID, o.memberTeam, o.memberRole = id, teamID, r.role
			res.created = append(res.created, importedAccount{id: id, email: r.email})
		case err != nil:
			return res, err
		default:
			o.acctID, o.acctDisabled = a.ID, a.Disabled
			var role string
			err := tx.QueryRow(`SELECT team_id, role FROM memberships WHERE account_id = ?`, a.ID).Scan(&o.memberTeam, &role)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				var exp any
				if r.role == RoleContributor {
					exp = ts(now.Add(maxContributorDays * 24 * time.Hour))
				}
				if _, err := tx.Exec(`INSERT INTO memberships (team_id, account_id, role, expires_at, created_at) VALUES (?, ?, ?, ?, ?)`,
					teamID, a.ID, string(r.role), exp, ts(now)); err != nil {
					return res, err
				}
				if err := auditTo(tx, a.ID, "member_imported", "joined team "+short+" as "+string(r.role), now); err != nil {
					return res, err
				}
				o.memberTeam, o.memberRole = teamID, r.role
				res.added++
			case err != nil:
				return res, err
			case o.memberTeam != teamID:
				o.refused = inAnotherTeam(r.email)
			default:
				o.memberRole = Role(role)
			}
		}
		outcomes = append(outcomes, o)
	}
	if res.teamMade {
		if n, err := teamAdmins(tx, teamID); err != nil {
			return res, err
		} else if n == 0 {
			return res, &companyRefusal{noAdmin(c.id)}
		}
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	c.teamID, c.teamName, c.teamShort = teamID, teamName, short
	for _, o := range outcomes {
		r := o.row
		r.personRefused = o.refused
		r.acctID, r.acctDisabled, r.memberTeam, r.memberRole = o.acctID, o.acctDisabled, o.memberTeam, o.memberRole
		if o.refused == "" && r.memberRole != r.role {
			res.warnings = append(res.warnings, roleKeptWarning(r, c.id))
		}
	}
	return res, nil
}

// mailImported sends each account the import made a set-your-password
// link: a password reset link (reset.go) that lasts inviteLife. Neither
// the link nor its token is ever printed or logged.
func (s *Store) mailImported(ctx context.Context, created []importedAccount, opt ImportOptions, rep *ImportReport) {
	if opt.Mail == nil {
		return
	}
	for _, a := range created {
		failed := func(reason string) {
			rep.MailFailures = append(rep.MailFailures, fmt.Sprintf("the set-your-password email to %s was not sent: %s", a.email, reason))
			_ = s.Audit(a.id, "set_password_mail_failed", "", opt.Now())
		}
		tok, err := randomToken()
		if err != nil {
			failed("no random link could be made")
			continue
		}
		now := opt.Now()
		if err := s.PutPasswordReset(hashToken(tok), a.id, now, now.Add(inviteLife)); err != nil {
			failed("the link could not be saved: " + err.Error())
			continue
		}
		mctx, cancel := context.WithTimeout(ctx, mail.DefaultTimeout)
		err = opt.Mail.Send(mctx, mail.Message{To: a.email, Subject: setPasswordSubject,
			Text: setPasswordMailText(opt.PublicURL + resetPath + "/" + tok)})
		cancel()
		if err != nil {
			reason := strings.ReplaceAll(err.Error(), tok, "[link]")
			failed(reason + `; they can use "Forgot your password?" on the sign-in page`)
			continue
		}
		rep.MailSent++
		_ = s.Audit(a.id, "set_password_mail_sent", "", now)
	}
}
