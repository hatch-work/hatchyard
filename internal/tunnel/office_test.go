package tunnel

import (
	"bytes"
	"encoding/binary"
	"strings"
	"sync"
	"testing"
	"time"
)

type atomicTime struct {
	mu sync.Mutex
	t  time.Time
}

func (a *atomicTime) set(t time.Time) { a.mu.Lock(); a.t = t; a.mu.Unlock() }
func (a *atomicTime) get() time.Time  { a.mu.Lock(); defer a.mu.Unlock(); return a.t }

func TestOfficeRequestRoundTrip(t *testing.T) {
	var b bytes.Buffer
	if err := WriteOfficeRequest(&b, OpDial, "erp.example.test:8080"); err != nil {
		t.Fatal(err)
	}
	op, target, err := ReadOfficeRequest(&b)
	if err != nil || op != OpDial || target != "erp.example.test:8080" {
		t.Fatalf("%d %q %v", op, target, err)
	}
	b.Reset()
	_ = WriteOfficeRequest(&b, OpList, "")
	if op, _, err := ReadOfficeRequest(&b); err != nil || op != OpList {
		t.Fatalf("list: %d %v", op, err)
	}
}

func TestOfficeRequestRefusesBadOnes(t *testing.T) {
	if err := WriteOfficeRequest(&bytes.Buffer{}, OpDial, strings.Repeat("a", MaxOfficeTarget+1)); err == nil {
		t.Fatal("an oversized target was written")
	}
	frame := func(magic string, op byte, n uint16, body string) []byte {
		b := append([]byte(magic), op)
		b = binary.BigEndian.AppendUint16(b, n)
		return append(b, body...)
	}
	cases := map[string][]byte{
		"oversized":      frame("HYO\x01", OpDial, 5000, ""),
		"wrong magic":    frame("GET ", OpDial, 4, "a:80"),
		"wrong version":  frame("HYO\x02", OpDial, 4, "a:80"),
		"unknown op":     frame("HYO\x01", 9, 4, "a:80"),
		"list with body": frame("HYO\x01", OpList, 4, "a:80"),
		"short":          []byte("HY"),
		"truncated body": frame("HYO\x01", OpDial, 10, "a:80"),
	}
	for name, raw := range cases {
		if _, _, err := ReadOfficeRequest(bytes.NewReader(raw)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestOfficeShares(t *testing.T) {
	floor := OfficeDialTimeout + OfficeAttemptMargin
	cases := []struct {
		left     time.Duration
		deadline bool
		n, tries int
		share    time.Duration
	}{
		{0, false, 3, 3, OfficeAttemptTimeout},                 // no deadline: each gets the most
		{60 * time.Second, true, 2, 2, OfficeAttemptTimeout},   // plenty: capped
		{14 * time.Second, true, 2, 2, 7 * time.Second},        // shared
		{12*time.Second - 1, true, 2, 1, OfficeAttemptTimeout}, // a moment under two floors: one try
		{20 * time.Second, true, 5, 3, 20 * time.Second / 3},   // too many: fewer, never under the floor
		{3 * time.Second, true, 4, 1, 3 * time.Second},         // too little for even one: try the best
		{0, true, 0, 0, 0},
	}
	for _, c := range cases {
		tries, share := officeShares(c.left, c.deadline, c.n)
		if tries != c.tries || share != c.share {
			t.Errorf("officeShares(%v, %v, %d) = %d, %v; want %d, %v", c.left, c.deadline, c.n, tries, share, c.tries, c.share)
		}
		if tries > 1 && share < floor {
			t.Errorf("share %v under the floor %v", share, floor)
		}
	}
}

func TestNormalTarget(t *testing.T) {
	good := map[string]string{
		"ERP.Example.test.:8080": "erp.example.test:8080",
		"192.0.2.5:1433":         "192.0.2.5:1433",
		"[2001:db8::5]:443":      "[2001:db8::5]:443",
	}
	for in, want := range good {
		if got, err := NormalTarget(in); err != nil || got != want {
			t.Errorf("NormalTarget(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"erp", "erp:0", "erp:70000", ":80", "a b:80", "user@erp:80", "erp:http"} {
		if _, err := NormalTarget(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
