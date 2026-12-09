package recipes

import (
	"testing"
	"time"
)

func TestParseSleep(t *testing.T) {
	for _, c := range []struct {
		in    string
		d     time.Duration
		never bool
		bad   bool
	}{
		{"", DefaultSleep, false, false},
		{"never", 0, true, false},
		{"30m", 30 * time.Minute, false, false},
		{"2h", 2 * time.Hour, false, false},
		{"5m", 5 * time.Minute, false, false},
		{"24h", 24 * time.Hour, false, false},
		{"4m", 0, false, true},
		{"25h", 0, false, true},
		{"soon", 0, false, true},
		{"-1h", 0, false, true},
	} {
		d, never, err := ParseSleep(c.in)
		if (err != nil) != c.bad || d != c.d || never != c.never {
			t.Errorf("ParseSleep(%q) = %v, %v, %v", c.in, d, never, err)
		}
	}
}
