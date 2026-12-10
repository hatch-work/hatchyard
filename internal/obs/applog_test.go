package obs

import (
	"strings"
	"testing"
)

func TestScrubAppLog(t *testing.T) {
	cases := []struct{ in, want string }{
		{"connecting to postgres://app:s3cretpw@db.example.test:5432/app", "connecting to postgres://[hidden]@db.example.test:5432/app"},
		{"Authorization: Bearer eyJhbGciOi.payload.sig", "Authorization: Bearer [hidden]"},
		{"header Basic dXNlcjpwYXNz", "header Basic [hidden]"},
		{"you are on the Basic plan", "you are on the Basic plan"},
		{"login password=hunter22 user=bob", "login password=[hidden] user=bob"},
		{`DB_PASSWORD="two words" ok`, `DB_PASSWORD=[hidden] ok`},
		{"API_KEY = abc123def", "API_KEY = [hidden]"},
		{`{"user":"bob","Password":"x y z","n":1}`, `{"user":"bob","Password":"[hidden]","n":1}`},
		{`{"apiKey": 12345, "ok": true}`, `{"apiKey": "[hidden]", "ok": true}`},
		{`{"authorization":"Bearer abcdefgh123"}`, `{"authorization":"[hidden]"}`},
		{"mail sent to someone@example.com", "mail sent to [hidden]"},
		{"peer 192.0.2.10 closed", "peer [hidden] closed"},
		{"open /home/alice/app/config.yml", "open /home/[hidden]/app/config.yml"},
		{`C:\Users\alice\app.log`, `C:\Users\[hidden]\app.log`},
		{"GET /index.html 200 12ms", "GET /index.html 200 12ms"},
		{"tokens_left=5 secretary=no", "tokens_left=[hidden] secretary=[hidden]"},
	}
	for _, c := range cases {
		if got := ScrubAppLog(c.in); got != c.want {
			t.Errorf("ScrubAppLog(%q)\n got  %q\n want %q", c.in, got, c.want)
		}
	}
}

func TestScrubAppLogLeavesNoSecret(t *testing.T) {
	for _, in := range []string{
		"redis://:pw123456@cache:6379",
		"token: Bearer Zm9vYmFyYmF6cXV4",
		"access_token=abcDEF123ghi",
	} {
		got := ScrubAppLog(in)
		for _, s := range []string{"pw123456", "Zm9vYmFyYmF6cXV4", "abcDEF123ghi"} {
			if strings.Contains(got, s) {
				t.Errorf("ScrubAppLog(%q) = %q still holds %q", in, got, s)
			}
		}
	}
}
