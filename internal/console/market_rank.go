package console

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/catalog"
)

// sortBy is how the catalog grid is ordered.
type sortBy string

// Sort orders. Searching always orders by match, then hot.
const (
	sortHot  sortBy = "hot"
	sortUsed sortBy = "used"
	sortNew  sortBy = "new"
)

// parseDay reads a YYYY-MM-DD date; an empty or unreadable one is not a date.
func parseDay(s string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02", s)
	return t, err == nil
}

// addedDay is when the entry first appeared: Added, else Released.
func addedDay(e *catalog.Entry) (time.Time, bool) {
	if t, ok := parseDay(e.Added); ok {
		return t, true
	}
	return parseDay(e.Released)
}

// ageDays is whole days since the entry appeared, never negative, and 365
// when it has no usable date.
func ageDays(e *catalog.Entry, now time.Time) float64 {
	t, ok := addedDay(e)
	if !ok {
		return 365
	}
	d := math.Floor(now.UTC().Sub(t).Hours() / 24)
	if d < 0 {
		return 0
	}
	return d
}

// hotScore is "Hot this week": recent installs and likes, faded by age, with
// a small lift for Verified.
func hotScore(c MarketCounts, e *catalog.Entry, now time.Time) float64 {
	s := (float64(c.Week) + 0.35*float64(c.Likes)) / math.Pow(1+ageDays(e, now)/30, 0.6)
	if e.Trust == catalog.TrustVerified {
		s *= 1.1
	}
	return s
}

// matchScore is how well the entry answers the search terms (lowercase). It
// is 0 when any term is missing; otherwise each term counts its best field
// and the counts are added.
func matchScore(e *catalog.Entry, publisher string, terms []string) int {
	if len(terms) == 0 {
		return 0
	}
	title := strings.ToLower(e.Title)
	name := strings.ToLower(e.Name)
	headline := strings.ToLower(e.Headline)
	body := strings.ToLower(e.Summary + "\n" + e.UseWhen)
	who := strings.ToLower(publisher + "\n" + e.Category)
	tags := strings.ToLower(strings.Join(e.Tags, "\n"))
	search := strings.ToLower(strings.Join(e.SearchTerms, "\n"))
	total := 0
	for _, t := range terms {
		best := 0
		switch {
		case strings.HasPrefix(title, t):
			best = 100
		case strings.Contains(title, t):
			best = 60
		case strings.Contains(name, t):
			best = 50
		case strings.Contains(headline, t):
			best = 40
		case strings.Contains(body, t):
			best = 20
		case strings.Contains(who, t):
			best = 15
		case strings.Contains(tags, t):
			best = 10
		case strings.Contains(search, t):
			best = 8
		}
		if best == 0 {
			return 0
		}
		total += best
	}
	return total
}

// tieBreak orders two entries the counts cannot tell apart: Verified first,
// then the newer one, then by name.
func tieBreak(aVer, bVer bool, aAdded, bAdded time.Time, aName, bName string) bool {
	if aVer != bVer {
		return aVer
	}
	if !aAdded.Equal(bAdded) {
		return aAdded.After(bAdded)
	}
	return aName < bName
}

// rankEntries returns the entries in order, without changing es. With terms
// it keeps only the entries that match and orders them by match, then hot;
// otherwise it follows by. Hot and used ties go to Verified, then the newest,
// then name; other ties go by name.
func rankEntries(es []*catalog.Entry, counts map[string]MarketCounts, terms []string, by sortBy, now time.Time) []*catalog.Entry {
	type scored struct {
		e     *catalog.Entry
		match int
		hot   float64
		used  int
		added time.Time
		ver   bool
	}
	var rows []scored
	for _, e := range es {
		c := counts[entryKey(e.Kind, e.Name)]
		r := scored{e: e, hot: hotScore(c, e, now), used: c.Total}
		if len(terms) > 0 {
			pub := ""
			if e.Listing != nil {
				pub = e.Listing.Publisher.Name
			}
			if r.match = matchScore(e, pub, terms); r.match == 0 {
				continue
			}
		}
		r.added, _ = addedDay(e)
		r.ver = e.Trust == catalog.TrustVerified
		rows = append(rows, r)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch {
		case len(terms) > 0:
			if a.match != b.match {
				return a.match > b.match
			}
			if a.hot != b.hot {
				return a.hot > b.hot
			}
		case by == sortUsed:
			if a.used != b.used {
				return a.used > b.used
			}
			return tieBreak(a.ver, b.ver, a.added, b.added, a.e.Name, b.e.Name)
		case by == sortNew:
			if !a.added.Equal(b.added) {
				return a.added.After(b.added)
			}
		default:
			if a.hot != b.hot {
				return a.hot > b.hot
			}
			return tieBreak(a.ver, b.ver, a.added, b.added, a.e.Name, b.e.Name)
		}
		return a.e.Name < b.e.Name
	})
	out := make([]*catalog.Entry, len(rows))
	for i, r := range rows {
		out[i] = r.e
	}
	return out
}
