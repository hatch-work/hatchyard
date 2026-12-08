package backup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

// The example from AWS's Signature Version 4 documentation for S3
// ("GET Object", header-based auth), so the signer is checked against a
// value we did not compute ourselves.
func TestSignV4KnownVector(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	tg := Target{AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", Region: "us-east-1"}
	signV4(req, tg, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("Authorization\n got %s\nwant %s", got, want)
	}
}

func TestProbeAgainstFakeS3(t *testing.T) {
	f := newFakeS3(t)
	if err := Probe(context.Background(), f.target(), nil); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(f.objects) != 0 {
		t.Errorf("the probe left objects behind: %v", f.objects)
	}

	bad := f.target()
	bad.SecretAccessKey = "wrong-secret-key-zzzzzz"
	err := Probe(context.Background(), bad, nil)
	if err == nil || !strings.Contains(err.Error(), "refused the access key") {
		t.Fatalf("wrong key: %v", err)
	}
	if strings.Contains(err.Error(), bad.SecretAccessKey) || strings.Contains(err.Error(), f.secret) {
		t.Error("an error quoted a secret key")
	}

	nob := f.target()
	nob.Bucket = "nope-bucket"
	if err := Probe(context.Background(), nob, nil); err == nil || !strings.Contains(err.Error(), "no bucket nope-bucket") {
		t.Errorf("missing bucket: %v", err)
	}
}

func TestTargetParseAndRedaction(t *testing.T) {
	good := "endpoint: fra1.digitaloceanspaces.com\nbucket: hatchyard-backups\npath: stacks/abc\nregion: fra1\naccess_key_id: DO00EXAMPLEKEY1234\nsecret_access_key: s3cr3t-very-long-value\n"
	tg, err := ParseTarget([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if tg.Repository() != "s3:https://fra1.digitaloceanspaces.com/hatchyard-backups/stacks/abc" {
		t.Errorf("repository %s", tg.Repository())
	}
	for _, s := range []string{tg.String(), fmt.Sprintf("%v", tg), fmt.Sprintf("%+v", tg), fmt.Sprintf("%#v", tg)} {
		if strings.Contains(s, "s3cr3t") || strings.Contains(s, "DO00EXAMPLE") {
			t.Errorf("printing the target shows a key: %s", s)
		}
	}
	back, key, err := TargetFromSecret(tg.secretWithStack(strings.Repeat("k", 43), "stack-1"))
	if err != nil || back != tg || key != strings.Repeat("k", 43) {
		t.Errorf("round trip: %v %v", back, err)
	}

	for name, text := range map[string]string{
		"scheme":     strings.Replace(good, "endpoint: ", "endpoint: https://", 1),
		"bucket":     strings.Replace(good, "hatchyard-backups", "Bad_Bucket", 1),
		"path dots":  strings.Replace(good, "stacks/abc", "stacks/../x", 1),
		"path slash": strings.Replace(good, "stacks/abc", "/stacks", 1),
		"no secret":  strings.Replace(good, "secret_access_key: s3cr3t-very-long-value\n", "", 1),
		"unknown":    good + "extra: 1\n",
		"not yaml":   "endpoint: [",
	} {
		_, err := ParseTarget([]byte(text))
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: the error quotes the secret: %v", name, err)
		}
	}
}

func TestReadTargetFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not checked on Windows")
	}
	p := filepath.Join(t.TempDir(), "target.yaml")
	os.WriteFile(p, []byte("endpoint: x.example.com\nbucket: bkt\nregion: r1\naccess_key_id: AKEXAMPLE1\nsecret_access_key: secretsecret\n"), 0o644)
	if _, err := ReadTargetFile(p); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("a world-readable target file was accepted: %v", err)
	}
	os.Chmod(p, 0o600)
	if _, err := ReadTargetFile(p); err != nil {
		t.Error(err)
	}
}

func TestKeyAndSchedule(t *testing.T) {
	k, err := NewRepoKey()
	if err != nil || !ValidRepoKey(k) || len(k) != 43 {
		t.Fatalf("key %q %v", k, err)
	}
	k2, _ := NewRepoKey()
	fp := Fingerprint(k)
	if k == k2 || fp == Fingerprint(k2) || Fingerprint(k) != fp {
		t.Error("keys or fingerprints repeat")
	}
	if strings.Contains(Fingerprint(k), k[:12]) {
		t.Error("the fingerprint shows the key")
	}
	s := NewSchedule("install-1")
	if s != NewSchedule("install-1") || s.Minute < 0 || s.Minute > 59 {
		t.Errorf("schedule %+v", s)
	}
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	s.Minute = 20
	if got := s.Next(now); !got.Equal(now.Add(20 * time.Minute)) {
		t.Errorf("next %v", got)
	}
	if got := s.Next(now.Add(20 * time.Minute)); !got.Equal(now.Add(80 * time.Minute)) {
		t.Errorf("next at the minute %v", got)
	}
	args := DefaultRetention.forgetArgs("h1")
	for _, want := range []string{"--keep-hourly 48", "--keep-daily 30", "--keep-weekly 12", "--group-by host,tags", "--prune", "--host h1"} {
		if !strings.Contains(strings.Join(args, " "), want) {
			t.Errorf("forget args %v lack %s", args, want)
		}
	}
}

func shipped(t *testing.T) map[string]*recipes.Recipe {
	t.Helper()
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

const appID = "0123456789abcdef0123456789abcdef"

func TestPlan(t *testing.T) {
	all := shipped(t)
	items, err := AppItems(model.App{ID: appID, Name: "db", Recipe: "postgres", Namespace: "app-db"}, all)
	if err != nil || len(items) != 1 {
		t.Fatalf("postgres items %v %v", items, err)
	}
	pg := items[0]
	if pg.Kind != KindHook || pg.ID != "app:"+appID || pg.Name != "postgres.dump" || !pg.Restorable() || !pg.MustSnapshot ||
		pg.Selector != "hatchyard.dev/app=db" || pg.Container != "app" || pg.How() != "database dump" {
		t.Errorf("postgres item %+v", pg)
	}

	items, err = AppItems(model.App{ID: appID, Name: "status", Recipe: "uptime-kuma", Namespace: "app-status"}, all)
	if err != nil || len(items) != 1 {
		t.Fatalf("uptime-kuma items %v %v", items, err)
	}
	uk := items[0]
	if uk.Kind != KindFiles || len(uk.Claims) != 1 || !strings.HasPrefix(uk.Claims[0].Name, "status-v-") || uk.User != 1000 || uk.baseStatus().RunsAsRoot {
		t.Errorf("uptime-kuma item %+v", uk)
	}
	// An app that runs as root is read as root, and the status says so.
	examples, err := recipes.LoadAll(os.DirFS("../recipes/testdata/examples"), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	items, err = AppItems(model.App{ID: appID, Name: "status", Recipe: "uptime-kuma", Namespace: "app-status"}, examples)
	if err != nil || len(items) != 1 {
		t.Fatalf("root uptime-kuma items %v %v", items, err)
	}
	if root := items[0]; root.Kind != KindFiles || root.User != 0 || !root.baseStatus().RunsAsRoot {
		t.Errorf("root uptime-kuma item %+v", root)
	}

	cat, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	for name, kind := range map[string]Kind{"gitea": KindHook, "jenkins": KindFiles, "registry": KindFiles} {
		m, _, err := cat.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		it, ok := ToolItem(m)
		if !ok || it.Kind != kind || it.Namespace != name || it.Restorable() != (kind == KindFiles) {
			t.Errorf("%s item %+v", name, it)
		}
	}
	for _, id := range []string{"app:" + appID, "app:" + appID + "/db", "gitea", "gateway"} {
		if !ValidItemID(id) {
			t.Errorf("%s refused", id)
		}
	}
	for _, id := range []string{"app:xyz", "Gitea", "a b", "gitea;rm", "../x"} {
		if ValidItemID(id) {
			t.Errorf("%s accepted", id)
		}
	}
}

func TestPlanAppNotInCatalog(t *testing.T) {
	_, err := AppItems(model.App{ID: appID, Name: "flows", Recipe: "gone-recipe", Namespace: "app-flows"}, shipped(t))
	if !errors.Is(err, ErrNotInCatalog) || !strings.Contains(err.Error(), "remove it or keep it") {
		t.Fatalf("%v", err)
	}
}
