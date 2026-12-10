package registrar

import (
	"context"
	"fmt"
	"net"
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

// PointAt points host on zone at target by name: an ANAME at the domain
// itself (host "" or "@"), a CNAME on a sub-host such as www. target must
// be a hostname, not an IP address. This is how the console routes a
// domain to an app.
func PointAt(ctx context.Context, z Zone, zone, host, target string) error {
	h, err := hostName(host)
	if err != nil {
		return err
	}
	typ := "CNAME"
	if h == "" {
		typ = "ANAME"
	}
	return Point(ctx, z, zone, []Record{{Host: h, Type: typ, Answer: target}})
}

// Point writes want on zone and takes away what would fight it: for a
// routing record, every other A, AAAA, CNAME or ANAME on its host (Name.com
// parks a new domain with such records). Other TXT, MX and NS records are
// left alone. Records already as wanted are kept, so Point can run again.
//
// Domains point by name only: a routing record must be an ANAME at the
// zone itself or a CNAME on a sub-host, answered by a hostname. Everything
// is checked before anything changes, and Point refuses what would break a
// host: a CNAME next to other records, or a record next to a CNAME.
//
// Where DNS allows, the new record is added before the old ones go, so a
// failure leaves the host answering; a CNAME must replace the old records
// after they are removed. A failed step's error says what the host has left.
func Point(ctx context.Context, z Zone, zone string, want []Record) error {
	zone, err := domainName(zone)
	if err != nil {
		return err
	}
	if want, err = checkWant(want); err != nil {
		return err
	}
	have, err := z.Records(ctx, zone)
	if err != nil {
		return err
	}
	keep := map[int64]bool{}
	found := make([]bool, len(want))
	for i, w := range want {
		for _, h := range have {
			if h.Host == w.Host && strings.EqualFold(h.Type, w.Type) && sameAnswer(w.Type, h.Answer, w.Answer) {
				keep[h.ID], found[i] = true, true
			}
		}
	}
	// What each wanted record replaces, refusing what cannot share a host.
	old := make([][]Record, len(want))
	for i, w := range want {
		for _, h := range have {
			if h.Host != w.Host || keep[h.ID] {
				continue
			}
			ht := strings.ToUpper(h.Type)
			switch {
			case routing[w.Type] && routing[ht]:
				old[i] = append(old[i], h)
			case w.Type == "CNAME":
				return refuse(CodeInvalid, "%s already has a %s record (%s), and a CNAME cannot share its name; remove that record first", fqdn(w.Host, zone), ht, h.Answer)
			case ht == "CNAME":
				return refuse(CodeInvalid, "%s is a CNAME to %s; a %s record there would stop it working, so it was not added", fqdn(w.Host, zone), h.Answer, w.Type)
			}
		}
	}

	cur := append([]Record(nil), have...)
	// putBack re-adds records removed by this call, as far as it can.
	putBack := func(rs []Record) {
		for _, h := range rs {
			h.ID = 0
			if r, err := z.AddRecord(ctx, zone, h); err == nil {
				r.Host, r.Type, r.Answer = h.Host, h.Type, h.Answer
				cur = append(cur, r)
			}
		}
	}
	// del removes rs. With undo, a failure part-way puts back the ones
	// already removed, for when nothing new answers for the host yet.
	del := func(rs []Record, undo bool) error {
		for k, h := range rs {
			if err := z.DeleteRecord(ctx, zone, h.ID); err != nil {
				note := ""
				if undo && k > 0 {
					putBack(rs[:k])
					note = "; the records already removed were put back where possible"
				}
				return fmt.Errorf("remove %s record %s on %s: %w%s; %s", h.Type, h.Answer, fqdn(h.Host, zone), err, note, left(cur, h.Host, zone))
			}
			for j := range cur {
				if cur[j].ID == h.ID {
					cur = append(cur[:j], cur[j+1:]...)
					break
				}
			}
		}
		return nil
	}
	// replace removes old and then adds w; when either step fails, the old
	// records go back, so the host answers as before.
	replace := func(w Record, old []Record) error {
		if err := del(old, true); err != nil {
			return err
		}
		r, err := z.AddRecord(ctx, zone, w)
		if err != nil {
			putBack(old)
			return fmt.Errorf("add %s record %s on %s: %w; the records it replaced were put back where possible; %s", w.Type, w.Answer, fqdn(w.Host, zone), err, left(cur, w.Host, zone))
		}
		r.Host, r.Type, r.Answer = w.Host, w.Type, w.Answer
		cur = append(cur, r)
		return nil
	}
	for i, w := range want {
		switch {
		case found[i]:
			if err := del(old[i], false); err != nil {
				return err
			}
		case w.Type == "CNAME" && len(old[i]) > 0:
			// A CNAME cannot be added while anything else holds the name.
			if err := replace(w, old[i]); err != nil {
				return err
			}
		default:
			if _, err := z.AddRecord(ctx, zone, w); err != nil {
				// The registrar may refuse the new record beside the old
				// ones (an ANAME next to parking A records): replace them.
				if CodeOf(err) == "" || len(old[i]) == 0 {
					return fmt.Errorf("add %s record %s on %s: %w; %s", w.Type, w.Answer, fqdn(w.Host, zone), err, left(cur, w.Host, zone))
				}
				if err := replace(w, old[i]); err != nil {
					return err
				}
				continue
			}
			cur = append(cur, w)
			if err := del(old[i], false); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkWant checks every wanted record before anything is sent.
func checkWant(want []Record) ([]Record, error) {
	out := make([]Record, 0, len(want))
	types := map[string][]string{}
	for _, w := range want {
		w, err := checkRecord(w)
		if err != nil {
			return nil, err
		}
		if routing[w.Type] {
			ans := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(w.Answer), "."))
			if net.ParseIP(ans) != nil || !validDomain(ans) {
				return nil, refuse(CodeInvalid, "a domain points at a hostname, not %q", w.Answer)
			}
			if !(w.Type == "ANAME" && w.Host == "") && !(w.Type == "CNAME" && w.Host != "") {
				return nil, refuse(CodeInvalid, "a %s record on %q is not allowed: domains point by name, with an ANAME at the domain itself and a CNAME on a sub-host such as www", w.Type, w.Host)
			}
		}
		for _, t := range types[w.Host] {
			if routing[t] && routing[w.Type] || t == "CNAME" || w.Type == "CNAME" {
				return nil, refuse(CodeInvalid, "a %s and a %s record cannot both be written on %q", t, w.Type, w.Host)
			}
		}
		types[w.Host] = append(types[w.Host], w.Type)
		out = append(out, w)
	}
	return out, nil
}

// sameAnswer compares answers: TXT exactly, host names without case or a
// final dot.
func sameAnswer(typ, a, b string) bool {
	if strings.EqualFold(typ, "TXT") {
		return a == b
	}
	return strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(a), "."), strings.TrimSuffix(strings.TrimSpace(b), "."))
}

func fqdn(host, zone string) string {
	if host == "" {
		return zone
	}
	return host + "." + zone
}

// left says what records host still has, for an error part-way through.
func left(cur []Record, host, zone string) string {
	var rs []string
	for _, r := range cur {
		if r.Host == host {
			rs = append(rs, strings.ToUpper(r.Type)+" "+r.Answer)
		}
	}
	if len(rs) == 0 {
		return fqdn(host, zone) + " now has no records and does not resolve"
	}
	return fqdn(host, zone) + " now has: " + strings.Join(rs, ", ")
}
