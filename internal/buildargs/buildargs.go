// Package buildargs is the app settings a build is given, the way docker
// build --build-arg gives them. A Dockerfile sees only the names it
// declares with ARG, so Declared reads those names and the build is given
// no others; a secret is never given, only named in the build log. The
// built-in builder (internal/builds) and the jenkins building block's
// pipeline (through the gateway, internal/gateway/env_build.go) both pick
// a build's args here, so both give and say the same.
package buildargs

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// Max is the most build args one build is given.
	Max = 200
	// MaxBytes is the most bytes of names and values together.
	MaxBytes = 256 << 10
)

var (
	// argNameRe is a name an ARG line may declare.
	argNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// directiveRe is a parser directive at the top of a Dockerfile, such
	// as "# escape=`".
	directiveRe = regexp.MustCompile(`^\s*#\s*([A-Za-z][A-Za-z_]*)\s*=\s*(\S+)\s*$`)
)

// Declared is every name the Dockerfile declares with ARG, in every
// stage, each once, in the order they first appear. It reads "ARG NAME",
// "ARG NAME=default" (a default may be quoted), several names on one line,
// lines continued with the escape character (\ or the one a "# escape="
// directive sets) and comments. The instruction is read in any case; names
// are case-sensitive, as Docker reads them.
func Declared(dockerfile []byte) []string {
	text := strings.ReplaceAll(string(dockerfile), "\r\n", "\n")
	text = strings.TrimPrefix(text, "\uFEFF")
	lines := strings.Split(text, "\n")
	escape := byte('\\')
	for _, l := range lines {
		m := directiveRe.FindStringSubmatch(l)
		if m == nil {
			break
		}
		if strings.EqualFold(m[1], "escape") && (m[2] == "`" || m[2] == `\`) {
			escape = m[2][0]
		}
	}

	var names []string
	seen := map[string]bool{}
	add := func(instruction string) {
		for _, n := range argNames(instruction, escape) {
			if !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	var cur strings.Builder
	continued := false
	for _, l := range lines {
		trimmed := strings.TrimLeft(l, " \t")
		if strings.HasPrefix(trimmed, "#") {
			// A comment, also inside a continued instruction.
			continue
		}
		if continued && strings.TrimSpace(l) == "" {
			continue
		}
		r := strings.TrimRight(l, " \t")
		if strings.HasSuffix(r, string(escape)) {
			cur.WriteString(r[:len(r)-1])
			cur.WriteByte(' ')
			continued = true
			continue
		}
		cur.WriteString(l)
		add(cur.String())
		cur.Reset()
		continued = false
	}
	if cur.Len() > 0 {
		add(cur.String())
	}
	return names
}

// argNames are the names one instruction declares, when it is an ARG.
func argNames(instruction string, escape byte) []string {
	s := strings.TrimSpace(instruction)
	keyword, rest := s, ""
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		keyword, rest = s[:i], s[i+1:]
	}
	if !strings.EqualFold(keyword, "ARG") {
		return nil
	}
	var out []string
	for _, tok := range splitWords(rest, escape) {
		name, _, _ := strings.Cut(tok, "=")
		if argNameRe.MatchString(name) {
			out = append(out, name)
		}
	}
	return out
}

// splitWords splits an ARG's arguments on blanks outside quotes. The
// escape character keeps the character after it; quotes stay in the word,
// which only matters to the default, never to the name.
func splitWords(s string, escape byte) []string {
	var words []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == escape && quote != '\'' && i+1 < len(s):
			cur.WriteByte(c)
			i++
			cur.WriteByte(s[i])
		case quote != 0:
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
			cur.WriteByte(c)
		case c == ' ' || c == '\t':
			if cur.Len() > 0 {
				words = append(words, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 {
		words = append(words, cur.String())
	}
	return words
}

// Check checks NAME=value pairs: a name an ARG can declare, each once, a
// value with no NUL, and no more than Max and MaxBytes in all.
func Check(args []string) error {
	if len(args) > Max {
		return fmt.Errorf("a build takes at most %d build args, not %d", Max, len(args))
	}
	total := 0
	seen := map[string]bool{}
	for _, a := range args {
		name, value, ok := strings.Cut(a, "=")
		if !ok || !argNameRe.MatchString(name) {
			return errors.New("a build arg is NAME=value, with a name of letters, digits and _")
		}
		if seen[name] {
			return fmt.Errorf("build arg %s is given twice", name)
		}
		seen[name] = true
		if strings.ContainsRune(value, 0) {
			return fmt.Errorf("build arg %s has a NUL character", name)
		}
		total += len(a)
	}
	if total > MaxBytes {
		return fmt.Errorf("the build args come to %d bytes; at most %d", total, MaxBytes)
	}
	return nil
}
