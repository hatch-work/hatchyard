package obs

import (
	"strings"
	"testing"
)

func TestCheckDSN(t *testing.T) {
	ok := []string{"", "https://public@o1.ingest.example.com/1", "https://public:pw@sentry.example.com:8443/42"}
	for _, d := range ok {
		if err := CheckDSN(d); err != nil {
			t.Errorf("%q refused: %v", d, err)
		}
	}
	bad := map[string]string{
		"http":      "http://public@sentry.example.com/1",
		"no scheme": "public@sentry.example.com/1",
		"no host":   "https:///1",
		"newline":   "https://public@sentry.example.com/1\nrm",
		"space":     "https://public@sentry.example.com/1 x",
		"tab":       "https://public@sentry.example.com/\t1",
		"single":    "https://public@sentry.example.com/1'",
		"double":    `https://public@sentry.example.com/1"`,
		"backslash": `https://public@sentry.example.com/1\`,
		"dollar":    "https://public@sentry.example.com/$1",
		"backtick":  "https://public@sentry.example.com/`1`",
		"non-ascii": "https://public@sentry.example.com/é",
		"long":      "https://public@sentry.example.com/" + strings.Repeat("1", 512),
	}
	for name, d := range bad {
		err := CheckDSN(d)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), "public") {
			t.Errorf("%s: the error repeats the value: %v", name, err)
		}
	}
	if err := CheckDSN("https://k@e.example.com/" + strings.Repeat("1", MaxDSNLength-len("https://k@e.example.com/"))); err != nil {
		t.Errorf("512 characters refused: %v", err)
	}
}
