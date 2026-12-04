package templates

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Command lines and health checks (Ruling T7). The importer does not try
// to recognise which flags carry secrets: it keeps only words that are
// plainly safe and replaces every other word with a TODO, so a password
// behind a flag nobody listed (--db-password x, -pPW, curl -u a:b) cannot
// slip through. Safe words are: executable names, subcommands, flags
// without values, small integers and booleans, paths inside the
// container, and localhost addresses without userinfo.

// removedArg replaces a word the importer did not copy.
const removedArg = "TODO-value-removed"

var (
	execRe      = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,128}$`)
	subcmdRe    = regexp.MustCompile(`^[a-z]+(-[a-z]+)*$`)
	longFlagRe  = regexp.MustCompile(`^--[a-z][a-z0-9-]{0,63}$`)
	shortFlagRe = regexp.MustCompile(`^-[A-Za-z]$`)
	ctrPathRe   = regexp.MustCompile(`^\.?/[A-Za-z0-9._/-]{0,200}$`)
	urlPathRe   = regexp.MustCompile(`^[A-Za-z0-9._/-]{0,200}$`)
	localRe     = regexp.MustCompile(`^(localhost|127\.0\.0\.1|0\.0\.0\.0|\[::1\])(:[0-9]{1,5})?$`)
	shellOps    = map[string]bool{"&&": true, "||": true, "|": true, ";": true}
)

// safeArgValue reports whether a flag's value or a positional word is
// plainly not a secret.
func safeArgValue(v string) bool {
	switch {
	case isBoolOrSmallInt(v), localRe.MatchString(v):
		return true
	case ctrPathRe.MatchString(v):
		return !slices.Contains(strings.Split(v, "/"), "..")
	}
	return localURL(v)
}

// localURL reports whether v is a URL to the container itself, with no
// userinfo, query or fragment.
func localURL(v string) bool {
	u, err := url.Parse(v)
	if err != nil || u.Scheme == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || strings.Contains(v, "@") {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "0.0.0.0", "::1":
	default:
		return false
	}
	if p := u.Port(); p != "" && !isBoolOrSmallInt(p) {
		return false
	}
	return urlPathRe.MatchString(u.EscapedPath())
}

// cleanArgs copies a command line or health check word by word, keeping
// only safe words; the rest become removedArg, which the validators
// refuse. A shell line (sh -c "...") is cleaned the same way word by word.
func (im *importer) cleanArgs(s *service, what string, args []string) []string {
	var out []string
	removed := false
	if len(args) == 3 && (args[0] == "sh" || args[0] == "/bin/sh") && args[1] == "-c" {
		words, r := im.safeWords(strings.Fields(args[2]), true)
		out, removed = []string{args[0], "-c", strings.Join(words, " ")}, r
	} else {
		// An entrypoint and an exec health check start with a program; a
		// command is the image's arguments unless it starts like one.
		first := what != "command" || (len(args) > 0 && !strings.HasPrefix(args[0], "-"))
		out, removed = im.safeWords(args, first)
	}
	if removed {
		im.note("%s: its %s had words that are not plainly safe (a flag's value, a login, a value read from the host); each became %s. Pass secrets in an environment variable from a secret setting instead, then fill in the rest.", s.key, what, removedArg)
	}
	return out
}

func (im *importer) safeWords(words []string, firstIsExec bool) ([]string, bool) {
	out := make([]string, 0, len(words))
	removed := false
	expectExec, afterFlag := firstIsExec, false
	drop := func(w string) {
		removed = true
		out = append(out, w)
	}
	for _, w := range words {
		ct := readComposeText(w)
		v := ct.literal
		if ct.interp || looksSecret(v) || slices.ContainsFunc(im.secrets, func(sec string) bool { return strings.Contains(v, sec) }) {
			if name, _, ok := strings.Cut(v, "="); ok && longFlagRe.MatchString(name) && !ct.interp {
				drop(name + "=" + removedArg)
			} else {
				drop(removedArg)
			}
			expectExec, afterFlag = false, false
			continue
		}
		switch {
		case shellOps[v]:
			out = append(out, v)
			expectExec, afterFlag = true, false
		case expectExec:
			if execRe.MatchString(v) && !strings.Contains(v, "..") {
				out = append(out, v)
			} else {
				drop(removedArg)
			}
			expectExec = false
		case strings.HasPrefix(v, "-"):
			if name, val, ok := strings.Cut(v, "="); ok {
				switch {
				case (longFlagRe.MatchString(name) || shortFlagRe.MatchString(name)) && safeArgValue(val):
					out = append(out, v)
				case longFlagRe.MatchString(name) || shortFlagRe.MatchString(name):
					drop(name + "=" + removedArg)
				default:
					drop(removedArg)
				}
				afterFlag = false
				continue
			}
			if longFlagRe.MatchString(v) || shortFlagRe.MatchString(v) {
				out = append(out, v)
				afterFlag = true
			} else {
				// -pPW, -uroot, -Xmx: a flag glued to its value.
				drop(removedArg)
				afterFlag = false
			}
		case afterFlag:
			// The word after a flag is taken as its value.
			if safeArgValue(v) {
				out = append(out, v)
			} else {
				drop(removedArg)
			}
			afterFlag = false
		default:
			if subcmdRe.MatchString(v) || safeArgValue(v) {
				out = append(out, v)
			} else {
				drop(removedArg)
			}
		}
	}
	return out, removed
}

// The check's own view of command lines (ScanSecrets): independent of the
// importer, it looks for the usual ways a secret is written on one.
var (
	// argSecretName is a flag name that says its value is a secret.
	argSecretName = regexp.MustCompile(`(?i)pass|pwd|secret|token|key|auth|cred|cookie`)
	argFlagRe     = regexp.MustCompile(`^--?[A-Za-z][A-Za-z0-9_.-]*$`)
	userFlagRe    = regexp.MustCompile(`^(-u|--user|--username)$`)
	gluedUserRe   = regexp.MustCompile(`^-u([^\s:]+:.+)$`)
	gluedPassRe   = regexp.MustCompile(`^-p(.+)$`)
)

// filledArg reports whether v is a value written in the file, not a
// reference, a TODO or nothing.
func filledArg(v string) bool {
	if v == "" || strings.HasPrefix(v, "TODO") || isBoolOrSmallInt(v) {
		return false
	}
	return refRe.ReplaceAllString(strings.ReplaceAll(v, "$${", ""), "") != ""
}

// secretArgs returns the indexes of words that are secrets written on a
// command line: the value of a flag whose name says secret (--db-password
// x, --api-key=x), a login after -u or --user (-u admin:pw), a mysql-style
// glued password (-pPW), and any URL with userinfo.
func secretArgs(words []string) []int {
	var out []int
	for i, w := range words {
		switch {
		case userinfoRe.MatchString(refRe.ReplaceAllString(w, "")):
			out = append(out, i)
		case strings.HasPrefix(w, "-") && strings.Contains(w, "="):
			name, val, _ := strings.Cut(w, "=")
			if argFlagRe.MatchString(name) && argSecretName.MatchString(name) && filledArg(val) {
				out = append(out, i)
			}
		case gluedUserRe.MatchString(w):
			if m := gluedUserRe.FindStringSubmatch(w); filledArg(m[1]) {
				out = append(out, i)
			}
		case gluedPassRe.MatchString(w):
			if filledArg(w[2:]) {
				out = append(out, i)
			}
		case i > 0 && argFlagRe.MatchString(words[i-1]) && !strings.HasPrefix(w, "-"):
			prev := words[i-1]
			if argSecretName.MatchString(strings.TrimLeft(prev, "-")) && filledArg(w) {
				out = append(out, i)
			} else if userFlagRe.MatchString(prev) && strings.Contains(w, ":") && filledArg(w[strings.Index(w, ":")+1:]) {
				out = append(out, i)
			}
		}
	}
	return out
}
