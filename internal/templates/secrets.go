package templates

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Secret detection, shared by the validator, `template check` (which also
// scans the recipes next to a template) and the compose importer. It errs
// on the side of calling a value secret: a false alarm costs the author a
// secret input, a miss puts a credential in a file people share.

var (
	// secretKey is a variable or setting name that says it holds a secret.
	secretKey = regexp.MustCompile(`(?i)(PASSWORD|PASSWD|PASSPHRASE|_PASS$|^PASS$|_PW$|^PW$|SECRET|TOKEN|API_?KEY|PRIVATE_?KEY|ACCESS_?KEY|(^|_)KEY$|CREDENTIALS?|COOKIE|DSN|SIGNING|SALT|(^|_)AUTH($|_)|BEARER|SESSION|CERT_KEY|LICEN[CS]E_?KEY|CONNECTION_?STRING)`)
	// secretFlagEq is a flag and a secret in one argument: --password=x.
	secretFlagEq = regexp.MustCompile(`(?i)^--?(password|passwd|pass|requirepass|masterauth|auth|token|secret|api-?key|key|access-?key|secret-?key)=(.+)$`)
	secretVals   = []*regexp.Regexp{
		regexp.MustCompile(`(sk|pk|rk)_(live|test)_[A-Za-z0-9]{10,}`),
		regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`),
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
		regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bxox[baprs]-`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}`),
		regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), // a JWT
		regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
		regexp.MustCompile(`(?i)^bearer\s+\S+`),
		regexp.MustCompile(`(?i)^basic\s+[A-Za-z0-9+/=]{8,}`),
	}
	// userinfoRe is a URL with anything before an @ in its authority: a
	// user name, a password or a DSN key.
	userinfoRe = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://(?:[^/\s@:]+|[^/\s@]*:[^/\s@]+)@`)
	base64Re   = regexp.MustCompile(`^[A-Za-z0-9+/_-]{20,}={0,2}$`)
	hexRe      = regexp.MustCompile(`^[0-9a-fA-F]+$`)
)

// looksSecret reports whether a literal value looks like a credential:
// a known token shape, a URL carrying userinfo, or a long random-looking
// token.
func looksSecret(v string) bool {
	if strings.Contains(v, "${") && !strings.Contains(v, "$${") {
		// A reference: only its literal parts can hold a secret.
		v = refRe.ReplaceAllString(v, "")
	}
	for _, re := range secretVals {
		if re.MatchString(v) {
			return true
		}
	}
	if userinfoRe.MatchString(v) {
		return true
	}
	for _, tok := range strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == ',' || r == ';' || r == '"' || r == '\'' }) {
		if randomToken(tok) {
			return true
		}
		if m := secretFlagEq.FindStringSubmatch(tok); m != nil && !strings.HasPrefix(m[2], "${") && !strings.HasPrefix(m[2], "TODO") {
			return true
		}
	}
	return false
}

var refRe = regexp.MustCompile(`\$\{[^}]*\}`)

// randomToken reports whether tok looks machine-made: 20 characters or
// more of base64 alphabet with mixed classes and high entropy. Hex strings
// (digests, commits) and paths are not counted.
func randomToken(tok string) bool {
	tok = strings.TrimSuffix(tok, "=")
	if len(tok) < 20 || hexRe.MatchString(tok) || strings.HasPrefix(tok, "/") {
		return false
	}
	if !base64Re.MatchString(tok) {
		return false
	}
	var up, low, dig bool
	for _, r := range tok {
		switch {
		case r >= 'A' && r <= 'Z':
			up = true
		case r >= 'a' && r <= 'z':
			low = true
		case r >= '0' && r <= '9':
			dig = true
		}
	}
	classes := 0
	for _, b := range []bool{up, low, dig} {
		if b {
			classes++
		}
	}
	return classes >= 2 && entropy(tok) >= 3.5 && (classes == 3 || len(tok) >= 32)
}

func entropy(s string) float64 {
	counts := map[rune]int{}
	for _, r := range s {
		counts[r]++
	}
	var h float64
	n := float64(len([]rune(s)))
	for _, c := range counts {
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}

// literalSecret reports whether value, set under key, is a secret written
// in the file: a secret-sounding key with a fixed value, or a value that
// looks like a credential whatever its key.
func literalSecret(key, value string) bool {
	v := strings.TrimSpace(value)
	if v == "" || strings.HasPrefix(v, "TODO") {
		return false
	}
	if looksSecret(v) {
		return true
	}
	if key == "" || !secretKey.MatchString(key) || isBoolOrSmallInt(v) {
		return false
	}
	// Only references (and "$${" literals that are not secrets) may stand
	// under a secret name.
	return refRe.ReplaceAllString(v, "") != ""
}

func isBoolOrSmallInt(v string) bool {
	switch strings.ToLower(v) {
	case "true", "false", "yes", "no", "on", "off":
		return true
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < 1000000 {
		return true
	}
	return false
}

// SecretFinding is one secret-looking literal in a YAML file.
type SecretFinding struct {
	Line  int
	Where string
}

// ScanSecrets walks a YAML document and reports every scalar that holds a
// secret-looking literal: under a secret-sounding key, shaped like a
// credential, or written on a command line, in a list (args, exec) or a
// string (sh -c), the way secretArgs finds them.
// Keys that hold names or prose (describe, summary, title) are checked for
// credential shapes only.
func ScanSecrets(data []byte) []SecretFinding {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 {
		return nil
	}
	var out []SecretFinding
	var walk func(n *yaml.Node, key string, loc []string)
	walk = func(n *yaml.Node, key string, loc []string) {
		n = deref(n)
		if n == nil {
			return
		}
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := n.Content[i].Value
				if (k == "env" || k == "files") && len(loc) > 0 && (slices.Contains(loc, "credentials") || slices.Contains(loc, "needs")) {
					// variable -> credential field names, not values;
					// still checked for credential shapes.
					walk(n.Content[i+1], "", append(slices.Clone(loc), k))
					continue
				}
				if len(loc) > 0 && loc[len(loc)-1] == "wire" {
					// an app stack's wire: place -> <component>.<value>,
					// a name of where a value comes from, never a value
					// (the parser allows nothing else); still checked for
					// shapes.
					walk(n.Content[i+1], "", append(slices.Clone(loc), k))
					continue
				}
				if len(loc) > 0 && loc[len(loc)-1] == "capture" {
					// bootstrap capture: output name -> JSON field of the
					// answer, never a value; still checked for shapes.
					walk(n.Content[i+1], "", append(slices.Clone(loc), k))
					continue
				}
				if len(loc) > 0 && (loc[len(loc)-1] == "env" || loc[len(loc)-1] == "files") && key == "" {
					walk(n.Content[i+1], "", append(slices.Clone(loc), k))
					continue
				}
				walk(n.Content[i+1], k, append(slices.Clone(loc), k))
			}
		case yaml.SequenceNode:
			// A list of scalars may be a command line: look for secrets
			// written on it (secretArgs).
			words := make([]string, len(n.Content))
			for i, c := range n.Content {
				if c = deref(c); c != nil && c.Kind == yaml.ScalarNode {
					words[i] = c.Value
				}
			}
			flagged := map[int]bool{}
			for _, i := range secretArgs(words) {
				flagged[i] = true
				out = append(out, SecretFinding{deref(n.Content[i]).Line, strings.Join(loc, ".") + "." + strconv.Itoa(i) + " (on a command line)"})
			}
			for i, c := range n.Content {
				if !flagged[i] {
					walk(deref(c), key, append(slices.Clone(loc), strconv.Itoa(i)))
				}
			}
		case yaml.ScalarNode:
			k := key
			switch key {
			case "describe", "summary", "title", "name", "type", "env", "from", "as", "recipe", "image":
				k = "" // shapes only
			}
			if literalSecret(k, n.Value) || len(secretArgs(strings.Fields(n.Value))) > 0 {
				out = append(out, SecretFinding{n.Line, strings.Join(loc, ".")})
			}
		}
	}
	walk(doc.Content[0], "", nil)
	return out
}

// splitURL parses a URL with userinfo into its parts; ok is false when v
// is not such a URL.
func splitURL(v string) (u *url.URL, ok bool) {
	if !userinfoRe.MatchString(v) {
		return nil, false
	}
	u, err := url.Parse(v)
	if err != nil || u.User == nil || u.Host == "" {
		return nil, false
	}
	return u, true
}

func secretFinding(file string, f SecretFinding) Violation {
	return Violation{file, f.Line, RuleSecret, fmt.Sprintf("%s holds what looks like a real credential. Never put one in a template or recipe: use a secret input, a credential, or a generated secret", f.Where)}
}
