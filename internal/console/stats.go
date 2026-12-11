package console

import (
	"fmt"
	"sort"
	"strings"
)

// Stats are counts about the console's database, for its operators. They
// hold no names, emails or addresses, so they are safe to paste anywhere.
type Stats struct {
	Accounts int
	Teams    int
	// OrdersByState counts ordered servers by order state.
	OrdersByState map[string]int
	// EmailTeams counts teams named after an email address.
	EmailTeams int
	// EmailTeamsOldShortName counts those whose short name is not the one
	// the console's rule gives today (the part before "@", or it with a -2,
	// -3 suffix), such as a short name still made from the whole address.
	EmailTeamsOldShortName int
}

// Stats reads the counts. It only reads.
func (s *Store) Stats() (Stats, error) {
	st := Stats{OrdersByState: map[string]int{}}
	if err := s.db.QueryRow(`SELECT count(*) FROM accounts`).Scan(&st.Accounts); err != nil {
		return st, err
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM teams`).Scan(&st.Teams); err != nil {
		return st, err
	}
	rows, err := s.db.Query(`SELECT state, count(*) FROM orders GROUP BY state`)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			rows.Close()
			return st, err
		}
		st.OrdersByState[state] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	rows, err = s.db.Query(`SELECT name, COALESCE(short_name, '') FROM teams`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, short string
		if err := rows.Scan(&name, &short); err != nil {
			return st, err
		}
		if _, ok := emailLocalPart(name); !ok {
			continue
		}
		st.EmailTeams++
		if !fromBase(short, teamShortNameBase(name)) {
			st.EmailTeamsOldShortName++
		}
	}
	return st, rows.Err()
}

// String is the counts as plain lines, orders sorted by state.
func (st Stats) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "accounts: %d\n", st.Accounts)
	fmt.Fprintf(&b, "teams: %d\n", st.Teams)
	fmt.Fprintf(&b, "teams named after an email: %d\n", st.EmailTeams)
	fmt.Fprintf(&b, "  of those, short name not from the part before @: %d\n", st.EmailTeamsOldShortName)
	states := make([]string, 0, len(st.OrdersByState))
	total := 0
	for k, n := range st.OrdersByState {
		states = append(states, k)
		total += n
	}
	sort.Strings(states)
	fmt.Fprintf(&b, "ordered servers: %d\n", total)
	for _, k := range states {
		fmt.Fprintf(&b, "  %s: %d\n", k, st.OrdersByState[k])
	}
	return b.String()
}

// fromBase reports whether short is base, or base with a -N suffix.
func fromBase(short, base string) bool {
	if short == base {
		return true
	}
	rest, ok := strings.CutPrefix(short, base+"-")
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
