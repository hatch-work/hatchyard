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
// One exception: an account that signed up on its own has a team of its
// own, named after its email. When a company with no team yet lists that
// account as admin, and the account is its team's only member and admin,
// with no open invites, and the team is no other company's, the company
// takes over (adopts) that team instead of making one: the team is renamed
// to the company's name, given the file's short name when it is free and
// the team's own was never issued to a sign-in client (shortNameIssued),
// and recorded for the company like a made team. A re-run then finds it
// there. With RenameIssued, a team taken over in this run gets the file's
// short name even when its own was issued, as long as no other team holds
// the file's; its members' app sign-ins are then ended (their grants
// revoked, with every token and code), so apps get the new name at the
// next sign-in.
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
	// RenameIssued lets a team taken over in this run swap a short name
	// that was issued to a sign-in client for the file's, when no other
	// team holds the file's, ending its members' app sign-ins
	// (shortnames.go names this exception).
	RenameIssued bool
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

// ImportTeam is a company's team. Adopted is set when this import took
// over an existing team for the company instead of making one; Planned,
// only in a dry run, when it would (ShortName is then the one it would
// have).
type ImportTeam struct {
	CompanyID string `json:"company_id"`
	TeamID    string `json:"team_id"`
	ShortName string `json:"short_name"`
	Adopted   bool   `json:"adopted,omitempty"`
	Planned   bool   `json:"planned,omitempty"`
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
	// TeamsAdopted are the existing teams taken over for companies.
	TeamsAdopted int
	MailSent     int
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
	// adoptBlock is why memberTeam cannot be taken over for a company
	// ("" when it can), memberShort is its short name, and memberIssued
	// says that short name was issued to a sign-in client; all are set
	// only when the account is in a team.
	adoptBlock, memberShort string
	memberIssued            bool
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
	// shortTakenBy is the team that already holds shortName, for a
	// company with no team yet; 0 when it is free.
	shortTakenBy int64
	// shortKept says the team keeps its own short name, since the file's
	// is another team's.
	shortKept string
	// adopt is the row whose account's own team the company takes over,
	// when it has no team yet, and adoptShort the short name the team
	// would have; adopted is set once that is saved.
	adopt      *importRow
	adoptShort string
	adopted    bool
	// replacedShort is the issued short name a taken-over team gives up
	// for the file's (RenameIssued), or "" when it keeps or never had one.
	replacedShort string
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
	if err := st.lookupImport(companies, rows, opt.Now()); err != nil {
		return nil, err
	}
	settleImport(companies, opt.RenameIssued)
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
func (s *Store) lookupImport(companies []*importCompany, rows []*importRow, now time.Time) error {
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
				kept, err := keptShortName(s.db, c, c.teamID, c.teamShort)
				if err != nil {
					return err
				}
				if kept == "" {
					c.refused = shortNameMismatch(c.shortName, c.teamShort)
				}
				c.shortKept = kept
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
		// A taken short name refuses the company unless it takes over a
		// team (settleImport decides).
		err = s.db.QueryRow(`SELECT id FROM teams WHERE short_name = ?`, c.shortName).Scan(&c.shortTakenBy)
		if err == nil {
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
		block    string
		short    string
		issued   bool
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
				if p.team != 0 {
					if p.block, err = adoptBlock(s.db, p.team, p.role, p.disabled, now); err != nil {
						return err
					}
					if err := s.db.QueryRow(`SELECT COALESCE(short_name, '') FROM teams WHERE id = ?`, p.team).Scan(&p.short); err != nil {
						return err
					}
					if p.issued, err = shortNameIssued(s.db, p.team); err != nil {
						return err
					}
				}
			}
			seen[r.email] = p
		}
		r.acctID, r.acctDisabled, r.memberTeam, r.memberRole = p.id, p.disabled, p.team, p.role
		r.adoptBlock, r.memberShort, r.memberIssued = p.block, p.short, p.issued
	}
	return nil
}

// rowQuerier is a *sql.DB or a *sql.Tx.
type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// adoptBlock is why team teamID, whose member has role and disabled,
// cannot be taken over for a company, or "" when it can: the member must
// be its only member and its admin, turned on, the team must have no open
// invites, and no company may have it already.
func adoptBlock(q rowQuerier, teamID int64, role Role, disabled bool, now time.Time) (string, error) {
	var members, invites int
	if err := q.QueryRow(`SELECT count(*) FROM memberships WHERE team_id = ?`, teamID).Scan(&members); err != nil {
		return "", err
	}
	if err := q.QueryRow(`SELECT count(*) FROM invites WHERE team_id = ? AND used_at IS NULL AND withdrawn_at IS NULL AND expires_at > ?`,
		teamID, ts(now)).Scan(&invites); err != nil {
		return "", err
	}
	var company string
	err := q.QueryRow(`SELECT company_id FROM company_teams WHERE team_id = ?`, teamID).Scan(&company)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	switch {
	case company != "":
		return "that team is already company " + company + "'s team", nil
	case members > 1:
		return "that team has other members", nil
	case role != RoleAdmin:
		return "they are not that team's admin", nil
	case disabled:
		return "their account is turned off", nil
	case invites > 0:
		return "that team has open invites", nil
	}
	return "", nil
}

// shortNameIssued reports whether team teamID's short name was issued to a
// sign-in client: whether any member of the team has a grant (a sign-in at
// a client, which carries team_short_name) or an access token. Codes and
// refresh tokens belong to a grant, so the grant stands for them too.
// Short names are permanent once issued (shortnames.go), so a taken-over
// team keeps such a one.
func shortNameIssued(q rowQuerier, teamID int64) (bool, error) {
	var issued bool
	err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM memberships m WHERE m.team_id = ? AND (
		EXISTS (SELECT 1 FROM oauth_grants g WHERE g.account_id = m.account_id) OR
		EXISTS (SELECT 1 FROM oauth_access_tokens t WHERE t.account_id = m.account_id)))`, teamID).Scan(&issued)
	return issued, err
}

// keptShortName is the note for company c, whose team teamID keeps its
// short name short since the file's short name is another team's, or ""
// when the file's short name is free (the company is then refused).
func keptShortName(q rowQuerier, c *importCompany, teamID int64, short string) (string, error) {
	var holder int64
	err := q.QueryRow(`SELECT id FROM teams WHERE short_name = ?`, c.shortName).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && holder == teamID) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return shortNameKept(c.id, c.shortName, short), nil
}

// settleImport refuses the people who would be in two teams, and the new
// teams that would have no admin or a taken short name, until nothing
// changes. A company with no team takes over the team of the first of its
// admins whose own team can be taken over (adoptBlock). With
// renameIssued, a taken-over team may give up an issued short name for the
// file's when no other team holds it.
func settleImport(companies []*importCompany, renameIssued bool) {
	for {
		claimed := map[string]*importRow{} // email -> the row that takes it
		for _, c := range companies {
			c.adopt = nil
			for _, r := range c.rows {
				r.personRefused = ""
				if r.refused != "" || c.refused != "" {
					continue
				}
				switch {
				case r.memberTeam != 0 && c.teamID == 0 && r.role == RoleAdmin:
					switch {
					case r.adoptBlock != "":
						r.personRefused = cannotAdopt(r.email, c.id, r.adoptBlock)
					case c.adopt != nil:
						r.personRefused = inAnotherTeam(r.email)
					default:
						if first, ok := claimed[r.email]; ok {
							r.personRefused = alsoListed(r.email, first)
							continue
						}
						claimed[r.email] = r
						c.adopt = r
					}
				case r.memberTeam != 0 && (c.teamID == 0 || r.memberTeam != c.teamID):
					r.personRefused = inAnotherTeam(r.email)
				case r.memberTeam != 0:
					// Already a member of this company's team.
				default:
					if first, ok := claimed[r.email]; ok {
						r.personRefused = alsoListed(r.email, first)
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
			if c.adopt != nil {
				// The adopted team keeps its own short name when the
				// file's is another team's.
				c.shortKept, c.adoptShort, c.replacedShort = "", c.adopt.memberShort, ""
				switch {
				case c.shortName == "" || c.shortName == c.adopt.memberShort:
				case c.adopt.memberIssued && !renameIssued:
					c.shortKept = shortNameInUse(c.id, c.adopt.memberShort)
				case c.shortTakenBy != 0:
					c.shortKept = shortNameKept(c.id, c.shortName, c.adopt.memberShort)
				default:
					c.adoptShort = c.shortName
					if c.adopt.memberIssued && c.adopt.memberShort != "" {
						c.replacedShort = c.adopt.memberShort
					}
				}
				continue
			}
			if c.shortTakenBy != 0 {
				c.refused = shortNameTaken(c.shortName)
				changed = true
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
		switch {
		case c.adopt != nil:
			short := c.adoptShort
			rep.Planned = append(rep.Planned, fmt.Sprintf("line %d: would take over the team of %s for company %s, renamed %q, short name %s",
				c.adopt.line, c.adopt.email, c.id, c.name, short))
			rep.TeamsAdopted++
		case c.teamID == 0:
			short := "made from its name"
			if c.shortName != "" {
				short = c.shortName
			}
			rep.Planned = append(rep.Planned, fmt.Sprintf("would make team %q for company %s, short name %s", c.name, c.id, short))
			rep.TeamsMade++
		}
		if c.shortKept != "" {
			rep.Warnings = append(rep.Warnings, c.shortKept)
		}
		if c.adopt != nil && c.replacedShort != "" {
			rep.Planned = append(rep.Planned, fmt.Sprintf("company %s's team would replace short name %s with %s; sign-ins to apps would be ended so they pick up the new name",
				c.id, c.replacedShort, c.adoptShort))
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

func cannotAdopt(email, companyID, why string) string {
	return fmt.Sprintf("%s is already in another team, which cannot become company %s's team because %s; an account can be in only one team on this console, so remove them from that team first or leave this row out",
		email, companyID, why)
}

func alsoListed(email string, first *importRow) string {
	return fmt.Sprintf("%s is also listed for company %s on line %d; an account can be in only one team on this console, so list them under one company only",
		email, first.companyID, first.line)
}

// shortNameKept notes a team that keeps its short name, kept, since the
// file's, asked, is another team's.
func shortNameKept(companyID, asked, kept string) string {
	return fmt.Sprintf("company %s's team keeps short name %s: short name %s is already used by another team", companyID, kept, asked)
}

// shortNameReplaced notes a taken-over team whose issued short name, old,
// was replaced with the file's, short (RenameIssued).
func shortNameReplaced(companyID, old, short string) string {
	return fmt.Sprintf("company %s's team: replaced short name %s with %s; sign-ins to apps were ended so they pick up the new name", companyID, old, short)
}

// shortNameInUse notes a taken-over team that keeps its short name, kept,
// since apps already got it at sign-in.
func shortNameInUse(companyID, kept string) string {
	return fmt.Sprintf("company %s's team keeps short name %s: apps already use it", companyID, kept)
}

// importAnswer is the answer: the teams and accounts of the rows that are
// matched, from the database ids read or made. A dry run gives only the
// ones that already exist, and the teams it would take over, marked
// planned.
func importAnswer(companies []*importCompany) ImportAnswer {
	ans := ImportAnswer{Teams: []ImportTeam{}, Accounts: []ImportAccount{}}
	subs := map[string]string{}
	for _, c := range companies {
		ok := c.okRows()
		if len(ok) == 0 {
			continue
		}
		switch {
		case c.teamID != 0:
			ans.Teams = append(ans.Teams, ImportTeam{CompanyID: c.id, TeamID: strconv.FormatInt(c.teamID, 10), ShortName: c.teamShort, Adopted: c.adopted})
		case c.adopt != nil:
			// A dry run: the team exists, and would be taken over.
			ans.Teams = append(ans.Teams, ImportTeam{CompanyID: c.id, TeamID: strconv.FormatInt(c.adopt.memberTeam, 10), ShortName: c.adoptShort,
				Adopted: true, Planned: true})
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
		if c.shortKept != "" {
			rep.Warnings = append(rep.Warnings, c.shortKept)
		}
		if res.teamAdopted && c.replacedShort != "" {
			rep.Warnings = append(rep.Warnings, shortNameReplaced(c.id, c.replacedShort, c.teamShort))
		}
		rep.Warnings = append(rep.Warnings, res.warnings...)
		created = append(created, res.created...)
		if res.teamMade {
			rep.TeamsMade++
		}
		if res.teamAdopted {
			rep.TeamsAdopted++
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
	teamMade    bool
	teamAdopted bool
	created     []importedAccount
	added       int
	warnings    []string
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
		c.shortKept = ""
		if c.shortName != "" && c.shortName != short {
			kept, err := keptShortName(tx, c, teamID, short)
			if err != nil {
				return res, err
			}
			if kept == "" {
				return res, &companyRefusal{shortNameMismatch(c.shortName, short)}
			}
			c.shortKept = kept
		}
	case errors.Is(err, sql.ErrNoRows) && c.adopt != nil:
		if teamID, teamName, short, err = adoptTeam(tx, c, opt.RenameIssued, now); err != nil {
			return res, err
		}
		res.teamAdopted = true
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
			// Imported contributors have no end date: they stay until an
			// admin removes them.
			join := &teamJoin{TeamID: teamID, Role: r.role}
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
				if _, err := tx.Exec(`INSERT INTO memberships (team_id, account_id, role, created_at) VALUES (?, ?, ?, ?)`,
					teamID, a.ID, string(r.role), ts(now)); err != nil {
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
	c.teamID, c.teamName, c.teamShort, c.adopted = teamID, teamName, short, res.teamAdopted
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

// adoptTeam takes over, inside tx, the own team of company c's adopt row's
// account for c: it checks again that the team can be taken over, renames
// it to the company's name, gives it the file's short name when that is
// free and its own was never issued to a sign-in client (otherwise
// c.shortKept says it keeps its own), and records it as
// the company's team. With renameIssued, an issued short name is replaced
// too when the file's is free: every member's app grants are then revoked
// with their tokens and codes (revokeAccountGrants), and c.replacedShort
// is the name given up. It returns the team's id, name and short name.
func adoptTeam(tx *sql.Tx, c *importCompany, renameIssued bool, now time.Time) (int64, string, string, error) {
	r := c.adopt
	changed := &companyRefusal{fmt.Sprintf("the team of %s, which company %s was to take over, changed during the import; run the import again", r.email, c.id)}
	a, err := scanAccount(tx.QueryRow(`SELECT `+accountColumns+` FROM accounts WHERE email = ?`, r.email))
	if errors.Is(err, ErrNotFound) {
		return 0, "", "", changed
	}
	if err != nil {
		return 0, "", "", err
	}
	var teamID int64
	var role string
	err = tx.QueryRow(`SELECT team_id, role FROM memberships WHERE account_id = ?`, a.ID).Scan(&teamID, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", "", changed
	}
	if err != nil {
		return 0, "", "", err
	}
	block, err := adoptBlock(tx, teamID, Role(role), a.Disabled, now)
	if err != nil {
		return 0, "", "", err
	}
	if block != "" {
		return 0, "", "", &companyRefusal{cannotAdopt(r.email, c.id, block)}
	}
	var short string
	if err := tx.QueryRow(`SELECT COALESCE(short_name, '') FROM teams WHERE id = ?`, teamID).Scan(&short); err != nil {
		return 0, "", "", err
	}
	if _, err := tx.Exec(`UPDATE teams SET name = ? WHERE id = ?`, c.name, teamID); err != nil {
		return 0, "", "", err
	}
	issued, err := shortNameIssued(tx, teamID)
	if err != nil {
		return 0, "", "", err
	}
	c.shortKept, c.replacedShort = "", ""
	switch {
	case c.shortName != "" && c.shortName != short && short != "" && issued && !renameIssued:
		c.shortKept = shortNameInUse(c.id, short)
	case c.shortName != "" && c.shortName != short:
		kept, err := keptShortName(tx, c, teamID, short)
		if err != nil {
			return 0, "", "", err
		}
		if kept != "" {
			c.shortKept = kept
		} else {
			if _, err := tx.Exec(`UPDATE teams SET short_name = ? WHERE id = ?`, c.shortName, teamID); err != nil {
				return 0, "", "", err
			}
			if issued && short != "" {
				if err := endTeamSignIns(tx, teamID, "short name "+short+" replaced with "+c.shortName+" by the import", now); err != nil {
					return 0, "", "", err
				}
				c.replacedShort = short
			}
			short = c.shortName
		}
	case short == "":
		if err := assignShortName(tx, teamID, c.name); err != nil {
			return 0, "", "", err
		}
		if err := tx.QueryRow(`SELECT short_name FROM teams WHERE id = ?`, teamID).Scan(&short); err != nil {
			return 0, "", "", err
		}
	}
	if _, err := tx.Exec(`INSERT INTO company_teams (company_id, team_id, created_at) VALUES (?, ?, ?)`, c.id, teamID, ts(now)); err != nil {
		return 0, "", "", err
	}
	if err := auditTo(tx, a.ID, "team_adopted", "company "+c.id+" took over team "+short, now); err != nil {
		return 0, "", "", err
	}
	return teamID, c.name, short, nil
}

// endTeamSignIns revokes, inside tx, the app grants of every member of
// team teamID with their tokens, the way any change that ends an account's
// access does (revokeAccountGrants), and audits why. A revoked grant's
// unused codes are refused too (ExchangeCode).
func endTeamSignIns(tx *sql.Tx, teamID int64, why string, now time.Time) error {
	rows, err := tx.Query(`SELECT account_id FROM memberships WHERE team_id = ? ORDER BY account_id`, teamID)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := revokeAccountGrants(tx, id, now); err != nil {
			return err
		}
		if err := auditTo(tx, id, "oauth_grants_revoked", why, now); err != nil {
			return err
		}
	}
	return nil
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
