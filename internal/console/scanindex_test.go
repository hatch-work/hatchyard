package console

import (
	"strings"
	"testing"
)

// substrIndex answers "does text contain any of these strings?" for a set
// that only grows, the scanner's sealed keys and session ids. Checking each
// response against every string one by one grew with the whole run; the
// index looks each position of the text up once by its first 8 bytes.
// Strings shorter than 8 bytes are checked one by one.
type substrIndex struct {
	n      int // how many strings of the set are indexed
	prefix map[uint64][]string
	short  []string
}

// prefixLen is how many leading bytes the index keys on.
const prefixLen = 8

func prefixKey(s string, i int) uint64 {
	_ = s[i+prefixLen-1]
	return uint64(s[i]) | uint64(s[i+1])<<8 | uint64(s[i+2])<<16 | uint64(s[i+3])<<24 |
		uint64(s[i+4])<<32 | uint64(s[i+5])<<40 | uint64(s[i+6])<<48 | uint64(s[i+7])<<56
}

// add indexes v. The caller adds each string of the set once.
func (x *substrIndex) add(v string) {
	x.n++
	if len(v) < prefixLen {
		x.short = append(x.short, v)
		return
	}
	if x.prefix == nil {
		x.prefix = map[uint64][]string{}
	}
	k := prefixKey(v, 0)
	x.prefix[k] = append(x.prefix[k], v)
}

// sync rebuilds the index when set holds strings it does not: a test that
// fills the set directly (the scanner's own test) bypasses add.
func (x *substrIndex) sync(set map[string]bool) {
	if x.n == len(set) {
		return
	}
	*x = substrIndex{}
	for v := range set {
		x.add(v)
	}
}

// containsAny is whether text contains any indexed string at least minLen
// bytes long, as strings.Contains on each would say.
func (x *substrIndex) containsAny(text string, minLen int) bool {
	for _, v := range x.short {
		if len(v) >= minLen && strings.Contains(text, v) {
			return true
		}
	}
	if len(x.prefix) == 0 {
		return false
	}
	for i := 0; i+prefixLen <= len(text); i++ {
		for _, v := range x.prefix[prefixKey(text, i)] {
			if len(v) >= minLen && strings.HasPrefix(text[i:], v) {
				return true
			}
		}
	}
	return false
}

// tokenRuns is every maximal run of at least 43 token characters
// ([A-Za-z0-9_-]) in text, as the regexp [A-Za-z0-9_-]{43,} finds them.
func tokenRuns(text string) []string {
	var out []string
	start := -1
	for i := 0; i <= len(text); i++ {
		if i < len(text) && isTokenByte(text[i]) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 && i-start >= 43 {
			out = append(out, text[start:i])
		}
		start = -1
	}
	return out
}

func isTokenByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '-'
}

// The index finds exactly what checking each string with strings.Contains
// finds.
func TestSubstrIndexMatchesContains(t *testing.T) {
	set := map[string]bool{"short": true, "abcdefgh": true, "abcdefghXYZ-0123456789": true,
		"abcdefghQQQQQQQQQQQQQQQ": true, "\x00\x01binary-sealed-blob": true}
	var x substrIndex
	x.sync(set)
	texts := []string{"", "shor", "xxshortxx", "abcdefg", "..abcdefgh..", "abcdefghXYZ-012345678",
		"abcdefghXYZ-0123456789", "abcdefghQQQQQQQQQQQQQQ", "p\x00\x01binary-sealed-blob", "nothing here at all"}
	for _, minLen := range []int{0, 16} {
		for _, text := range texts {
			want := false
			for v := range set {
				if len(v) >= minLen && strings.Contains(text, v) {
					want = true
				}
			}
			if got := x.containsAny(text, minLen); got != want {
				t.Errorf("min %d, %q: index says %v, Contains says %v", minLen, text, got, want)
			}
		}
	}
	set["late"] = true
	x.sync(set)
	if !x.containsAny("too late", 0) {
		t.Error("a string added to the set directly is not found")
	}
}

func TestTokenRunsMatchesRegexp(t *testing.T) {
	long := strings.Repeat("aZ9_-", 9) // 45
	for _, text := range []string{"", long, " " + long + " ", long[:42], long[:43], long + "!" + long[:42] + "." + long[:44], "é" + long + "\n" + long} {
		want := tokenRun.FindAllString(text, -1)
		got := tokenRuns(text)
		if strings.Join(got, "|") != strings.Join(want, "|") || len(got) != len(want) {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}
