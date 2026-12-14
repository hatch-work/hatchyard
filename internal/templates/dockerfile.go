package templates

// Reading the team's Dockerfile, as far as an install needs it: the
// instructions of the stage the build makes the image of, with what that
// stage inherits from an earlier stage it is built FROM. Continued lines
// are joined (with the escape character the file chooses), empty and
// comment lines inside them skipped, and heredoc bodies (RUN <<EOF ...
// EOF) skipped, as BuildKit reads them.

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
)

// MaxDockerfile is the largest Dockerfile Hatchyard reads, and
// MaxDockerfileLine its longest line outside a heredoc body.
const (
	MaxDockerfile     = 1 << 20
	MaxDockerfileLine = 64 << 10
)

// dockerLine is one instruction of a Dockerfile: its upper-case command,
// its arguments and its first line.
type dockerLine struct {
	line int
	cmd  string
	args []string
}

// dockerStage is one stage: its name (FROM ... AS name, lower case), the
// image or stage it is built from (lower case), and its instructions
// after FROM.
type dockerStage struct {
	name, base string
	lines      []dockerLine
}

// heredocCommands are the instructions BuildKit reads heredocs in.
var heredocCommands = []string{"RUN", "COPY", "ADD"}

// heredocRe is a heredoc's start, as BuildKit reads one: a whole
// whitespace-separated word of the instruction, an optional file
// descriptor, <<, an optional -, and the delimiter, bare or quoted. So
// cat<<EOF, $((1<<N)) and a<<b inside another word do not start one.
var heredocRe = regexp.MustCompile(`^\d*<<(-?)(["']?)([^<"']+)(["']?)$`)

// directiveRe is a parser directive at the top of a Dockerfile.
var directiveRe = regexp.MustCompile(`^#\s*([a-zA-Z][a-zA-Z0-9_-]*)\s*=\s*(.*?)\s*$`)

// heredoc is a heredoc body still to skip: its delimiter, and whether
// leading tabs are stripped before comparing (<<-).
type heredoc struct {
	delim string
	tabs  bool
}

// heredocsOf are the heredocs an instruction (cmd, then its words)
// starts, in order.
func heredocsOf(cmd string, words []string) []heredoc {
	if !slices.Contains(heredocCommands, cmd) {
		return nil
	}
	var out []heredoc
	for _, w := range words {
		if m := heredocRe.FindStringSubmatch(w); m != nil && m[2] == m[4] {
			out = append(out, heredoc{delim: m[3], tabs: m[1] == "-"})
		}
	}
	return out
}

// parseDockerfile reads a Dockerfile into its stages. A file over
// MaxDockerfile, or a line outside a heredoc body over
// MaxDockerfileLine, is refused in a plain sentence.
func parseDockerfile(data []byte) ([]dockerStage, error) {
	if len(data) > MaxDockerfile {
		return nil, refuseCode("Your Dockerfile is larger than %d KiB, so it cannot be read. Keep it to the build steps, and put long scripts in files it copies.", MaxDockerfile>>10)
	}
	var stages []dockerStage
	cur := &dockerStage{} // instructions before the first FROM (ARG)
	escape := `\`
	directives := true // parser directives come first, before anything else
	var pending []heredoc
	start := 0
	var text strings.Builder
	flush := func() {
		f := strings.Fields(text.String())
		text.Reset()
		if len(f) == 0 {
			return
		}
		cmd := strings.ToUpper(f[0])
		pending = append(pending, heredocsOf(cmd, f[1:])...)
		if cmd == "FROM" {
			st := dockerStage{}
			args := fromArgs(f[1:])
			if len(args) > 0 {
				st.base = strings.ToLower(args[0])
			}
			if len(args) >= 3 && strings.EqualFold(args[1], "AS") {
				st.name = strings.ToLower(args[2])
			}
			stages = append(stages, st)
			cur = &stages[len(stages)-1]
			return
		}
		cur.lines = append(cur.lines, dockerLine{line: start, cmd: cmd, args: f[1:]})
	}
	for i, raw := range bytes.Split(data, []byte("\n")) {
		n := i + 1
		line := strings.TrimSuffix(string(raw), "\r")
		if len(pending) > 0 { // a heredoc's body: not instructions, any length
			body := line
			if pending[0].tabs {
				body = strings.TrimLeft(body, "\t")
			}
			if body == pending[0].delim {
				pending = pending[1:]
			}
			continue
		}
		if len(line) > MaxDockerfileLine {
			return nil, refuseCode("Line %d of your Dockerfile is longer than %d KiB, so it cannot be read. Split it over several lines, each ending with %s.", n, MaxDockerfileLine>>10, escape)
		}
		trimmed := strings.TrimSpace(line)
		if directives {
			if m := directiveRe.FindStringSubmatch(trimmed); m != nil {
				if strings.EqualFold(m[1], "escape") && (m[2] == "`" || m[2] == `\`) {
					escape = m[2]
				}
				continue
			}
			directives = false
		}
		if text.Len() == 0 {
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			start = n
		} else if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue // an empty or comment line inside a continued instruction
		}
		if body, more := strings.CutSuffix(trimmed, escape); more {
			text.WriteString(body + " ")
			continue
		}
		text.WriteString(trimmed)
		flush()
	}
	flush()
	return stages, nil
}

// fromArgs are FROM's arguments without its flags (--platform=...).
func fromArgs(args []string) []string {
	for len(args) > 0 && strings.HasPrefix(args[0], "--") {
		args = args[1:]
	}
	return args
}

// finalStage is the instructions the image the build makes has: its last
// stage's, after those of the earlier stages it is built FROM, in order.
// No stages: none.
func finalStage(data []byte) ([]dockerLine, error) {
	stages, err := parseDockerfile(data)
	if err != nil || len(stages) == 0 {
		return nil, err
	}
	return stageLines(stages, len(stages)-1), nil
}

// stageLines are stage i's instructions after those of the earlier stage
// it is built FROM, if any. A stage can only be built from an earlier
// one, so the walk ends.
func stageLines(stages []dockerStage, i int) []dockerLine {
	st := stages[i]
	for j := i - 1; j >= 0; j-- {
		if stages[j].name != "" && stages[j].name == st.base {
			return slices.Concat(stageLines(stages, j), st.lines)
		}
	}
	return st.lines
}
