package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testdata/v0.3.13 holds the SHA256SUMS and SHA256SUMS.sigstore.json
// published with the v0.3.13 release, as downloaded from it.
func recorded(t *testing.T) (sums, bundle []byte) {
	t.Helper()
	sums, err := os.ReadFile(filepath.Join("testdata", "v0.3.13", SumsFile))
	if err != nil {
		t.Fatal(err)
	}
	bundle, err = os.ReadFile(filepath.Join("testdata", "v0.3.13", BundleFile))
	if err != nil {
		t.Fatal(err)
	}
	return sums, bundle
}

// A real release's checksums verify offline against its own tag.
func TestVerifySumsAcceptsARealRelease(t *testing.T) {
	sums, bundle := recorded(t)
	if err := VerifySums(sums, bundle, "v0.3.13"); err != nil {
		t.Fatal(err)
	}
}

// The same signature does not stand for another tag, other checksums, or
// a damaged bundle.
func TestVerifySumsRefuses(t *testing.T) {
	sums, bundle := recorded(t)
	if err := VerifySums(sums, bundle, "v0.3.12"); err == nil {
		t.Fatal("another tag was accepted")
	}
	changed := []byte(strings.Replace(string(sums), "e42e8d", "e42e8e", 1))
	if err := VerifySums(changed, bundle, "v0.3.13"); err == nil {
		t.Fatal("changed checksums were accepted")
	}
	if err := VerifySums(sums, []byte(`{"mediaType":"x"}`), "v0.3.13"); err == nil {
		t.Fatal("a damaged bundle was accepted")
	}
	if err := VerifySums(sums, bundle, "v0.3.13/../x"); err == nil {
		t.Fatal("a bad version was accepted")
	}
}

func TestIdentity(t *testing.T) {
	if got := Identity("v0.3.13"); got != "https://github.com/hatch-work/hatchyard/.github/workflows/release.yml@refs/tags/v0.3.13" {
		t.Fatal(got)
	}
}
