package model

// Who may open a private app: the front door. An app is open to anyone
// (as before), or to the team's members only: everyone on the team, or
// only the members listed. The network allowlist (allow.go) is a separate
// check, and a request must pass both: the network first, then the
// sign-in.
//
// The decision lives here, not in any one engine: the gateway's door
// (gateway/door.go) answers Traefik's forwardAuth on k3s, and a Docker
// edition's proxy can ask the same door. Nothing here knows Traefik.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The two choices of App.Access. The empty value means AccessAnyone: every
// app recorded before the door existed stays public.
const (
	AccessAnyone  = "anyone"
	AccessMembers = "members"
)

// The two choices of App.MemberScope, for a private app: everyone on the
// team, or only the people listed (and team admins). The scope is kept
// apart from the list, so an empty list never widens who may open the
// app: "listed" with nobody listed lets in team admins only.
const (
	MemberScopeTeam   = "team"
	MemberScopeListed = "listed"
)

// NormalizeScope checks a member scope: "team" (or "") or "listed".
func NormalizeScope(s string) (string, error) {
	switch s = strings.ToLower(strings.TrimSpace(s)); s {
	case "", MemberScopeTeam:
		return MemberScopeTeam, nil
	case MemberScopeListed:
		return MemberScopeListed, nil
	}
	return "", &AccessError{Msg: fmt.Sprintf("who on the team can open the app is either team or listed, not %q", s)}
}

// MaxMembers is the most people one app may list.
const MaxMembers = 200

// DoorPrefix is the path every private app's door lives under, on the
// app's own addresses. No app ever sees a request for it.
const DoorPrefix = "/.hatchyard/door/"

// DoorCheckHost is the gateway's name inside the cluster (its Service),
// and DoorCheckURL the address Traefik's forwardAuth asks before every
// request to a private app. The gateway answers the check on that name
// only: no public Ingress serves it.
const (
	DoorCheckHost = "hatchyard.hatchyard.svc.cluster.local"
	DoorCheckURL  = "http://" + DoorCheckHost + "/api/door/check"
)

// DoorClaims are what the door knows of a signed-in person: their account
// id (sub), their team and their role in it, from the console's ID token.
type DoorClaims struct {
	Sub    string
	TeamID string
	Role   string
}

// doorRoles are the team roles the console gives.
var doorRoles = map[string]bool{"admin": true, "developer": true, "contributor": true}

// AccessError is a setting the gateway refuses, in words a person can act on.
type AccessError struct{ Msg string }

func (e *AccessError) Error() string { return e.Msg }

// NormalizeAccess checks a choice and its people and returns them as kept:
// access is "anyone" (or "") or "members"; members are account ids above
// 0, at most MaxMembers, kept sorted and once each. Whether the list
// limits who may open the app is App.MemberScope's. The list is kept
// with "anyone" too, so choosing members again brings it back.
func NormalizeAccess(access string, members []int64) (string, []int64, error) {
	access = strings.ToLower(strings.TrimSpace(access))
	switch access {
	case "":
		access = AccessAnyone
	case AccessAnyone, AccessMembers:
	default:
		return "", nil, &AccessError{Msg: fmt.Sprintf("who can open the app is either anyone or members, not %q", access)}
	}
	out := make([]int64, 0, len(members))
	for _, m := range members {
		if m <= 0 {
			return "", nil, &AccessError{Msg: fmt.Sprintf("%d is not a person's account id", m)}
		}
		out = append(out, m)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > MaxMembers {
		return "", nil, &AccessError{Msg: fmt.Sprintf("an app can list at most %d people; this list has %d", MaxMembers, len(out))}
	}
	return access, out, nil
}

// Private says only the team's members may open the app.
func (a App) Private() bool { return a.Access == AccessMembers }

// AccessAllows reports whether the person c may open app a on a server of
// team: always for an app open to anyone; otherwise only a member of that
// team with a known role, and then an admin always, and the others when
// the scope is the whole team or they are listed. With scope "listed" an
// empty list lets in admins only. Hatchyard staff pass only as members of
// the team, like anyone else.
func AccessAllows(a App, team string, c DoorClaims) bool {
	if !a.Private() {
		return true
	}
	if team == "" || c.TeamID != team || !doorRoles[c.Role] {
		return false
	}
	id, err := strconv.ParseInt(c.Sub, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != c.Sub {
		return false
	}
	if c.Role == "admin" || a.MemberScope != MemberScopeListed {
		return true
	}
	return slices.Contains(a.Members, id)
}

// CheckOpenPath checks one of a recipe's open paths: a path prefix that
// starts with /, of plain characters only (letters, digits and -._~/),
// with no empty, . or .. segment, and not the door's own.
func CheckOpenPath(p string) error {
	if len(p) < 2 || len(p) > 200 || p[0] != '/' {
		return fmt.Errorf("open path %q must start with / and name something under it", p)
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~/", c) >= 0) {
			return fmt.Errorf("open path %q holds %q: only letters, digits and -._~/ are allowed, with no patterns", p, c)
		}
	}
	if !cleanPath(p) {
		return fmt.Errorf("open path %q has an empty part or one of dots only", p)
	}
	if strings.HasPrefix(p+"/", DoorPrefix) || strings.HasPrefix(p, "/.hatchyard") {
		return fmt.Errorf("open path %q is the door's own", p)
	}
	return nil
}

// cleanPath reports whether p, which starts with /, has no empty, . or ..
// segment, nor one made only of dots (... is refused too: some servers
// read it as ..). A trailing / is allowed.
func cleanPath(p string) bool {
	segs := strings.Split(strings.TrimSuffix(p[1:], "/"), "/")
	for _, s := range segs {
		if s == "" || strings.Trim(s, ".") == "" {
			return false
		}
	}
	return true
}

// OpenPathMatch reports whether the request uri (the path and query as the
// proxy forwarded it) is under one of the open paths, so it is reachable
// without sign-in. A path that is not plain is never open, whatever it
// would mean once decoded: it holds % (an encoded character, such as %2e
// or %2f), a backslash, ;, #, a control or non-ASCII character, or an
// empty, . or .. segment. Such a request goes through the sign-in like any
// other. An open path that ends in / matches what is under it; any other
// matches itself and what is under it.
func OpenPathMatch(open []string, uri string) bool {
	if len(open) == 0 || uri == "" || uri[0] != '/' {
		return false
	}
	path := uri
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c <= 0x20 || c >= 0x7f || strings.IndexByte("%\\;#", c) >= 0 {
			return false
		}
	}
	if path != "/" && !cleanPath(path) {
		return false
	}
	for _, o := range open {
		if o == "" || o[0] != '/' {
			continue
		}
		if strings.HasSuffix(o, "/") {
			if strings.HasPrefix(path, o) {
				return true
			}
			continue
		}
		if path == o || strings.HasPrefix(path, o+"/") {
			return true
		}
	}
	return false
}

// SafeReturnPath is where a sign-in may send the person back to: to, when
// it is a path on the same address (it starts with one /, not // or /\,
// has no control character or backslash, and is not the door's own),
// without any #fragment; "/" otherwise. It never yields an address of
// another site.
func SafeReturnPath(to string) string {
	if i := strings.IndexByte(to, '#'); i >= 0 {
		to = to[:i]
	}
	if len(to) == 0 || len(to) > 2048 || to[0] != '/' || (len(to) > 1 && (to[1] == '/' || to[1] == '\\')) {
		return "/"
	}
	for i := 0; i < len(to); i++ {
		if c := to[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return "/"
		}
	}
	if strings.HasPrefix(to, DoorPrefix) || to+"/" == DoorPrefix {
		return "/"
	}
	return to
}

// Tightening and loosening who can reach or open an app (change queue):
// a change that only lets fewer in is a lockdown, which goes live as soon
// as it is approved, windows or not; any other is a settings change,
// which waits for a window like the rest.

// AccessChangeKind is the change kind of an access or network change that
// tightens (true) or loosens.
func AccessChangeKind(tightens bool) ChangeKind {
	if tightens {
		return ChangeKindLockdown
	}
	return ChangeKindSettings
}

// AllowTightens reports whether network list (mode, from) lets in no one
// the current one (curMode, curFrom) keeps out: anyone to a list, or a
// list to fewer of its own entries. Moving to tunnel tightens; moving away
// from tunnel loosens.
func AllowTightens(curMode string, curFrom []AllowEntry, mode string, from []AllowEntry) bool {
	if mode == AllowTunnel {
		return true
	}
	if curMode == AllowTunnel {
		return false
	}
	if mode == AllowAnyone {
		return curMode == AllowAnyone
	}
	if curMode == AllowAnyone {
		return true
	}
	for _, e := range from {
		found := false
		for _, c := range curFrom {
			if c.CIDR == e.CIDR {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// AccessTightens reports whether who may open an app moves only toward
// fewer people: anyone to members, the whole team to listed members, and
// no member added.
func AccessTightens(curAccess, curScope, access, scope string, added int) bool {
	if curAccess == "" {
		curAccess = AccessAnyone
	}
	switch {
	case access == AccessAnyone:
		return curAccess == AccessAnyone
	case curAccess == AccessAnyone:
		return true
	case scope == MemberScopeTeam && curScope != MemberScopeTeam:
		return false
	}
	return added == 0
}
