package console

import (
	"crypto/rand"
	"errors"
	"math/big"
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

// slugLetters and slugDigits are what a made address is built from: no
// 0/o, 1/l or i, so it reads back without mistakes.
const (
	slugLetters = "abcdefghjkmnpqrstuvwxyz"
	slugDigits  = "23456789"
	slugLen     = 8
	// slugTries is how many made addresses an order tries before it gives up.
	slugTries = 5
)

// randomSlug makes a new workspace address: a letter, then seven letters
// and digits, all from crypto/rand. It never comes from the workspace's
// name, so two workspaces may share a name and no name reaches DNS.
func randomSlug() (string, error) {
	rest := slugLetters + slugDigits
	for {
		b := make([]byte, slugLen)
		for i := range b {
			set := rest
			if i == 0 {
				set = slugLetters
			}
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
			if err != nil {
				return "", err
			}
			b[i] = set[n.Int64()]
		}
		if s, err := checkSlug(string(b)); err == nil {
			return s, nil
		}
	}
}

// newSlug is the address for a new order: s.slugGen in tests, else random.
func (s *Server) newSlug() (string, error) {
	if s.slugGen != nil {
		return s.slugGen()
	}
	return randomSlug()
}
