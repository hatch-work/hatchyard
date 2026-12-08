package console

import (
	"errors"
	"regexp"
	"strings"
)

// A workspace address is the name an ordered workspace gets under the
// console's workspace domain, such as acme in acme.example.com.
var (
	errSlugFormat   = errors.New("Use 3 to 32 lowercase letters, digits and dashes. Start with a letter and don't end with a dash.")
	errSlugReserved = errors.New("That name is reserved. Pick another.")
	errSlugTaken    = errors.New("That name is taken. Pick another.")
	errSlugHeld     = errors.New("That name was used recently and can't be reused for 30 days. Pick another.")
)

// reservedSlugs are names the console keeps for itself and for common
// services, so no workspace can pose as one.
const reservedSlugs = "www api app admin console docs status mail smtp mx ns1 ns2 yard hatchyard help support billing blog cdn static assets login auth id sso"

var (
	reserved  = map[string]bool{}
	slugShape = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}[a-z0-9]$`)
	notSlug   = regexp.MustCompile(`[^a-z0-9]+`)
)

func init() {
	for _, r := range strings.Fields(reservedSlugs) {
		reserved[r] = true
	}
}

// checkSlug trims and lowercases raw and returns it if it can be a workspace
// address: errSlugReserved or errSlugFormat otherwise.
func checkSlug(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if reserved[s] {
		return "", errSlugReserved
	}
	if !slugShape.MatchString(s) {
		return "", errSlugFormat
	}
	return s, nil
}

// slugFromName makes a valid address from a workspace's name, or returns ""
// when nothing valid can be made.
func slugFromName(name string) string {
	s := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if s == "" {
		return ""
	}
	if s[0] >= '0' && s[0] <= '9' {
		s = "ws-" + s
	}
	cut := func(s string, n int) string { return strings.TrimRight(s[:min(len(s), n)], "-") }
	s = cut(s, 32)
	if reserved[s] {
		s = cut(s, 29) + "-ws"
	}
	if got, err := checkSlug(s); err == nil {
		return got
	}
	return ""
}
