package obs

import (
	"regexp"
	"strings"
)

// Scrubbing an app's own log lines before they leave the gateway (the
// console's app page shows them). An app's log is written by code nobody
// here controls, so the scrub is by shape: what looks like a credential
// or a personal detail goes, whatever the line around it says.

var (
	// anyUserinfo is a URL's user:password, the user possibly empty
	// (redis://:pw@cache).
	anyUserinfo = regexp.MustCompile(`://[^/\s:@]*:[^/\s@]*@`)
	// authToken is the token after Bearer or Basic, as in an
	// Authorization header that was logged.
	authToken = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)[A-Za-z0-9._~+/=-]+`)
	// jsonSecretPair is a JSON member whose key names a secret:
	// "password": "x", "api_key": 123.
	jsonSecretPair = regexp.MustCompile(`(?i)("[^"\n]*(?:password|secret|token|apikey|api_key|authorization)[^"\n]*"\s*:\s*)("(?:[^"\\\n]|\\.)*"|[^,}\]\s]+)`)
	// kvSecretPair is key=value whose key names a secret, the value bare
	// or quoted: password=x, DB_PASSWORD="x", api_key='x'.
	kvSecretPair = regexp.MustCompile(`(?i)\b([A-Za-z0-9_.-]*(?:password|secret|token|apikey|api_key|authorization)[A-Za-z0-9_.-]*)(\s*=\s*)("[^"]*"|'[^']*'|[^\s,;&"']+)`)
	// homePath is a person's home folder in a path: /home/<user>,
	// /Users/<user>, C:\Users\<user>.
	homePath = regexp.MustCompile(`(/home/|/Users/|[A-Za-z]:\\Users\\|[A-Za-z]:/Users/)[^/\\\s"']+`)
)

// looksLikeToken tells a token after Bearer or Basic from a plain word
// ("Basic plan"): at least 8 characters, with a digit, a capital after
// the first letter, or one of = . _ - + /.
func looksLikeToken(s string) bool {
	if len(s) < 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', strings.IndexByte("=._-+/~", c) >= 0:
			return true
		case i > 0 && c >= 'A' && c <= 'Z':
			return true
		}
	}
	return false
}

// HideHomePaths replaces the user name in home folder paths with
// hiddenText.
func HideHomePaths(s string) string {
	if !strings.Contains(s, "/home/") && !strings.Contains(s, "Users") {
		return s
	}
	return homePath.ReplaceAllString(s, "${1}"+hiddenText)
}

// ScrubAppLog hides what an app's log line must not show: the password
// part of URLs (scheme://user:pass@), Bearer and Basic tokens, values of
// key=value and JSON pairs whose key names a password, secret, token, API
// key or authorization, long random-looking runs (keys and hashes), email
// and IP addresses, and the user name in home folder paths. Each is
// replaced with "[hidden]". The app's own stored values are hidden by the
// caller, which knows them (gateway/applogs.go).
func ScrubAppLog(s string) string {
	if s == "" {
		return s
	}
	s = authToken.ReplaceAllStringFunc(s, func(m string) string {
		i := strings.IndexAny(m, " \t")
		word, rest := m[:i], strings.TrimLeft(m[i:], " \t")
		if !looksLikeToken(rest) {
			return m
		}
		return word + m[i:len(m)-len(rest)] + hiddenText
	})
	if strings.Contains(s, "://") {
		s = anyUserinfo.ReplaceAllString(s, "://"+hiddenText+"@")
	}
	s = jsonSecretPair.ReplaceAllString(s, `${1}"`+hiddenText+`"`)
	s = kvSecretPair.ReplaceAllString(s, "${1}${2}"+hiddenText)
	s = scrubSecrets(s)
	s = scrubPII(s)
	return HideHomePaths(s)
}
