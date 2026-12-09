package builds

// The repository's .hatchyard/pipeline.yaml, read strictly: the rules of
// the Jenkins image's pipeline.py (bundles/jenkins/image/build/pipeline.py),
// in Go. The file is a tiny subset of YAML (scalars and one list of
// components); anything else, and every unknown key, is refused. Nothing
// from the repository is run.

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// PipelineFile is where a repository configures its builds.
const PipelineFile = ".hatchyard/pipeline.yaml"

const (
	maxComponents     = 5
	maxPipelineFile   = 64 << 10
	defaultDockerfile = "Dockerfile"
	defaultContext    = "."
	onPushBuild       = "build+scan+deploy"
	onPushAuditOnly   = "audit-only"
)

var (
	topKeys       = []string{"components", "context", "dockerfile", "on_push"}
	componentKeys = []string{"context", "dockerfile", "name"}
	keyRe         = regexp.MustCompile(`^[a-z_]+$`)
	componentRe   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	pathRe        = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	commentRe     = regexp.MustCompile(`\s+#`)
)

// Target is one image a commit builds: a component (or "" for a
// repository with one image) with its Dockerfile and context, both from
// the repository root.
type Target struct {
	Component  string
	Dockerfile string
	Context    string
}

type pipelineConfig struct {
	top        map[string]string
	components []map[string]string
	hasList    bool
}

type refused struct{ msg string }

func (r refused) Error() string { return r.msg }

func refuse(format string, args ...any) error { return refused{fmt.Sprintf(format, args...)} }

func scalar(raw, where string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", refuse("%s: a value is missing", where)
	}
	if v[0] == '\'' || v[0] == '"' {
		q := v[0]
		if len(v) < 2 || v[len(v)-1] != q || strings.IndexByte(v[1:len(v)-1], q) >= 0 {
			return "", refuse("%s: a quoted value must be closed and hold no quote", where)
		}
		return v[1 : len(v)-1], nil
	}
	v = strings.TrimSpace(commentRe.Split(v, 2)[0])
	if v == "" || strings.ContainsRune("{}[]&*!|>%@`#,?", rune(v[0])) {
		return "", refuse("%s: only plain or quoted text is allowed", where)
	}
	return v, nil
}

func keyValue(body string, allowed []string, where string) (string, string, error) {
	key, rest, ok := strings.Cut(body, ":")
	if !ok || !keyRe.MatchString(key) {
		return "", "", refuse("%s: expected key: value", where)
	}
	if key == "app" {
		return "", "", refuse("%s: app is not configurable; the application is always <org>-<repo>[-<component>]", where)
	}
	if !slices.Contains(allowed, key) {
		return "", "", refuse("%s: unknown key %q (allowed: %s)", where, key, strings.Join(allowed, ", "))
	}
	return key, rest, nil
}

func parsePipeline(text string) (pipelineConfig, error) {
	cfg := pipelineConfig{top: map[string]string{}}
	var cur map[string]string
	inList := false
	for n, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		where := fmt.Sprintf("%s line %d", PipelineFile, n+1)
		if strings.Contains(line, "\t") {
			return cfg, refuse("%s: tabs are not allowed", where)
		}
		body := strings.TrimSpace(line)
		if body == "" || strings.HasPrefix(body, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 0 {
			key, rest, err := keyValue(body, topKeys, where)
			if err != nil {
				return cfg, err
			}
			if _, dup := cfg.top[key]; dup || (key == "components" && cfg.hasList) {
				return cfg, refuse("%s: %s is given twice", where, key)
			}
			if key == "components" {
				if strings.TrimSpace(strings.SplitN(rest, "#", 2)[0]) != "" {
					return cfg, refuse("%s: components is a list; put its items on the lines below", where)
				}
				cfg.hasList, inList, cur = true, true, nil
				continue
			}
			v, err := scalar(rest, where)
			if err != nil {
				return cfg, err
			}
			cfg.top[key], inList, cur = v, false, nil
			continue
		}
		if !inList {
			return cfg, refuse("%s: unexpected indented line", where)
		}
		if strings.HasPrefix(body, "- ") {
			cur = map[string]string{}
			cfg.components = append(cfg.components, cur)
			body = strings.TrimSpace(body[2:])
		} else if cur == nil {
			return cfg, refuse("%s: a component starts with '- '", where)
		}
		key, rest, err := keyValue(body, componentKeys, where)
		if err != nil {
			return cfg, err
		}
		if _, dup := cur[key]; dup {
			return cfg, refuse("%s: %s is given twice", where, key)
		}
		v, err := scalar(rest, where)
		if err != nil {
			return cfg, err
		}
		cur[key] = v
	}
	return cfg, nil
}

func checkPath(value, label string) error {
	if value == "" || !pathRe.MatchString(value) || len(value) > 255 {
		return refuse("%s %q: use a relative path of letters, digits, . _ - /", label, value)
	}
	if strings.HasPrefix(value, "/") {
		return refuse("%s %q must be relative to the repository, not absolute", label, value)
	}
	if slices.Contains(strings.Split(value, "/"), "..") {
		return refuse("%s %q must not contain ..", label, value)
	}
	return nil
}

func or(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// PlanPush is what a push of the commit builds, from the file's text (""
// when the repository has none): one Target per image, or none for
// on_push: audit-only. Whether the paths exist is checked by the clone,
// against the commit itself.
func PlanPush(text string) ([]Target, error) {
	if len(text) > maxPipelineFile {
		return nil, refuse("%s is larger than %d KiB", PipelineFile, maxPipelineFile>>10)
	}
	cfg, err := parsePipeline(text)
	if err != nil {
		return nil, err
	}
	switch on := or(cfg.top["on_push"], onPushBuild); on {
	case onPushBuild:
	case onPushAuditOnly:
		return nil, nil
	default:
		return nil, refuse("on_push %q must be one of: %s, %s", on, onPushBuild, onPushAuditOnly)
	}
	return targets(cfg)
}

func targets(cfg pipelineConfig) ([]Target, error) {
	var out []Target
	if !cfg.hasList {
		out = []Target{{Dockerfile: or(cfg.top["dockerfile"], defaultDockerfile), Context: or(cfg.top["context"], defaultContext)}}
	} else {
		if _, ok := cfg.top["dockerfile"]; ok {
			return nil, refuse("give either dockerfile/context or components, not both")
		}
		if _, ok := cfg.top["context"]; ok {
			return nil, refuse("give either dockerfile/context or components, not both")
		}
		if len(cfg.components) == 0 {
			return nil, refuse("components is empty")
		}
		if len(cfg.components) > maxComponents {
			return nil, refuse("at most %d components, got %d", maxComponents, len(cfg.components))
		}
		seen := map[string]bool{}
		multi := len(cfg.components) > 1
		for _, c := range cfg.components {
			name := c["name"]
			if !componentRe.MatchString(name) || len(name) > 30 {
				return nil, refuse("component name %q must be lower-case letters, digits and -, at most 30", name)
			}
			if seen[name] {
				return nil, refuse("component %q is listed twice", name)
			}
			seen[name] = true
			t := Target{Dockerfile: or(c["dockerfile"], defaultDockerfile), Context: or(c["context"], defaultContext)}
			if multi {
				t.Component = name
			}
			out = append(out, t)
		}
	}
	for _, t := range out {
		if err := checkPath(t.Dockerfile, "dockerfile"); err != nil {
			return nil, err
		}
		if err := checkPath(t.Context, "context"); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// PlanManual is what a build started by hand builds: what was passed wins
// over the file, even when it spells the default; on_push is not read.
// With a component, only that component of the file is built.
func PlanManual(text, component, dockerfile, contextDir string) ([]Target, error) {
	if len(text) > maxPipelineFile {
		return nil, refuse("%s is larger than %d KiB", PipelineFile, maxPipelineFile>>10)
	}
	cfg, err := parsePipeline(text)
	if err != nil {
		return nil, err
	}
	if component != "" && !componentRe.MatchString(component) {
		return nil, refuse("component %q must be lower-case letters, digits and -", component)
	}
	if dockerfile != "" || contextDir != "" {
		t := Target{Component: component, Dockerfile: dockerfile, Context: contextDir}
		if !cfg.hasList {
			t.Dockerfile = or(t.Dockerfile, or(cfg.top["dockerfile"], defaultDockerfile))
			t.Context = or(t.Context, or(cfg.top["context"], defaultContext))
		} else {
			t.Dockerfile, t.Context = or(t.Dockerfile, defaultDockerfile), or(t.Context, defaultContext)
		}
		if err := checkPath(t.Dockerfile, "dockerfile"); err != nil {
			return nil, err
		}
		if err := checkPath(t.Context, "context"); err != nil {
			return nil, err
		}
		return []Target{t}, nil
	}
	all, err := targets(cfg)
	if err != nil {
		return nil, err
	}
	if component == "" {
		return all, nil
	}
	for _, t := range all {
		if t.Component == component {
			return []Target{t}, nil
		}
	}
	return nil, refuse("%s has no component %q", PipelineFile, component)
}
