package store

import (
	"errors"
	"testing"
	"time"
)

func appendEnv(t *testing.T, s *Store, base, keep int) int {
	t.Helper()
	v := &EnvVersion{App: "a1", Component: "web", CreatedAt: time.Now(), CreatedBy: "ana", Sealed: []byte{1}, NamesJSON: "{}", MAC: "m"}
	if err := s.AppendEnvVersion(v, base, keep); err != nil {
		t.Fatalf("append on %d: %v", base, err)
	}
	return v.Version
}

// Versions are appended one after the other; a save from an older one is
// stale and says which is the last.
func TestEnvVersionsAppendAndStale(t *testing.T) {
	s := open(t)
	if st, err := s.GetEnvState("a1", "web"); err != nil || st.SavedVersion != 0 {
		t.Fatalf("new state %+v %v", st, err)
	}
	if v := appendEnv(t, s, 0, 50); v != 1 {
		t.Fatalf("first version %d", v)
	}
	if v := appendEnv(t, s, 1, 50); v != 2 {
		t.Fatalf("second version %d", v)
	}
	var stale *StaleError
	err := s.AppendEnvVersion(&EnvVersion{App: "a1", Component: "web", Sealed: []byte{1}}, 1, 50)
	if !errors.As(err, &stale) || stale.Have != 2 {
		t.Fatalf("stale: %v", err)
	}
	list, err := s.ListEnvVersions("a1", "web")
	if err != nil || len(list) != 2 || list[0].Version != 2 || list[0].CreatedBy != "ana" {
		t.Fatalf("list %+v %v", list, err)
	}
	if _, err := s.GetEnvVersion("a1", "web", 9); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing version: %v", err)
	}
}

// Only keep versions stay, but never the written or the restarted one.
func TestEnvVersionsKeepWrittenAndRestarted(t *testing.T) {
	s := open(t)
	yes := true
	for base := range 2 {
		appendEnv(t, s, base, 3)
	}
	if err := s.SetEnvWritten("a1", "web", 1, "mac1", time.Now(), &yes); err != nil {
		t.Fatal(err)
	}
	written, err := s.EnvWritten("a1")
	if err != nil || written["web"] != 1 {
		t.Fatalf("written %v %v", written, err)
	}
	if err := s.SetEnvRestarted("a1", written); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEnvWritten("a1", "web", 2, "mac2", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	for base := 2; base < 8; base++ {
		appendEnv(t, s, base, 3)
	}
	list, _ := s.ListEnvVersions("a1", "web")
	var got []int
	for _, v := range list {
		got = append(got, v.Version)
	}
	if len(got) != 5 || got[0] != 8 || got[1] != 7 || got[2] != 6 || got[3] != 2 || got[4] != 1 {
		t.Fatalf("kept %v", got)
	}
	st, _ := s.GetEnvState("a1", "web")
	// A write whose read is not known keeps what was known.
	if st.SavedVersion != 8 || st.WrittenVersion != 2 || st.RestartedVersion != 1 || st.WrittenMAC != "mac2" || !st.ReadOK {
		t.Fatalf("state %+v", st)
	}
	if n, err := s.SetEnvFailed("a1", "web", "no namespace"); err != nil || n != 1 {
		t.Fatalf("failed %d %v", n, err)
	}
	if n, _ := s.SetEnvFailed("a1", "web", "no namespace"); n != 2 {
		t.Fatalf("failed again %d", n)
	}
	if err := s.SetEnvRead("a1", "web", false); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.GetEnvState("a1", "web"); st.Failures != 0 || st.ReadOK || !st.ReadChecked {
		t.Fatalf("after read %+v", st)
	}
}

func TestTeamSettingsRoundTrip(t *testing.T) {
	s := open(t)
	if _, _, _, ok, err := s.TeamSettings(); ok || err != nil {
		t.Fatalf("empty: %v %v", ok, err)
	}
	if err := s.PutTeamSettings(3, "h", `{"x":true}`, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.PutTeamSettings(4, "h2", `{"x":false}`, time.Now()); err != nil {
		t.Fatal(err)
	}
	v, h, js, ok, err := s.TeamSettings()
	if !ok || err != nil || v != 4 || h != "h2" || js != `{"x":false}` {
		t.Fatalf("%d %s %s %v %v", v, h, js, ok, err)
	}
}
