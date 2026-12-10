package shareddb

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Connections is how many connections a shared instance has in use, by
// login, against its max_connections: counts and login names only.
type Connections struct {
	Max    int
	Used   int
	Logins []LoginConnections // the busiest first
}

// LoginConnections is how many connections one login holds.
type LoginConnections struct {
	Login string
	Count int
}

// The queries count client connections only (PostgreSQL's own background
// processes do not take one of max_connections), the one that asks
// excepted. The first row is max_connections. Neither takes any input.
const (
	pgConnectionsSQL = `SELECT 'max', current_setting('max_connections')::bigint
UNION ALL
SELECT coalesce(usename, ''), count(*) FROM pg_stat_activity
 WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()
 GROUP BY usename`
	myConnectionsSQL = `SELECT 'max', @@max_connections UNION ALL SELECT USER, COUNT(*) FROM information_schema.PROCESSLIST WHERE ID <> CONNECTION_ID() GROUP BY USER`
)

// ConnectionsCommand reads the instance's connection use, as its
// administrator inside its pod, and writes it to stdout as tab-separated
// rows for ParseConnections.
func (in Instance) ConnectionsCommand() []string {
	if in.Name == MySQL.Name {
		return []string{"sh", "-c", fmt.Sprintf(myClient, "mysql") + " --batch --skip-column-names -e \"$1\"", "sh", myConnectionsSQL}
	}
	return []string{"psql", "-X", "-tA", "-F", "\t", "-v", "ON_ERROR_STOP=1", "--username=" + in.Superuser, "--dbname=postgres", "-c", pgConnectionsSQL}
}

// loginRe is a login name passed on as it is; any other (MySQL's
// "system user", say) is counted under OtherLogins.
var loginRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,63}$`)

// OtherLogins names the connections of logins with no plain name.
const OtherLogins = "(other)"

// ParseConnections reads ConnectionsCommand's output.
func ParseConnections(out string) (Connections, error) {
	var c Connections
	by := map[string]int{}
	seenMax := false
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) != 2 {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(f[1]))
		if err != nil || n < 0 {
			continue
		}
		if f[0] == "max" && !seenMax {
			c.Max, seenMax = n, true
			continue
		}
		login := f[0]
		if !loginRe.MatchString(login) {
			login = OtherLogins
		}
		by[login] += n
		c.Used += n
	}
	if !seenMax || c.Max <= 0 {
		return Connections{}, fmt.Errorf("the database did not say its max_connections")
	}
	for l, n := range by {
		c.Logins = append(c.Logins, LoginConnections{Login: l, Count: n})
	}
	sort.Slice(c.Logins, func(i, j int) bool {
		if c.Logins[i].Count != c.Logins[j].Count {
			return c.Logins[i].Count > c.Logins[j].Count
		}
		return c.Logins[i].Login < c.Logins[j].Login
	})
	return c, nil
}
