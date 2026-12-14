package templates

// What an install learns from the team's own code before it runs: the
// port a component listens on when its template leaves expose.port out
// (source.own_dockerfile), read from the input that gives it or from the
// Dockerfile's EXPOSE, and whether the Dockerfile asks to run as root.
// Hatchyard reads the Dockerfile only; it never looks at the code's
// language, and builds the Dockerfile as it is.

import (
	"bufio"
	"bytes"
	"fmt"
	"path"
	"strconv"
	"strings"
)

// The ports a built component may listen on: from MinPort, since nothing
// runs as root and only root can listen below it, to MaxPort.
const (
	MinPort = 1024
	MaxPort = 65535
)

// DefaultPort is the port of a component whose port comes from the team's
// code (Expose.FromCode) when its Dockerfile EXPOSEs no TCP port and no
// input gives one. PortEnv is the variable that tells the app the port it
// is served on: the template's own <component>-env sets it for every
// exposed component of a template that builds the team's own Dockerfile,
// so a server that listens on $PORT just works.
const (
	DefaultPort = 8080
	PortEnv     = "PORT"
)

// CodeRefusal is code that cannot be installed or uploaded, in a plain
// sentence that says what to do.
type CodeRefusal struct{ Msg string }

func (e *CodeRefusal) Error() string { return e.Msg }

func refuseCode(format string, args ...any) error {
	return &CodeRefusal{Msg: fmt.Sprintf(format, args...)}
}

// The refusals of the team's code, in one place.
const (
	// NeedsDockerfileText refuses code that runs on a server and has no
	// Dockerfile, for every template.
	NeedsDockerfileText = "This is an app that runs on a server. Add a Dockerfile that starts it, or ask Hatch to write one."
	// noDockerfileText refuses code without a Dockerfile for a template
	// that builds the team's own (source.own_dockerfile).
	noDockerfileText = "The %s template builds the Dockerfile at the top of your code, and there is none. Add a Dockerfile that starts your server, or ask Hatch to write one."
	// serverNotSiteText refuses a server app with its Dockerfile for a
	// template that serves a website as files (source.static_site).
	serverNotSiteText = "This is an app that runs on a server, not a website: it has %s, and a Dockerfile. Install it with the %s template, which builds your Dockerfile and runs your server."
	// needsCodeText refuses an install of a source.own_dockerfile
	// template that brings no code.
	needsCodeText = "The %s template builds your own code: send its files, or give %s, the https address of its public Git repository."
	// rootUserText refuses a Dockerfile that switches to root.
	rootUserText = "Your Dockerfile switches to USER %s, but apps here never run as root: they run as %s, with no extra privileges. Remove that line, and keep what your server writes under /tmp or in folders that user owns."
	// portInputText ends a refusal of a port that is not known, for a
	// template that takes the port as an input.
	portInputText = " or give the input %s"
)

// portInputHint is what to add to a port refusal when the template takes
// the port as an input.
func portInputHint(input string) string {
	if input == "" {
		return ""
	}
	return fmt.Sprintf(portInputText, input)
}

// dockerLine is one instruction of a Dockerfile: its upper-case command,
// its arguments and its first line.
type dockerLine struct {
	line int
	cmd  string
	args []string
}

// finalStage is the instructions of the Dockerfile's last stage, the one
// the build makes the image of, with continued lines joined.
func finalStage(data []byte) []dockerLine {
	var out []dockerLine
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), MaxFile)
	n, start := 0, 0
	var cur strings.Builder
	flush := func() {
		f := strings.Fields(cur.String())
		cur.Reset()
		if len(f) == 0 {
			return
		}
		cmd := strings.ToUpper(f[0])
		if cmd == "FROM" {
			out = out[:0]
		}
		out = append(out, dockerLine{line: start, cmd: cmd, args: f[1:]})
	}
	for sc.Scan() {
		n++
		text := strings.TrimSpace(sc.Text())
		if cur.Len() == 0 {
			if text == "" || strings.HasPrefix(text, "#") {
				continue
			}
			start = n
		} else if strings.HasPrefix(text, "#") {
			continue // a comment inside a continued instruction
		}
		if body, more := strings.CutSuffix(text, "\\"); more {
			cur.WriteString(body + " ")
			continue
		}
		cur.WriteString(text)
		flush()
	}
	flush()
	return out
}

// ExposedPort is the first TCP port the Dockerfile's last stage EXPOSEs,
// DefaultPort when it EXPOSEs none (or only UDP ports), or a plain
// refusal of an EXPOSE that cannot be read before the build (a variable,
// not a number) or of a port below MinPort. input, when not empty, is the
// input that can give the port instead, named in the refusal.
func ExposedPort(dockerfile []byte, input string) (int, error) {
	hint := portInputHint(input)
	for _, in := range finalStage(dockerfile) {
		if in.cmd != "EXPOSE" {
			continue
		}
		for _, a := range in.args {
			port, proto, _ := strings.Cut(a, "/")
			if strings.EqualFold(proto, "udp") {
				continue
			}
			if strings.Contains(a, "$") {
				return 0, refuseCode("Your Dockerfile's EXPOSE %s uses a variable, so the port is not known before the build. Write the port as a number, such as EXPOSE 8080%s.", a, hint)
			}
			if proto != "" && !strings.EqualFold(proto, "tcp") {
				return 0, refuseCode("Your Dockerfile's EXPOSE %s is not a port: write a number, such as EXPOSE 8080%s.", a, hint)
			}
			first, _, _ := strings.Cut(port, "-") // a range: its first port
			p, err := strconv.Atoi(first)
			switch {
			case err != nil || p < 1 || p > MaxPort:
				return 0, refuseCode("Your Dockerfile's EXPOSE %s is not a port: write a number from %d to %d, such as EXPOSE 8080%s.", a, MinPort, MaxPort, hint)
			case p < MinPort:
				return 0, refuseCode("Your Dockerfile EXPOSEs port %d, but apps here never run as root, and only root can listen below %d. Make your server listen on a port from %d up, such as 8080, and EXPOSE that port.", p, MinPort, MinPort)
			}
			return p, nil
		}
	}
	return DefaultPort, nil
}

// RootUser is the user the Dockerfile's last stage ends with when it is
// root (root or 0, with or without a group), "" otherwise. A user given
// by a variable cannot be told and is not reported.
func RootUser(dockerfile []byte) string {
	user := ""
	for _, in := range finalStage(dockerfile) {
		if in.cmd == "USER" && len(in.args) > 0 {
			user = in.args[0]
		}
	}
	name, _, _ := strings.Cut(user, ":")
	if name == "root" || name == "0" {
		return user
	}
	return ""
}

// InputPort reads a port given as the input name.
func InputPort(name, v string) (int, error) {
	p, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || p < MinPort || p > MaxPort {
		return 0, refuseCode("The input %s must be a number from %d to %d: the port your server listens on.", name, MinPort, MaxPort)
	}
	return p, nil
}

// dockerfileOf is the path of a built component's Dockerfile in the
// repository.
func dockerfileOf(c Component) string {
	return path.Clean(orDefault(c.Build.Dockerfile, DockerfileName))
}

// CodePorts are the ports of the components whose port comes from the
// team's code (Expose.FromCode), by component: the template input that
// gives it when inputs hold it, else the first TCP port the component's
// Dockerfile EXPOSEs, else DefaultPort. r is the code, nil when it cannot be read before
// the install runs (a repository copied by the install): then the input
// is needed. Its errors are CodeRefusals.
func (t *Template) CodePorts(r RepoFiles, inputs map[string]string) (map[string]int, error) {
	out := map[string]int{}
	for _, c := range t.builtComponents() {
		if !c.Expose.FromCode() {
			continue
		}
		in := c.Expose.PortInput
		if v := strings.TrimSpace(inputs[in]); in != "" && v != "" {
			p, err := InputPort(in, v)
			if err != nil {
				return nil, err
			}
			out[c.Name] = p
			continue
		}
		if r == nil {
			if in == "" {
				return nil, refuseCode("The %s template reads the port from your Dockerfile, which is copied only after the install starts: send your files instead of %s.", t.Name, SourceRepoInput)
			}
			return nil, refuseCode("The %s template copies your repository after the install starts, so it cannot read your Dockerfile's EXPOSE first: give the input %s, the port your server listens on.", t.Name, in)
		}
		df := dockerfileOf(c)
		ok, err := r.Has(df)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, refuseCode(noDockerfileText, t.Name)
		}
		data, err := r.Read(df)
		if err != nil {
			return nil, err
		}
		p, err := ExposedPort(data, in)
		if err != nil {
			return nil, err
		}
		out[c.Name] = p
	}
	return out, nil
}

// SetsPort reports whether the template's own env (<component>-env) sets
// PortEnv for c to the port it is served on: every exposed component of a
// template that builds the team's own Dockerfile. The team's Environment
// cannot set it then (WiredEnvNames).
func (t *Template) SetsPort(c Component) bool {
	return t.OwnDockerfile() && c.Built() && c.Expose != nil
}

// OwnDockerfile reports whether the template builds the Dockerfile of the
// code the team brings (source.own_dockerfile).
func (t *Template) OwnDockerfile() bool {
	return t.Source != nil && t.Source.OwnDockerfile
}

// RepoWords are how the catalog and the console name and describe a
// project template's repository, and how its code gets there.
type RepoWords struct {
	// Title and Note name and describe the repository as a part.
	Title, Note string
	// SetupTitle, SetupText and SetupLine say how the install fills it.
	SetupTitle, SetupText, SetupLine string
	// Image says what image runs, for a verified entry's security words.
	Image string
}

// VerifiedImageText is what a verified catalog entry runs: the project's
// own image, never a build of the team's own Dockerfile.
const VerifiedImageText = "It runs the project's own image, pinned by digest, as its own non-root user."

// RepoWords are the template's repository words: its starter's, or the
// team's own code's for a template that builds the team's Dockerfile.
func (t *Template) RepoWords() RepoWords {
	if t.OwnDockerfile() {
		return RepoWords{
			Title:      "Your repository",
			Note:       "Your code and its Dockerfile, in your Gitea. It is yours: every push is built with your Dockerfile, scanned and deployed.",
			SetupTitle: "Your code",
			SetupText:  "Install puts your code (your uploaded files, or a copy of your public Git repository) in a new repository in your Gitea, builds it with its own Dockerfile and deploys the first build. Every push after that is built, scanned and deployed.",
			SetupLine:  "Automatic: Hatchyard puts your code in your Gitea, builds it with your Dockerfile and deploys it.",
			Image:      "It runs the image your own Dockerfile builds, scanned before every release, never as root.",
		}
	}
	return RepoWords{
		Title:      "Starter repository",
		Note:       "The starter code, pushed to your Gitea. It is yours: edit it, and every push is built, scanned and deployed.",
		SetupTitle: "Starter code",
		SetupText:  "Install pushes the starter code to a new repository in your Gitea, sets up its build and deploy, and deploys the first build. Every push after that is built, scanned and deployed.",
		SetupLine:  "Automatic: Hatchyard pushes the starter code to your Gitea, builds it and deploys it.",
		Image:      VerifiedImageText,
	}
}

// NeedsCode is the refusal of an install of a template that builds the
// team's own Dockerfile and brings no code.
func (t *Template) NeedsCode() error {
	return refuseCode(needsCodeText, t.Name, SourceRepoInput)
}

// RefuseCode refuses the team's code (an upload, or a copied repository)
// for a template that takes it (TakesOwnRepo), with what to do; nil for
// code it takes and for every other template:
//
//   - code that runs on a server (ServerShape) without a Dockerfile, for
//     every template: NeedsDockerfileText;
//   - code without a Dockerfile, for a template that builds the team's own
//     (source.own_dockerfile);
//   - a server app with its Dockerfile, for a template that serves a
//     website as files (source.static_site): its server_template runs it;
//   - a Dockerfile that switches to root, for a template that builds the
//     team's own: the app never runs as root.
//
// Errors other than a CodeRefusal are the code's reads that failed.
func (t *Template) RefuseCode(r RepoFiles) error {
	if !t.TakesOwnRepo() {
		return nil
	}
	hasDockerfile, err := r.Has(DockerfileName)
	if err != nil {
		return err
	}
	found, err := ServerShape(r)
	if err != nil {
		return err
	}
	switch {
	case found != "" && !hasDockerfile:
		return &CodeRefusal{Msg: NeedsDockerfileText}
	case t.OwnDockerfile() && !hasDockerfile:
		return refuseCode(noDockerfileText, t.Name)
	case t.Source.StaticSite != nil && found != "":
		return refuseCode(serverNotSiteText, found, t.Source.StaticSite.ServerTemplate)
	}
	if !t.OwnDockerfile() {
		return nil
	}
	for _, c := range t.builtComponents() {
		df := dockerfileOf(c)
		ok, err := r.Has(df)
		if err != nil {
			return err
		}
		if !ok {
			return refuseCode(noDockerfileText, t.Name)
		}
		data, err := r.Read(df)
		if err != nil {
			return err
		}
		if u := RootUser(data); u != "" {
			uid := "a user that is not root"
			if c.Run != nil && c.Run.User != nil {
				uid = "user " + strconv.FormatInt(*c.Run.User, 10)
			}
			return refuseCode(rootUserText, u, uid)
		}
	}
	return nil
}
