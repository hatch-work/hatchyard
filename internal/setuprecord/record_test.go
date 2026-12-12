package setuprecord

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) Key {
	t.Helper()
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestKeyRoundTripAndID(t *testing.T) {
	k := testKey(t)
	s := k.String()
	if !strings.HasPrefix(s, KeyPrefix) || len(s) != len(KeyPrefix)+43 {
		t.Fatalf("key text = %q", s)
	}
	got, err := ParseKey("  " + s + "\n")
	if err != nil || got != k {
		t.Fatalf("parse = %v, %v", got, err)
	}
	if k.ID() == "" || k.ID() == testKey(t).ID() {
		t.Fatal("two keys share an id")
	}
	for _, bad := range []string{"", "hy_abc", KeyPrefix + "short", KeyPrefix + strings.Repeat("!", 43)} {
		if _, err := ParseKey(bad); err == nil {
			t.Errorf("ParseKey(%q) accepted", bad)
		}
	}
	// The error never repeats what was given.
	if _, err := ParseKey(KeyPrefix + "secretpart"); err == nil || strings.Contains(err.Error(), "secretpart") {
		t.Fatalf("error = %v", err)
	}
}

func sampleContents(t *testing.T, dir string, dbBytes []byte) Contents {
	t.Helper()
	c := Contents{
		Manifest: Manifest{NodeName: "server-1", K3sVersion: "v1.37.2+k3s1", Agent: true,
			Blocks:  []Block{{Name: "gitea", Version: "1.2.3", Revision: 4}},
			Volumes: []Volume{{Namespace: "app-blog", Name: "data", Folder: "pvc-1_app-blog_data", Size: "1Gi"}}},
		Config: []Entry{{Name: "hatchyard.yaml", Mode: 0o600, Data: []byte("domain: example.com\n")}, {Name: "operator.key", Mode: 0o600, Data: []byte("hy_secret\n")}},
		Host:   []Entry{{Name: "/var/lib/rancher/k3s/server/token", Mode: 0o600, Data: []byte("K10token\n")}},
	}
	if dbBytes != nil {
		db := filepath.Join(dir, "state.db")
		if err := os.WriteFile(db, dbBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		c.Datastore = db
	}
	return c
}

func TestWriteOpenRoundTrip(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	big := make([]byte, 3*chunkSize+17) // several chunks, the last one short
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "setup", "record")
	when := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	h := Header{WrittenBy: "v0.3.21", WrittenAt: when, Domain: "example.com", Parked: true}
	if err := Write(path, key, h, sampleContents(t, dir, big)); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("record mode: %v %v", fi, err)
	}
	raw, _ := os.ReadFile(path)
	for _, secret := range []string{"hy_secret", "K10token", "domain: example.com"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("the record holds %q in plain text", secret)
		}
	}
	gotH, err := ReadHeader(path)
	if err != nil || gotH.Domain != "example.com" || !gotH.Parked || gotH.WrittenBy != "v0.3.21" || gotH.Format != Format || gotH.KeyID != key.ID() || !gotH.WrittenAt.Equal(when) {
		t.Fatalf("header = %+v, %v", gotH, err)
	}
	dbOut := filepath.Join(dir, "restored", "state.db")
	o, err := Open(path, key, dbOut)
	if err != nil {
		t.Fatal(err)
	}
	if o.Manifest.NodeName != "server-1" || !o.Manifest.Agent || len(o.Manifest.Blocks) != 1 || o.Manifest.Volumes[0].Folder != "pvc-1_app-blog_data" {
		t.Fatalf("manifest = %+v", o.Manifest)
	}
	if len(o.Config) != 2 || o.Config[1].Name != "operator.key" || string(o.Config[1].Data) != "hy_secret\n" || o.Config[1].Mode != 0o600 {
		t.Fatalf("config = %+v", o.Config)
	}
	if len(o.Host) != 1 || o.Host[0].Name != "/var/lib/rancher/k3s/server/token" || string(o.Host[0].Data) != "K10token\n" {
		t.Fatalf("host = %+v", o.Host)
	}
	if !o.Datastore {
		t.Fatal("no datastore")
	}
	if got, _ := os.ReadFile(dbOut); !bytes.Equal(got, big) {
		t.Fatal("the datastore did not come back the same")
	}
	// No temporary file is left next to the record.
	names, _ := os.ReadDir(filepath.Dir(path))
	if len(names) != 1 {
		t.Fatalf("setup folder holds %d files", len(names))
	}
}

func TestOpenRefusesAnotherKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "record")
	if err := Write(path, testKey(t), Header{WrittenBy: "v1.0.0"}, sampleContents(t, dir, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, testKey(t), ""); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenRefusesTampering(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	path := filepath.Join(dir, "record")
	big := make([]byte, 2*chunkSize+5)
	_, _ = rand.Read(big)
	if err := Write(path, key, Header{WrittenBy: "v1.0.0", Domain: "example.com"}, sampleContents(t, dir, big)); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	nl := bytes.IndexByte(raw, '\n')
	cases := map[string][]byte{
		// The header is bound to the payload: another domain does not open.
		"header":    bytes.Replace(raw, []byte(`"domain":"example.com"`), []byte(`"domain":"example.org"`), 1),
		"flipped":   flip(raw, nl+100),
		"truncated": raw[:len(raw)-200],
		"cut chunk": raw[:nl+1+4+chunkSize+16], // ends right after a whole first chunk
	}
	for name, b := range cases {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(p, key, filepath.Join(dir, name+".db")); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: err = %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dir, name+".db")); err == nil {
			t.Errorf("%s: a datastore was written from a damaged record", name)
		}
	}
}

func flip(b []byte, i int) []byte {
	out := append([]byte(nil), b...)
	out[i] ^= 0x40
	return out
}

func TestReadHeaderRefusesNewerFormatAndNoRecord(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadHeader(filepath.Join(dir, "missing")); !errors.Is(err, ErrNoRecord) {
		t.Fatalf("missing: %v", err)
	}
	p := filepath.Join(dir, "newer")
	_ = os.WriteFile(p, []byte(`{"record":"hatchyard setup","format":99,"written_by":"v9.0.0","key_id":"x"}`+"\n"), 0o600)
	h, err := ReadHeader(p)
	if err != nil || h.Format != 99 {
		t.Fatalf("header = %+v %v", h, err)
	}
	if err := h.Check(); !errors.Is(err, ErrNewerFormat) || !strings.Contains(err.Error(), "v9.0.0") {
		t.Fatalf("check = %v", err)
	}
	if _, err := Open(p, testKey(t), ""); !errors.Is(err, ErrNewerFormat) {
		t.Fatalf("open = %v", err)
	}
	junk := filepath.Join(dir, "junk")
	_ = os.WriteFile(junk, []byte("not a record\n"), 0o600)
	if _, err := ReadHeader(junk); !errors.Is(err, ErrDamaged) {
		t.Fatalf("junk = %v", err)
	}
}

func TestOpenRefusesUnsafeNames(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	for _, c := range []Contents{
		{Config: []Entry{{Name: "../etc/passwd", Data: []byte("x")}}},
		{Config: []Entry{{Name: "sub/file", Data: []byte("x")}}},
		{Host: []Entry{{Name: "relative/path", Data: []byte("x")}}},
		{Host: []Entry{{Name: "/etc/../root/x", Data: []byte("x")}}},
	} {
		if err := Write(filepath.Join(dir, "r"), key, Header{}, c); err == nil {
			t.Errorf("Write took %+v", c)
		}
	}
}

func TestWriteReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	path := filepath.Join(dir, "record")
	if err := Write(path, key, Header{Domain: "example.com"}, sampleContents(t, dir, nil)); err != nil {
		t.Fatal(err)
	}
	// A datastore that cannot be read fails the write; the old record stays.
	c := sampleContents(t, dir, nil)
	c.Datastore = filepath.Join(dir, "missing.db")
	if err := Write(path, key, Header{Domain: "example.org"}, c); err == nil {
		t.Fatal("write with a missing datastore did not fail")
	}
	if h, err := ReadHeader(path); err != nil || h.Domain != "example.com" {
		t.Fatalf("the old record is gone: %+v %v", h, err)
	}
	names, _ := os.ReadDir(dir)
	for _, n := range names {
		if strings.HasSuffix(n.Name(), ".tmp") {
			t.Fatalf("left %s", n.Name())
		}
	}
}
