package registrar

import (
	"context"
	"fmt"
	"strings"
)

// Zone is the DNS part of the client (*Client), for Point.
type Zone interface {
	Records(ctx context.Context, zone string) ([]Record, error)
	AddRecord(ctx context.Context, zone string, rec Record) (Record, error)
	DeleteRecord(ctx context.Context, zone string, id int64) error
}

// routing types answer for a host; only one of them may hold it at a time
// (a CNAME excludes everything, ANAME stands in for A/AAAA).
var routing = map[string]bool{"A": true, "AAAA": true, "CNAME": true, "ANAME": true}

// Point writes want on zone and takes away what would fight it: for a
// routing record, every other A, AAAA, CNAME or ANAME on its host (Name.com
// parks a new domain with such records); for a TXT, a CNAME on its host.
// Other TXT, MX and NS records are left alone. Records already as wanted are
// kept, so Point can run again.
func Point(ctx context.Context, z Zone, zone string, want []Record) error {
	have, err := z.Records(ctx, zone)
	if err != nil {
		return err
	}
	keep := map[int64]bool{}
	var add []Record
	for _, w := range want {
		w.Host, w.Type = apex(strings.TrimSuffix(w.Host, ".")), strings.ToUpper(w.Type)
		found := false
		for _, h := range have {
			if h.Host == w.Host && strings.EqualFold(h.Type, w.Type) && sameAnswer(h.Answer, w.Answer) {
				keep[h.ID], found = true, true
			}
		}
		if !found {
			add = append(add, w)
		}
	}
	for _, h := range have {
		if keep[h.ID] {
			continue
		}
		for _, w := range want {
			if apex(strings.TrimSuffix(w.Host, ".")) == h.Host && conflicts(strings.ToUpper(w.Type), strings.ToUpper(h.Type)) {
				if err := z.DeleteRecord(ctx, zone, h.ID); err != nil {
					return fmt.Errorf("remove %s record on %q: %w", h.Type, h.Host, err)
				}
				break
			}
		}
	}
	for _, w := range add {
		if _, err := z.AddRecord(ctx, zone, w); err != nil {
			return fmt.Errorf("add %s record on %q: %w", w.Type, w.Host, err)
		}
	}
	return nil
}

// conflicts: does an existing record of type have on a host stand in the way
// of a wanted one of type want?
func conflicts(want, have string) bool {
	switch {
	case routing[want]:
		return routing[have]
	case want == "TXT":
		return have == "CNAME"
	}
	return false
}

func sameAnswer(a, b string) bool {
	return strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(a), "."), strings.TrimSuffix(strings.TrimSpace(b), "."))
}
