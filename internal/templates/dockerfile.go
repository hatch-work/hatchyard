package templates

// Reading the team's Dockerfile, as far as an install needs it: the
// instructions of the stage the build makes the image of, with what that
// stage inherits from an earlier stage it is built FROM. Continued lines
// are joined (with the escape character the file chooses), empty and
// comment lines inside them skipped, and heredoc bodies (RUN <<EOF ...
// EOF) skipped, as BuildKit reads them.

import (
	"bufio"
	"bytes"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// MaxDockerfileLine is the longest line of a Dockerfile Hatchyard reads.
const MaxDockerfileLine = 64 << 10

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

// heredocRe finds a heredoc's start in an instruction: <<EOF, <<-EOF,
// <<"EOF" or <<'EOF'.
var heredocRe = regexp.MustCompile(`<<(-?)(["']?)([A-Za-z_][A-Za-z0-9_]*)(["']?)`)

// directiveRe is a parser directive at the top of a Dockerfile.
var directiveRe = regexp.MustCompile(`^#\s*([a-zA-Z][a-zA-Z0-9_-]*)\s*=\s*(.*?)\s*$`)

// heredoc is a heredoc body still to skip: its delimiter, and whether
// leading tabs are stripped before comparing (<<-).
type heredoc struct {
	delim string
	tabs  bool
}

// parseDockerfile reads a Dockerfile into its stages. A line longer than
// MaxDockerfileLine is refused in a plain sentence.
func parseDockerfile(data []byte) ([]dockerStage, error) {
	var stages []dockerStage
	cur := &dockerStage{} // instructions before the first FROM (ARG)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), MaxDockerfileLine)
	escape := `\`
	directives := true // parser directives come first, before anything else
	var pending []heredoc
	n, start := 0, 0
	var text strings.Builder
	flush := func() {
		raw := text.String()
		text.Reset()
		for _, m := range heredocRe.FindAllStringSubmatch(raw, -1) {
			if m[2] == m[4] {
				pending = append(pending, heredoc{delim: m[3], tabs: m[1] == "-"})
			}
		}
		f := strings.Fields(raw)
		if len(f) == 0 {
			return
		}
		cmd := strings.ToUpper(f[0])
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
	for sc.Scan() {
		n++
		line := sc.Text()
		if len(pending) > 0 { // a heredoc's body: not instructions
			body := line
			if pending[0].tabs {
				body = strings.TrimLeft(body, "\t")
			}
			if body == pending[0].delim {
				pending = pending[1:]
			}
			continue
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
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, refuseCode("Line %d of your Dockerfile is longer than %d KiB, so it cannot be read. Split it over several lines, each ending with %s.", n+1, MaxDockerfileLine>>10, escape)
		}
		return nil, err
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
