package recipes

import "testing"

func TestCompareRevision(t *testing.T) {
	cases := []struct {
		a    string
		ra   int
		b    string
		rb   int
		want int
	}{
		{"2.5.13", 2, "2.5.13", 1, 1},
		{"2.5.13", 1, "2.5.13", 2, -1},
		{"2.5.13", 1, "2.5.13", 1, 0},
		{"2.5", 1, "2.5.0", 1, 0},
		{"v2.5.14", 1, "2.5.13", 9, 1},
		{"2.5.13", 9, "2.6", 1, -1},
		{"10.0", 1, "9.9.9", 1, 1},
		{"17.12-alpine", 2, "17.12", 1, 1},
		{"latest", 1, "latest", 2, -1},
		{"stable", 1, "latest", 5, 1}, // not numbers and different: a counts as newer
	}
	for _, c := range cases {
		if got := CompareRevision(c.a, c.ra, c.b, c.rb); got != c.want {
			t.Errorf("CompareRevision(%q, %d, %q, %d) = %d, want %d", c.a, c.ra, c.b, c.rb, got, c.want)
		}
	}
}
