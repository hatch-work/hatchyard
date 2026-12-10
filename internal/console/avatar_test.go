package console

import (
	"bytes"
	"database/sql"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// avatarRow is the account's stored avatar, read straight from the table.
func avatarRow(t *testing.T, db *sql.DB, id int64) string {
	t.Helper()
	var style, colour string
	if err := db.QueryRow(`SELECT avatar_style, avatar_colour FROM accounts WHERE id = ?`, id).Scan(&style, &colour); err != nil {
		t.Fatal(err)
	}
	return style + " " + colour
}

// A person picks a style and a colour from the fixed lists. Anything else
// is refused on the server, and the account is left as it was.
func TestAvatarChoiceOnlyFromTheLists(t *testing.T) {
	e := newEnv(t, "")
	id := e.addAccount("pat.lee@example.test", "a long test password", false)
	b := e.browser("192.0.2.170")
	b.mustSignIn("pat.lee@example.test", "a long test password")
	if got := avatarRow(t, e.store.db, id); got != "initials neutral" {
		t.Fatalf("a new account's avatar: %q", got)
	}
	post := func(style, colour string) *http.Response {
		rec := b.do("POST", "/account/avatar", url.Values{"csrf": {b.csrf("/account")}, "style": {style}, "colour": {colour}})
		return rec.Result()
	}
	if res := post("rings", "plum"); res.StatusCode != http.StatusOK {
		t.Fatalf("a good choice: %d", res.StatusCode)
	}
	if !strings.Contains(b.last.Body.String(), "Your avatar is saved.") || !strings.Contains(b.last.Body.String(), `class="av av-plum"`) {
		t.Error("the saved page does not show the new avatar")
	}
	if got := avatarRow(t, e.store.db, id); got != "rings plum" {
		t.Fatalf("stored %q", got)
	}
	for _, bad := range [][2]string{
		{"hearts", "plum"}, {"rings", "red"}, {"rings", "#dc3c3d"}, {"", "plum"}, {"rings", ""},
		{"Rings", "plum"}, {"rings", "Plum"}, {`"><script>alert(1)</script>`, "plum"}, {"rings", "plum style=x"},
		{"rings", strings.Repeat("a", 10000)},
	} {
		res := post(bad[0], bad[1])
		if res.StatusCode != http.StatusBadRequest || !strings.Contains(b.last.Body.String(), "Nothing was changed.") {
			t.Errorf("style %.20q colour %.20q: %d", bad[0], bad[1], res.StatusCode)
		}
		if strings.Contains(b.last.Body.String(), "<script>alert") {
			t.Error("the refusal echoes the input")
		}
		if got := avatarRow(t, e.store.db, id); got != "rings plum" {
			t.Fatalf("a refused choice changed the account to %q", got)
		}
	}
}

// The form needs the page's token like every other form.
func TestAvatarNeedsCSRF(t *testing.T) {
	e := newEnv(t, "")
	id := e.addAccount("pat@example.test", "a long test password", false)
	b := e.browser("192.0.2.171")
	b.mustSignIn("pat@example.test", "a long test password")
	for _, form := range []url.Values{
		{"style": {"dots"}, "colour": {"teal"}},
		{"csrf": {"not-the-token"}, "style": {"dots"}, "colour": {"teal"}},
	} {
		if rec := b.do("POST", "/account/avatar", form); rec.Code != http.StatusForbidden {
			t.Errorf("without the token: %d", rec.Code)
		}
	}
	if got := avatarRow(t, e.store.db, id); got != "initials neutral" {
		t.Fatalf("a refused post changed the avatar to %q", got)
	}
	anon := e.browser("192.0.2.172")
	if rec := anon.do("POST", "/account/avatar", url.Values{"style": {"dots"}, "colour": {"teal"}}); rec.Code != http.StatusForbidden && rec.Code != http.StatusSeeOther {
		t.Errorf("signed out: %d", rec.Code)
	}
}

func relLum(hex string) float64 {
	v, err := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32)
	if err != nil || len(hex) != 7 {
		panic("not #rrggbb: " + hex)
	}
	ch := func(c uint64) float64 {
		s := float64(c) / 255
		if s <= 0.04045 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*ch(v>>16&0xff) + 0.7152*ch(v>>8&0xff) + 0.0722*ch(v&0xff)
}

func contrast(a, b string) float64 {
	la, lb := relLum(a), relLum(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// rgbDistance is the plain distance between two colours in RGB.
func rgbDistance(a, b string) float64 {
	pa, _ := strconv.ParseUint(a[1:], 16, 32)
	pb, _ := strconv.ParseUint(b[1:], 16, 32)
	var sum float64
	for _, sh := range []uint{16, 8, 0} {
		d := float64(pa>>sh&0xff) - float64(pb>>sh&0xff)
		sum += d * d
	}
	return math.Sqrt(sum)
}

// Every palette colour carries its initials at WCAG AA (4.5:1) in the light
// and the dark theme, keeps clear of the status colours, and app.css holds
// exactly the values avatar.go lists.
func TestAvatarPaletteContrast(t *testing.T) {
	status := []string{"#0aac23", "#fbb315", "#f18a59", "#dc3c3d"}
	if len(avatarPalette) < 6 || len(avatarPalette) > 10 {
		t.Fatalf("%d colours", len(avatarPalette))
	}
	css := string(newEnv(t, "").srv.css)
	_, block, ok := strings.Cut(css, "/* ---------- avatars")
	if !ok {
		t.Fatal("app.css has no avatar section")
	}
	light, dark, ok := strings.Cut(block, "@media (prefers-color-scheme: dark) {")
	if !ok {
		t.Fatal("the avatar section has no dark theme")
	}
	dark, _, _ = strings.Cut(dark, "\n}")
	seen := map[string]bool{}
	for _, c := range avatarPalette {
		if seen[c.Name] {
			t.Errorf("%s twice", c.Name)
		}
		seen[c.Name] = true
		for theme, tone := range map[string]avatarTone{"light": c.Light, "dark": c.Dark} {
			if r := contrast(tone.BG, tone.FG); r < 4.5 {
				t.Errorf("%s in the %s theme: %.2f:1", c.Name, theme, r)
			}
			for _, s := range status {
				if d := rgbDistance(tone.BG, s); d < 80 {
					t.Errorf("%s in the %s theme is close to the status colour %s (%.0f)", c.Name, theme, s, d)
				}
			}
		}
		rule := func(tn avatarTone) string {
			return ".av-" + c.Name + " { --av-bg: " + tn.BG + "; --av-fg: " + tn.FG + "; }"
		}
		if !strings.Contains(light, rule(c.Light)) {
			t.Errorf("app.css lacks the light rule %q", rule(c.Light))
		}
		if !strings.Contains(dark, rule(c.Dark)) {
			t.Errorf("app.css lacks the dark rule %q", rule(c.Dark))
		}
	}
	if !validAvatarColour(defaultAvatarColour) || !validAvatarStyle(defaultAvatarStyle) {
		t.Fatal("the default is not in the lists")
	}
}

// The avatar is inline SVG with no style attribute and no script, hidden
// from screen readers (the name is always next to it), with its initials
// escaped and its colour only ever a palette class.
func TestAvatarSVG(t *testing.T) {
	e := newEnv(t, "")
	draw := func(av Avatar) string {
		var buf bytes.Buffer
		if err := e.srv.pages["account"].ExecuteTemplate(&buf, "avatar", av); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	shapes := map[string]bool{}
	for _, st := range avatarStyles {
		for _, c := range avatarPalette {
			out := draw(Avatar{Style: st.Name, Colour: c.Name, Initials: `<b>&"x`})
			if !strings.HasPrefix(out, `<svg class="av av-`+c.Name+`" viewBox="0 0 32 32"`) || !strings.Contains(out, `aria-hidden="true"`) ||
				strings.Contains(out, "style") || strings.Contains(strings.ToLower(out), "script") || strings.Contains(out, "<b>") {
				t.Errorf("%s %s: %s", st.Name, c.Name, out)
			}
			if st.Name == "initials" && !strings.Contains(out, "&lt;b&gt;&amp;&#34;x") {
				t.Errorf("initials not escaped: %s", out)
			}
			if st.Name != "initials" && strings.Contains(out, "<text") {
				t.Errorf("%s draws text", st.Name)
			}
		}
		shapes[draw(Avatar{Style: st.Name, Colour: "slate", Initials: "PL"})] = true
	}
	if len(shapes) != len(avatarStyles) {
		t.Errorf("%d different drawings for %d styles", len(shapes), len(avatarStyles))
	}
	// A stored value the console does not know is drawn as the default.
	if av := avatarOf(7, "pat.lee@example.test", "hearts", "red", ""); av != (Avatar{Style: "initials", Colour: "neutral", Initials: "PL"}) {
		t.Errorf("unknown stored values: %+v", av)
	}
}

// The migration adds the avatar to a database made at the schema before
// it, with its rows in place: every existing account gets the default and
// keeps everything else.
func TestAvatarMigrationKeepsRowsAndGivesTheDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	// The avatar migration is the 16th: build the database as it was before.
	const prev = 15
	for _, m := range migrations[:prev] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE schema_version SET version = ?`, prev); err != nil {
		t.Fatal(err)
	}
	now := ts(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	for _, q := range []string{
		`INSERT INTO accounts (id, email, password_hash, admin, created_at) VALUES (3, 'old.admin@example.test', 'h3', 1, ?), (7, 'old-dev@example.test', 'h7', 0, ?)`,
		`INSERT INTO teams (id, name, created_at) VALUES (3, 'Old team', ?)`,
		`INSERT INTO memberships (team_id, account_id, role, created_at) VALUES (3, 3, 'admin', ?), (3, 7, 'developer', ?)`,
	} {
		if _, err := db.Exec(q, now, now); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var version int
	if err := st.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("schema version %d %v", version, err)
	}
	for id, email := range map[int64]string{3: "old.admin@example.test", 7: "old-dev@example.test"} {
		a, err := st.AccountByID(id)
		if err != nil || a.Email != email || a.PasswordHash != "h"+strconv.FormatInt(id, 10) || a.AvatarStyle != defaultAvatarStyle || a.AvatarColour != defaultAvatarColour {
			t.Errorf("account %d after the migration: %+v %v", id, a, err)
		}
	}
	members, err := st.TeamMembers(3)
	if err != nil || len(members) != 2 {
		t.Fatalf("members %+v %v", members, err)
	}
	for _, m := range members {
		if m.AvatarStyle != defaultAvatarStyle || m.AvatarColour != defaultAvatarColour {
			t.Errorf("member %s: %q %q", m.Email, m.AvatarStyle, m.AvatarColour)
		}
	}
	// Opening it again runs nothing twice.
	st.Close()
	st2, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()
}

// A person's chosen avatar appears in their profile menu, in the team list
// and next to what they did in Recent activity.
func TestAvatarAppearsEverywhere(t *testing.T) {
	f := newAppTeam(t)
	tok := f.dev.csrf("/account")
	if rec := f.dev.do("POST", "/account/avatar", url.Values{"csrf": {tok}, "style": {"stripes"}, "colour": {"teal"}}); rec.Code != http.StatusOK {
		t.Fatalf("save: %d", rec.Code)
	}
	tealStripes := `<svg class="av av-teal" viewBox="0 0 32 32" width="32" height="32" aria-hidden="true" focusable="false"><rect class="av-bg" width="32" height="32"/><path class="av-line"`

	// On a page other than the account page (which has its own previews),
	// the menu's summary and its who-is-this row both draw it.
	menu := f.dev.do("GET", "/credentials", nil).Body.String()
	if !strings.Contains(menu, `<summary>`+tealStripes) || !strings.Contains(menu, `<div class="menu-who">`+tealStripes) {
		t.Error("the profile menu does not show the chosen avatar")
	}
	team := f.admin.do("GET", "/team", nil).Body.String()
	if !strings.Contains(team, `<span class="person">`+tealStripes) {
		t.Error("the team list does not show the developer's avatar")
	}
	if !strings.Contains(team, `<span class="person"><svg class="av av-neutral"`) {
		t.Error("the team list does not show the default avatar for the others")
	}
	// The developer does something the team's activity lists.
	if code, msg := installApp(f.dev, f.devIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}}); code != http.StatusSeeOther {
		t.Fatalf("developer installs an app: %d %s", code, msg)
	}
	home := f.admin.do("GET", "/workspaces", nil).Body.String()
	if !strings.Contains(home, `<li>`+tealStripes) {
		t.Error("recent activity does not show the developer's avatar")
	}
	for _, page := range []string{menu, team, home} {
		if strings.Contains(page, ` style="`) {
			t.Error("a page has a style attribute")
		}
	}
}
