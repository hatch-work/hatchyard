package templates

// What an install learns from the team's own code before it runs: the
// port a component listens on when its template leaves expose.port out
// (source.own_dockerfile), read from the input that gives it or from the
// Dockerfile's EXPOSE, and whether the Dockerfile asks to run as root.
// Hatchyard reads the Dockerfile only; it never looks at the code's
// language, and builds the Dockerfile as it is.

import (
	"fmt"
	"path"
	"slices"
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
	// thenServerText follows NeedsDockerfileText for a template that
	// serves a website as files: where the app goes once it has one.
	thenServerText = " Then install it with the %s template, which builds your Dockerfile and runs your server."
	// renameDockerfileText refuses a Dockerfile whose name is in another
	// case: builds look for Dockerfile exactly.
	renameDockerfileText = "Rename %s to " + DockerfileName + ", with a capital D."
	// noDockerfileText refuses code without a Dockerfile for a template
	// that builds the team's own (source.own_dockerfile).
	noDockerfileText = "The %s template builds the Dockerfile at the top of your code, and there is none. Add a Dockerfile that starts your server, or ask Hatch to write one."
	// serverNotSiteText refuses a server app with its Dockerfile for a
	// template that serves a website as files (source.static_site).
	serverNotSiteText = "This is an app that runs on a server, not a website: it has %s, and a Dockerfile. Install it with the %s template, which builds your Dockerfile and runs your server."
	// needsCodeText refuses an install of a source.own_dockerfile
	// template that brings no code.
	needsCodeText = "The %s template builds your own code: send its files, or give %s, the https address of its public Git repository."
	// rootUserText refuses a Dockerfile that switches to root. The pod's
	// runAsUser is what keeps the app from running as root; this tells
	// the team before the build that their image expects it.
	rootUserText = "Your Dockerfile switches to USER %s, but apps here never run as root: they run as %s, with no extra privileges. Remove that line, and keep what your server writes under /tmp or in folders that user owns."
	// portInputText ends a refusal of a port that is not known, for a
	// template that takes the port as an input.
	portInputText = " or give the input %s"
	// The refusals of an EXPOSE.
	exposeVariableText = "Your Dockerfile's EXPOSE %s uses a variable, so the port is not known before the build. Write the port as a number, such as EXPOSE %d%s."
	exposeNotPortText  = "Your Dockerfile's EXPOSE %s is not a port: write a number from %d to %d, such as EXPOSE %d%s."
	exposeLowText      = "Your Dockerfile EXPOSEs port %d, but apps here never run as root, and only root can listen below %d. Make your server listen on a port from %d up, such as %d, and EXPOSE that port."
)

// portInputHint is what to add to a port refusal when the template takes
// the port as an input.
func portInputHint(input string) string {
	if input == "" {
		return ""
	}
	return fmt.Sprintf(portInputText, input)
}

// ExposedPort is the first TCP port the image the Dockerfile builds
// EXPOSEs (its last stage, after the stage it is built FROM), DefaultPort
// when it EXPOSEs none (or only UDP ports), or a plain refusal of an
// EXPOSE that cannot be read before the build (a variable, not a number)
// or of a port below MinPort. input, when not empty, is the input that
// can give the port instead, named in the refusal.
func ExposedPort(dockerfile []byte, input string) (int, error) {
	hint := portInputHint(input)
	lines, err := finalStage(dockerfile)
	if err != nil {
		return 0, err
	}
	for _, in := range lines {
		if in.cmd != "EXPOSE" {
			continue
		}
		for _, a := range in.args {
			port, proto, _ := strings.Cut(a, "/")
			if strings.EqualFold(proto, "udp") {
				continue
			}
			if strings.Contains(a, "$") {
				return 0, refuseCode(exposeVariableText, a, DefaultPort, hint)
			}
			first, _, _ := strings.Cut(port, "-") // a range: its first port
			p, err := strconv.Atoi(first)
			switch {
			case err != nil || p < 1 || p > MaxPort || proto != "" && !strings.EqualFold(proto, "tcp"):
				return 0, refuseCode(exposeNotPortText, a, MinPort, MaxPort, DefaultPort, hint)
			case p < MinPort:
				return 0, refuseCode(exposeLowText, p, MinPort, MinPort, DefaultPort)
			}
			return p, nil
		}
	}
	return DefaultPort, nil
}

// RootUser is the user the image the Dockerfile builds ends with when it
// is root (root, or uid 0 written any way: 0, 00), with or without a
// group; "" otherwise. A user given by a variable cannot be told and is
// not reported.
func RootUser(dockerfile []byte) (string, error) {
	lines, err := finalStage(dockerfile)
	if err != nil {
		return "", err
	}
	user := ""
	for _, in := range lines {
		if in.cmd == "USER" && len(in.args) > 0 {
			user = in.args[0]
		}
	}
	name, _, _ := strings.Cut(user, ":")
	if uid, err := strconv.ParseUint(name, 10, 64); name == "root" || err == nil && uid == 0 {
		return user, nil
	}
	return "", nil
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
			if df == DockerfileName {
				if err := refuseMisnamed(r); err != nil {
					return nil, err
				}
			}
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
//   - a Dockerfile named in another case (dockerfile), for every template:
//     builds look for Dockerfile exactly;
//   - code that runs on a server (ServerShape) without a Dockerfile, for
//     every template: NeedsDockerfileText, and for a template that serves
//     a website as files, where to install it once it has one;
//   - code without a Dockerfile, for a template that builds the team's own
//     (source.own_dockerfile);
//   - a server app with its Dockerfile, for a template that serves a
//     website as files (source.static_site): its server_template runs it;
//   - a Dockerfile that switches to root, for a template that builds the
//     team's own: the pod runs as its own user whatever the image says
//     (run.user, runAsNonRoot), so this tells the team before the build.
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
	if !hasDockerfile && t.buildsRootDockerfile() {
		if err := refuseMisnamed(r); err != nil {
			return err
		}
	}
	found, err := ServerShape(r)
	if err != nil {
		return err
	}
	site := t.Source.StaticSite
	switch {
	case found != "" && !hasDockerfile && site != nil:
		return refuseCode(NeedsDockerfileText+thenServerText, site.ServerTemplate)
	case found != "" && !hasDockerfile:
		return &CodeRefusal{Msg: NeedsDockerfileText}
	case t.OwnDockerfile() && !hasDockerfile:
		return refuseCode(noDockerfileText, t.Name)
	case site != nil && found != "":
		return refuseCode(serverNotSiteText, found, site.ServerTemplate)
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
		u, err := RootUser(data)
		if err != nil {
			return err
		}
		if u != "" {
			uid := "a user that is not root"
			if c.Run != nil && c.Run.User != nil {
				uid = "user " + strconv.FormatInt(*c.Run.User, 10)
			}
			return refuseCode(rootUserText, u, uid)
		}
	}
	return nil
}

// buildsRootDockerfile reports whether a built component of the template
// builds the Dockerfile at the top of the repository (DockerfileName),
// the one a misnamed dockerfile would have been.
func (t *Template) buildsRootDockerfile() bool {
	return slices.ContainsFunc(t.builtComponents(), func(c Component) bool { return dockerfileOf(c) == DockerfileName })
}

// refuseMisnamed refuses a top-level Dockerfile named in another case;
// callers ask only when there is no Dockerfile spelt right.
func refuseMisnamed(r RepoFiles) error {
	n, err := r.Misnamed(DockerfileName)
	if err != nil || n == "" {
		return err
	}
	return refuseCode(renameDockerfileText, n)
}
