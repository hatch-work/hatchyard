package dockerruntime

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/hatch-work/hatchyard/internal/shareddb"
	"github.com/hatch-work/hatchyard/internal/subnets"
)

func TestFileState(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	f := &FileState{Dir: dir}
	s, err := f.Load(ctx)
	if err != nil || s.Range != "" || s.Subnets == nil {
		t.Fatalf("empty state %+v %v", s, err)
	}
	// It is a subnets.Store: what the allocator saves comes back.
	a := &subnets.Allocator{Store: f}
	p, err := a.Allocate(ctx, appA)
	if err != nil {
		t.Fatal(err)
	}
	again := &subnets.Allocator{Store: &FileState{Dir: dir}}
	if q, err := again.Allocate(ctx, appA); err != nil || q != p {
		t.Fatalf("after reload %v %v, was %v", q, err, p)
	}

	admin, err := f.SharedAdmin(ctx, shareddb.Postgres.Name)
	if err != nil || len(admin.Password) != shareddb.PasswordLength || len(admin.Key) != 64 {
		t.Fatalf("admin %v", err)
	}
	if b, err := (&FileState{Dir: dir}).SharedAdmin(ctx, shareddb.Postgres.Name); err != nil || b != admin {
		t.Fatal("the admin values changed")
	}
	if _, err := f.SharedAdmin(ctx, "../x"); err == nil {
		t.Error("a path as an instance name")
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, "shared-"+shareddb.Postgres.Name+".json"))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v %v", fi.Mode(), err)
		}
	}
	_ = os.WriteFile(filepath.Join(dir, subnetsFile), []byte("{"), 0o600)
	if _, err := f.Load(ctx); err == nil {
		t.Error("a damaged file was read")
	}
}
