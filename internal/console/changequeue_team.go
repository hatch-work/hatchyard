package console

// The Team page's Changes section (design: change queue, 5.3), for team
// admins: the team's time zone, whether changes go live at any time or in
// windows, its freezes, and on the member list who may approve. Saving
// either needs a recent sign-in (stepup.go); each save goes to every
// server of the team at once (changequeue_policy.go).

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// teamChangesPath is where the Changes section posts.
const teamChangesPath = "/team/changes"

// teamChangesView is the Changes section as drawn: the stored schedule,
// or what the admin sent when it comes back refused.
type teamChangesView struct {
	// Zone is the team's time zone, "" until chosen (the browser's own
	// fills the field then).
	Zone    string
	AnyTime bool
	// Windows and Freezes are the rows, one blank row last while there
	// is room for another.
	Windows []windowForm
	Freezes []freezeForm
	// StepUp and StepUpHref ask for a recent sign-in before saving.
	StepUp, StepUpHref string
	Weekdays           []weekdayChoice
	MaxWindows         int
	MaxFreezes         int
	// MaxZone and MaxReason are the zone's and a freeze reason's lengths.
	MaxZone, MaxReason int
}

// windowForm is one window's row; Days holds the ticked weekdays. Index
// numbers its fields from 0, N names it from 1.
type windowForm struct {
	Index, N   int
	Days       map[int]bool
	Start, End string
	New        bool
}

// freezeForm is one freeze's row.
type freezeForm struct {
	Index, N             int
	ID, From, To, Reason string
	New                  bool
}

// weekdayChoice is one day's box in a window's row.
type weekdayChoice struct {
	Day   int
	Short string
}

// teamChangesOf is the stored schedule as the section draws it.
func (s *Server) teamChangesOf(r *http.Request, teamID int64) (*teamChangesView, error) {
	tz, err := s.store.TeamTimeZone(teamID)
	if err != nil {
		return nil, err
	}
	sch, err := s.store.ChangeSchedule(teamID)
	if err != nil {
		return nil, err
	}
	v := &teamChangesView{Zone: tz, AnyTime: sch.AnyTime}
	for i, w := range sch.Windows {
		days := map[int]bool{}
		for _, d := range w.Days {
			days[int(d)] = true
		}
		v.Windows = append(v.Windows, windowForm{Index: i, Days: days, Start: w.Start, End: w.End})
	}
	for i, f := range sch.Freezes {
		v.Freezes = append(v.Freezes, freezeForm{Index: i, ID: f.ID, From: f.From, To: f.To, Reason: f.Reason})
	}
	s.finishTeamChanges(r, v)
	return v, nil
}

// finishTeamChanges adds the blank rows, the days and the step-up line.
func (s *Server) finishTeamChanges(r *http.Request, v *teamChangesView) {
	v.Weekdays = nil
	for _, d := range changeWeekdays {
		v.Weekdays = append(v.Weekdays, weekdayChoice{Day: d.Day, Short: d.Short})
	}
	v.MaxWindows, v.MaxFreezes = model.MaxChangeWindows, model.MaxChangeFreezes
	v.MaxZone, v.MaxReason = maxZoneLen, model.MaxChangeItem
	if len(v.Windows) < model.MaxChangeWindows {
		v.Windows = append(v.Windows, windowForm{Index: len(v.Windows), Days: map[int]bool{}, New: true})
	}
	if len(v.Freezes) < model.MaxChangeFreezes {
		v.Freezes = append(v.Freezes, freezeForm{Index: len(v.Freezes), New: true})
	}
	for i := range v.Windows {
		v.Windows[i].Index, v.Windows[i].N = i, i+1
	}
	for i := range v.Freezes {
		v.Freezes[i].Index, v.Freezes[i].N = i, i+1
	}
	if !s.recentlyConfirmed(r) {
		v.StepUp, v.StepUpHref = stepUpWords[stepUpChangeRules].Text, stepUpHrefFor("/team#h-team-changes", stepUpChangeRules)
	}
}

// formRows is how many rows of prefix the form says it sent, at most max.
func formRows(r *http.Request, name string, max int) int {
	n, err := strconv.Atoi(r.PostForm.Get(name))
	if err != nil || n < 0 {
		return 0
	}
	return min(n, max)
}

// parseTeamChanges reads the section's form: the schedule to keep, the
// rows to draw again, and a refusal in plain words.
func parseTeamChanges(r *http.Request) (string, changeSchedule, *teamChangesView, string) {
	f := r.PostForm
	v := &teamChangesView{Zone: strings.TrimSpace(f.Get("time_zone")), AnyTime: f.Get("go_live") != "windows"}
	sch := changeSchedule{AnyTime: v.AnyTime, Windows: []model.ChangeWindow{}, Freezes: []model.ChangeFreeze{}}
	var problem string
	note := func(msg string) {
		if problem == "" {
			problem = msg
		}
	}
	for i := range formRows(r, "windows", model.MaxChangeWindows+1) {
		p := "w" + strconv.Itoa(i) + "-"
		row := windowForm{Index: len(v.Windows), Days: map[int]bool{}, Start: f.Get(p + "start"), End: f.Get(p + "end")}
		var days []time.Weekday
		for _, raw := range f[p+"day"] {
			d, err := strconv.Atoi(raw)
			if err != nil || d < 0 || d > 6 || row.Days[d] {
				continue
			}
			row.Days[d] = true
			days = append(days, time.Weekday(d))
		}
		if f.Get(p+"remove") == "on" || (len(days) == 0 && row.Start == "" && row.End == "") {
			continue
		}
		slices.Sort(days)
		switch {
		case len(days) == 0:
			note("Tick the days of window " + strconv.Itoa(len(sch.Windows)+1) + ".")
		case !clockTime(row.Start) || !clockTime(row.End):
			note("Give window " + strconv.Itoa(len(sch.Windows)+1) + " a start and an end, such as 09:00 and 17:00.")
		}
		v.Windows = append(v.Windows, row)
		sch.Windows = append(sch.Windows, model.ChangeWindow{Days: days, Start: row.Start, End: row.End})
	}
	for i := range formRows(r, "freezes", model.MaxChangeFreezes+1) {
		p := "f" + strconv.Itoa(i) + "-"
		row := freezeForm{Index: len(v.Freezes), ID: f.Get(p + "id"), From: f.Get(p + "from"), To: f.Get(p + "to"), Reason: strings.TrimSpace(f.Get(p + "reason"))}
		if f.Get(p+"remove") == "on" || (row.From == "" && row.To == "" && row.Reason == "") {
			continue
		}
		if row.ID == "" {
			row.ID = newFreezeID()
		}
		n := strconv.Itoa(len(sch.Freezes) + 1)
		from, err1 := time.Parse(time.DateOnly, row.From)
		to, err2 := time.Parse(time.DateOnly, row.To)
		switch {
		case err1 != nil || err2 != nil:
			note("Give freeze " + n + " a first and a last day.")
		case to.Before(from):
			note("Freeze " + n + " ends before it starts.")
		case utf8.RuneCountInString(row.Reason) > model.MaxChangeItem:
			note("Keep the reason of freeze " + n + " to " + strconv.Itoa(model.MaxChangeItem) + " characters.")
		}
		v.Freezes = append(v.Freezes, row)
		sch.Freezes = append(sch.Freezes, model.ChangeFreeze{ID: row.ID, From: row.From, To: row.To, Reason: row.Reason})
	}
	switch {
	case len(sch.Windows) > model.MaxChangeWindows:
		note("A team may have at most " + strconv.Itoa(model.MaxChangeWindows) + " windows.")
	case len(sch.Freezes) > model.MaxChangeFreezes:
		note("A team may have at most " + strconv.Itoa(model.MaxChangeFreezes) + " freezes.")
	case !sch.AnyTime && len(sch.Windows) == 0:
		note(changeWindowsNoneText)
	case v.Zone == "" && (!sch.AnyTime || len(sch.Freezes) > 0):
		note("Choose your team's time zone first: windows and freezes follow it.")
	case v.Zone != "" && !knownZone(v.Zone):
		note(changeZoneText)
	}
	if problem == "" {
		// What a server would refuse is refused here, so the console
		// never keeps a policy its servers don't take.
		zone := v.Zone
		if zone == "" {
			zone = defaultChangeZone
		}
		if err := gateway.CheckChangePolicy(model.ChangePolicy{Version: 1, ContentHash: "check", TimeZone: zone, AnyTime: sch.AnyTime,
			Windows: sch.Windows, Freezes: sch.Freezes}); err != nil {
			note(sentence(err.Error()))
		}
	}
	return v.Zone, sch, v, problem
}

// clockTime reports whether v is a time of day like 09:00.
func clockTime(v string) bool {
	t, err := time.Parse("15:04", v)
	return err == nil && t.Format("15:04") == v
}

// maxZoneLen is the longest time zone name a team may set; the longest
// IANA name is far shorter.
const maxZoneLen = 64

// knownZone reports whether tz is an IANA time zone this console knows.
// "Local" is the console's own zone, never a team's.
func knownZone(tz string) bool {
	if tz == "Local" || len(tz) > maxZoneLen {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

// newFreezeID is a new freeze's id.
func newFreezeID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "f-" + hex.EncodeToString(b)
}

// teamChangesSubmit is POST /team/changes, for team admins (the route
// says so), after a recent sign-in.
func (s *Server) teamChangesSubmit(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	zone, sch, v, problem := parseTeamChanges(r)
	s.finishTeamChanges(r, v)
	if !s.recentlyConfirmed(r) {
		s.renderTeamWith(w, r, http.StatusForbidden, stepUpWords[stepUpChangeRules].Text, "", "", v)
		return
	}
	if problem != "" {
		s.renderTeamWith(w, r, http.StatusBadRequest, problem, "", "", v)
		return
	}
	changed, err := s.store.SetChangeSchedule(st.member.TeamID, st.account.ID, zone, sch, s.now())
	if err != nil {
		panic(err)
	}
	notice := "Nothing changed."
	if changed {
		notice = "Saved."
		if p := s.pushChangePolicyAll(r.Context(), st.member.TeamID); p == policySent {
			notice += " Your team's servers use it from now on."
		} else {
			notice += policyNotice(p)
		}
	}
	s.renderTeam(w, r, http.StatusOK, "", notice, "")
}

// setApprover is POST /team/members/{id}/approver: approver=on marks the
// member "Can approve changes", anything else unmarks them. Admins
// approve by their role, so they take no mark.
func (s *Server) setApprover(w http.ResponseWriter, r *http.Request, m *Membership) {
	st := stateOf(r)
	if !s.recentlyConfirmed(r) {
		s.renderTeam(w, r, http.StatusForbidden, stepUpWords[stepUpChangeRules].Text, "", "")
		return
	}
	switch m.Role {
	case RoleAdmin:
		s.renderTeam(w, r, http.StatusBadRequest, m.Email+" is an admin, and admins always approve changes.", "", "")
		return
	case approverRole:
	default:
		s.renderTeam(w, r, http.StatusBadRequest, changeContributorText, "", "")
		return
	}
	on := r.PostForm.Get("approver") == "on"
	changed, err := s.store.SetChangeApprover(m.TeamID, m.AccountID, st.account.ID, on, s.now())
	if err != nil {
		panic(err)
	}
	notice := "Nothing changed."
	if changed {
		notice = m.Email + " can approve changes now."
		if !on {
			notice = m.Email + " no longer approves changes."
		}
		notice += policyNotice(s.pushChangePolicyAll(r.Context(), m.TeamID))
	}
	s.renderTeam(w, r, http.StatusOK, "", notice, "")
}
