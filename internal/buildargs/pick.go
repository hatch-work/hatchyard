package buildargs

import "strings"

// Setting is one setting of an app's built component, as a build sees it:
// a plain one with its value, a secret one by name only.
type Setting struct {
	Name     string
	Secret   bool
	Value    string // plain only
	HasValue bool
}

// LogHeading starts the build log's part about settings.
const LogHeading = "== settings =="

// SecretWords is the build log's line for a setting the Dockerfile
// declares with ARG that is a secret: the build never gets it.
func SecretWords(name string) string {
	return name + " is a secret, so the build doesn't get it; your app reads it when it runs."
}

// GivenWords is the build log's line naming the settings a build gets.
func GivenWords(names []string) string {
	return "The build gets these settings as build args: " + strings.Join(names, ", ") + "."
}

// Pick is what a build of dockerfile gets from settings: args, the plain
// settings it declares with ARG as NAME=value, in the order the Dockerfile
// declares them; and lines, the build log's lines about them, which name
// the ones given and each declared secret, and never hold a value. A
// setting the Dockerfile does not declare is not given, nor said. A
// secret's value is never given, even when one is passed in.
func Pick(dockerfile []byte, settings []Setting) (args, lines []string) {
	if len(settings) == 0 {
		return nil, nil
	}
	byName := make(map[string]Setting, len(settings))
	for _, s := range settings {
		byName[s.Name] = s
	}
	var given []string
	for _, name := range Declared(dockerfile) {
		s, ok := byName[name]
		switch {
		case !ok:
		case s.Secret:
			lines = append(lines, SecretWords(name))
		case s.HasValue:
			args = append(args, name+"="+s.Value)
			given = append(given, name)
		}
	}
	if len(given) > 0 {
		lines = append([]string{GivenWords(given)}, lines...)
	}
	return args, lines
}

// LogPart is the build log's part about settings, from Pick's lines: the
// heading and the lines, or nothing when there are none.
func LogPart(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return LogHeading + "\n" + strings.Join(lines, "\n") + "\n"
}
