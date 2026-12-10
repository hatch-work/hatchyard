package console

// The workspace's API keys and Workspace changes: the two rail sections
// of the Overview under App health, and the changes again, longer, on
// Activity. Keys come from the reads the page already made; changes come
// from the console's own audit log, in plain words.

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// wsChanges is how many changes the Overview's rail lists; Activity lists
// wsChangesAll.
const (
	wsChanges    = 6
	wsChangesAll = 50
	// wsKeys is how many API keys the rail lists; Manage has the rest.
	wsKeys = 5
)

// keyTile is one API key in the rail.
type keyTile struct {
	Name, MemberName string
	Member           Avatar
	HasMember        bool
	Calls            int
	// LastCall is "Last call 3 minutes ago" or "No calls yet".
	LastCall string
}

// changeRow is one Workspace change. AppID is "" for a change that is
// about no single app; AppState and AppWord are the app's current shown
// state and its word, "" when the app is not known.
type changeRow struct {
	MemberName        string
	Member            Avatar
	AppID, What, When string
	AppState, AppWord string
	AppHref           string
	at                time.Time
}

// changeActions are the audit rows that are Workspace changes.
var changeActions = []string{"app_created", "app_request_queued", "template_install_started", "template_install_remove", "app_forgotten",
	"app_restarted", "app_stopped", "app_started"}

// keyTiles is the workspace's API keys, the most called first, then the
// most recently used, then by name. u is the page's cached read, so this
// reads nothing more from the workspace.
func (s *Server) keyTiles(teamID int64, in *Install, keys []gateway.Key, u mcpUsage, now time.Time) []keyTile {
	makers := s.keyMembers(teamID, in)
	var out []keyTile
	last := map[string]time.Time{}
	for _, k := range keys {
		if !aiKey(k) || (!k.ExpiresAt.IsZero() && !k.ExpiresAt.After(now)) {
			continue
		}
		t := keyTile{Name: shorten(k.Name), MemberName: "Not known", Calls: u.PerKey[k.Name], LastCall: "No calls yet"}
		if !k.LastUsedAt.IsZero() {
			t.LastCall = "Last call " + agoText(now, k.LastUsedAt)
		}
		if m, ok := makers[k.Name]; ok {
			t.MemberName = personName(m.Email)
			t.Member, t.HasMember = avatarOf(m.AccountID, m.Email, m.AvatarStyle, m.AvatarColour, m.AvatarPhoto), true
		}
		last[t.Name] = k.LastUsedAt
		out = append(out, t)
	}
	slices.SortStableFunc(out, func(a, b keyTile) int {
		if a.Calls != b.Calls {
			return b.Calls - a.Calls
		}
		if c := last[b.Name].Compare(last[a.Name]); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out
}

// workspaceChanges is what the team's members did to this workspace's
// apps, newest first: at most limit rows, from the console's audit log,
// since each member joined. A contributor sees only their own, as "You".
func (s *Server) workspaceChanges(r *http.Request, in *Install, apps []gateway.App, limit int) []changeRow {
	st := stateOf(r)
	if st.member == nil {
		return nil
	}
	readOnly := st.member.Role == RoleContributor
	members, err := s.store.TeamMembers(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	emails, joined, avatars := map[int64]string{}, map[int64]time.Time{}, map[int64]Avatar{}
	var ids []int64
	for _, m := range members {
		if readOnly && m.AccountID != st.account.ID {
			continue
		}
		emails[m.AccountID], joined[m.AccountID] = m.Email, m.CreatedAt
		avatars[m.AccountID] = avatarOf(m.AccountID, m.Email, m.AvatarStyle, m.AvatarColour, m.AvatarPhoto)
		ids = append(ids, m.AccountID)
	}
	if in.InstallID == "" {
		return nil
	}
	rows, err := s.store.AuditOfStack(ids, changeActions, in.InstallID, 200)
	if err != nil {
		panic(err)
	}
	byID := map[string]gateway.App{}
	for _, a := range apps {
		byID[a.ID] = a
	}
	// One add or removal is several rows (the app is made, then queued;
	// removed, then cleared): it is listed once, by its first row. An app a
	// template install in this window made or removed is listed only as
	// that install.
	created, removed, inTemplate := map[string]bool{}, map[string]bool{}, map[string]bool{}
	tis := map[string]*templateInstall{}
	for _, a := range rows {
		f := detailFields(a.Detail)
		switch {
		case a.Action == "app_created":
			created[f["app"]] = true
		case a.Action == "app_request_queued" && f["_verb"] == "remove":
			removed[f["app"]] = true
		case a.Action == "template_install_started" || a.Action == "template_install_remove":
			for _, id := range strings.Split(f["apps"], ",") {
				if id != "" {
					inTemplate[id] = true
				}
			}
			if _, seen := tis[f["install"]]; seen {
				continue
			}
			tis[f["install"]] = nil
			if ti, err := s.store.TemplateInstall(st.member.TeamID, in.InstallID, f["install"]); err == nil {
				tis[f["install"]] = &ti
				if ti.AppID != "" {
					inTemplate[ti.AppID] = true
				}
			}
		}
	}
	now := s.now()
	var out []changeRow
	for _, a := range rows {
		if len(out) >= limit {
			break
		}
		if a.At.Before(joined[a.AccountID]) {
			continue // before they were in this team
		}
		f := detailFields(a.Detail)
		if f["stack"] != in.InstallID {
			continue
		}
		id, name, verb := f["app"], "", ""
		if (a.Action == "app_created" || a.Action == "app_request_queued") && inTemplate[id] {
			continue
		}
		switch a.Action {
		case "app_created":
			verb = "added"
		case "app_request_queued":
			switch f["_verb"] {
			case "add":
				if created[id] {
					continue
				}
				verb = "added"
			case "remove":
				verb = "removed"
			case "upgrade":
				verb = "changed"
			}
		case "app_forgotten":
			if removed[id] {
				continue
			}
			verb = "removed"
		case "app_restarted":
			verb = "restarted"
		case "app_stopped":
			verb = "stopped"
		case "app_started":
			verb = "started"
		case "template_install_started", "template_install_remove":
			verb = "added"
			if a.Action == "template_install_remove" {
				verb = "removed"
			}
			name = "a setup"
			if t := s.tmpls[f["template"]]; t != nil && t.Title != "" {
				name = t.Title
			}
			if ti := tis[f["install"]]; ti != nil {
				name, id = ti.Name, ti.AppID
			}
		}
		if verb == "" {
			continue
		}
		app, known := byID[id]
		if known {
			name = app.Name
		} else if name == "" && id != "" {
			if sa, err := s.store.StackApp(st.member.TeamID, in.InstallID, id); err == nil {
				name = sa.AppName
			}
		}
		if name == "" {
			name = "an app"
		}
		who := personName(emails[a.AccountID])
		if readOnly {
			who = "You"
		}
		row := changeRow{MemberName: who, Member: avatars[a.AccountID], What: who + " " + verb + " " + shorten(name), When: agoText(now, a.At), at: a.At}
		if known && verb != "removed" {
			row.AppID, row.AppState, row.AppWord = id, shownState(app.State), stateLabel(app.State)
			if isInstallID(id) {
				row.AppHref = "/installs/" + in.ID + "/apps/" + id
			}
		}
		out = append(out, row)
	}
	return out
}

// detailFields reads an audit detail made of "key value" pairs, such as
// "stack <id> app <id> add"; "_verb" is the word after the app's id.
func detailFields(detail string) map[string]string {
	f := strings.Fields(detail)
	out := map[string]string{}
	for i := 0; i+1 < len(f); i += 2 {
		out[f[i]] = f[i+1]
	}
	if len(f) > 4 {
		out["_verb"] = f[4]
	}
	return out
}
