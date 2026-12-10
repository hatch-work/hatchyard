package registrar

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

type fakeZone struct {
	recs       []Record
	nextID     int64
	ops        []string
	failAdd    []error // returned by the next adds, in turn
	failDelete bool
	deletesOK  int // with failDelete: how many deletes pass first
}

func (z *fakeZone) Records(context.Context, string) ([]Record, error) {
	return append([]Record(nil), z.recs...), nil
}
func (z *fakeZone) AddRecord(_ context.Context, _ string, r Record) (Record, error) {
	if len(z.failAdd) > 0 {
		err := z.failAdd[0]
		z.failAdd = z.failAdd[1:]
		return Record{}, err
	}
	z.nextID++
	r.ID = z.nextID
	z.recs = append(z.recs, r)
	z.ops = append(z.ops, fmt.Sprintf("add %s %q %s", r.Type, r.Host, r.Answer))
	return r, nil
}
func (z *fakeZone) DeleteRecord(_ context.Context, _ string, id int64) error {
	if z.failDelete {
		if z.deletesOK <= 0 {
			return errors.New("registrar down")
		}
		z.deletesOK--
	}
	for i, r := range z.recs {
		if r.ID == id {
			z.recs = append(z.recs[:i], z.recs[i+1:]...)
			z.ops = append(z.ops, fmt.Sprintf("delete %s %q %s", r.Type, r.Host, r.Answer))
			return nil
		}
	}
	return fmt.Errorf("no record %d", id)
}

func TestPointReplacesParking(t *testing.T) {
	// Name.com parks a new domain: A records at the apex and *, CNAME www.
	z := &fakeZone{nextID: 100, recs: []Record{
		{ID: 1, Host: "", Type: "A", Answer: "192.0.2.10"},
		{ID: 2, Host: "*", Type: "A", Answer: "192.0.2.10"},
		{ID: 3, Host: "www", Type: "CNAME", Answer: "example.com"},
		{ID: 4, Host: "", Type: "TXT", Answer: "v=spf1 -all"},
		{ID: 5, Host: "_check", Type: "TXT", Answer: "token=old"},
		{ID: 6, Host: "", Type: "MX", Answer: "mx.example.net"},
	}}
	want := []Record{
		{Host: "@", Type: "ANAME", Answer: "app.example.test"},
		{Host: "_check", Type: "TXT", Answer: "token=new"},
	}
	if err := Point(context.Background(), z, "example.com", want); err != nil {
		t.Fatal(err)
	}
	sort.Strings(z.ops)
	got := strings.Join(z.ops, "\n")
	// The old TXT stays: only a CNAME stands in a TXT's way.
	wantOps := strings.Join([]string{
		`add ANAME "" app.example.test`,
		`add TXT "_check" token=new`,
		`delete A "" 192.0.2.10`,
	}, "\n")
	if got != wantOps {
		t.Fatalf("ops:\n%s\nwant:\n%s", got, wantOps)
	}

	// Again: nothing to do.
	z.ops = nil
	if err := Point(context.Background(), z, "example.com", want); err != nil || len(z.ops) != 0 {
		t.Fatalf("second run: %v %v", z.ops, err)
	}
}

func TestPointSubdomainCNAME(t *testing.T) {
	z := &fakeZone{recs: []Record{{ID: 1, Host: "www", Type: "CNAME", Answer: "example.com."}, {ID: 2, Host: "www", Type: "AAAA", Answer: "::1"}}}
	if err := Point(context.Background(), z, "example.com", []Record{{Host: "www", Type: "CNAME", Answer: "app.example.test."}}); err != nil {
		t.Fatal(err)
	}
	if len(z.recs) != 1 || z.recs[0].Answer != "app.example.test." {
		t.Fatalf("recs = %+v", z.recs)
	}
}

func TestRecordsCalls(t *testing.T) {
	c, fake := newClient(t)
	fake.AddDomain("example.com", fakeExpiry)
	fake.AddRecord("example.com", "@", "A", "192.0.2.1")
	fake.AddRecord("example.com", "www", "CNAME", "example.com")
	c.pageSize = 1
	recs, err := c.Records(bg, "example.com")
	if err != nil || len(recs) != 2 || recs[0].Host != "" || recs[1].Host != "www" {
		t.Fatalf("records = %+v %v", recs, err)
	}
	added, err := c.AddRecord(bg, "example.com", Record{Host: "", Type: "ANAME", Answer: "app.example.test", ID: 77})
	if err != nil || added.ID == 77 || added.TTL != 300 {
		t.Fatalf("added = %+v %v", added, err)
	}
	if err := c.DeleteRecord(bg, "example.com", recs[0].ID); err != nil {
		t.Fatal(err)
	}
	reqs := fake.Requests()
	if len(reqs) != 4 {
		t.Fatalf("requests = %d", len(reqs))
	}
	add, del := reqs[2], reqs[3]
	if add.URI != "/core/v1/domains/example.com/records" || add.Body["type"] != "ANAME" || add.Body["host"] != "" || add.Body["ttl"] != float64(300) {
		t.Fatalf("add = %+v", add)
	}
	if _, ok := add.Body["id"]; ok {
		t.Fatalf("add sent an id: %v", add.Body)
	}
	if del.Method != "DELETE" || !strings.HasPrefix(del.URI, "/core/v1/domains/example.com/records/") {
		t.Fatalf("delete = %+v", del)
	}
	if reqs[0].URI != "/core/v1/domains/example.com/records?page=1&perPage=1" || reqs[1].URI != "/core/v1/domains/example.com/records?page=2&perPage=1" {
		t.Fatalf("list = %s, %s", reqs[0].URI, reqs[1].URI)
	}
	if got := fake.Records("example.com"); len(got) != 2 {
		t.Fatalf("zone = %v", got)
	}
}

func TestPointThroughTheFake(t *testing.T) {
	c, fake := newClient(t)
	fake.AddDomain("example.com", fakeExpiry)
	fake.AddRecord("example.com", "", "A", "192.0.2.10")
	fake.AddRecord("example.com", "", "MX", "mx.example.net")
	if err := Point(bg, c, "example.com", []Record{{Host: "@", Type: "ANAME", Answer: "app.example.test"}}); err != nil {
		t.Fatal(err)
	}
	got := fake.Records("example.com")
	if len(got) != 2 || got[0][1] != "MX" || got[1][1] != "ANAME" {
		t.Fatalf("zone = %v", got)
	}
}

var fakeExpiry = time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
