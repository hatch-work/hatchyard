package build

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzParseDigest: the digest comes from the build pod's termination
// message, which the build controls. An accepted digest is exactly
// "sha256:" and 64 lower-case hex digits; the error quotes at most a short,
// valid UTF-8 piece of what it was given.
func FuzzParseDigest(f *testing.F) {
	for _, s := range []string{
		"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		" sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n",
		"sha256:0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef",
		"", "sha512:00", strings.Repeat("é", 100), strings.Repeat("x", 79) + "é",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		d, err := ParseDigest(s)
		if err != nil {
			if d != "" {
				t.Fatalf("refused %q but returned %q", s, d)
			}
			if utf8.ValidString(s) && !utf8.ValidString(err.Error()) {
				t.Fatalf("the error for %q is not valid UTF-8: %q", s, err.Error())
			}
			// At most 80 bytes of the input are quoted; %q writes a byte as
			// at most 4 (\xNN), so the message stays under 400 bytes.
			if len(err.Error()) > 400 {
				t.Fatalf("the error is %d bytes", len(err.Error()))
			}
			return
		}
		if !digestRe.MatchString(d) || d != strings.TrimSpace(s) {
			t.Fatalf("ParseDigest(%q) = %q", s, d)
		}
	})
}
