// Package upstream is the optional update: block of a recipe.yaml,
// template.yaml or bundle hatchyard.yaml: where the upstream project
// publishes its releases, which tags count as releases, and which pinned
// images to move when a new one comes out. The update bot, hatchyard catalog
// bump, reads it (docs/catalog-updates.md, catalog spec section 6.1).
//
// Check validates the block's fields; the manifest parsers add the rules
// that depend on the kind of entry.
package upstream

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Where releases come from.
const (
	WatchGitHub   = "github-releases"
	WatchRegistry = "registry-tags"
)

// Placeholder is the only placeholder a tag template may hold.
const Placeholder = "{version}"

// MaxImages is how many images one entry may move.
const MaxImages = 8

// Update is the update: block.
type Update struct {
	// Watch is where upstream releases come from: github-releases (the
	// releases of Repo) or registry-tags (the tags of the first image).
	Watch string `yaml:"watch"`
	// Repo is owner/name on GitHub, for github-releases only.
	Repo string `yaml:"repo"`
	// Tag is a regular expression a release tag must match, from ^ to $.
	// Its first group is the version, such as '^v?(\d+\.\d+\.\d+)$'.
	Tag string `yaml:"tag"`
	// ImageTag is how a version maps to an image tag; default {version}.
	ImageTag string `yaml:"image_tag"`
	// Images are the pinned images to move. A recipe that leaves it out
	// moves its own source.image in recipe.yaml.
	Images []Image `yaml:"images"`
	// Chart, for a bundle installed with Helm, moves install.helm.version
	// to the newest chart that ships the new version.
	Chart *Chart `yaml:"chart"`
}

// Image is one pinned image the bot moves.
type Image struct {
	// File is where the image is pinned, relative to the entry's folder,
	// such as values.yaml or image/Dockerfile.
	File string `yaml:"file"`
	// Image is the registry and repository, without a tag, such as
	// docker.io/library/postgres.
	Image string `yaml:"image"`
	// Tag is the tag as written in File; default the block's image_tag.
	Tag string `yaml:"tag"`
	// DigestTag is the tag whose digest is pinned, when the program pulls
	// a different tag than the file writes (a Helm chart that adds
	// -rootless, say); default Tag.
	DigestTag string `yaml:"digest_tag"`
}

// Chart says which chart version ships an upstream version.
type Chart struct {
	// AppVersion is the chart's appVersion for a version; default
	// {version}. Argo charts write v{version}.
	AppVersion string `yaml:"app_version"`
}

// Problem is one broken rule. Loc is the field below update:, such as
// ["images", "0", "file"].
type Problem struct {
	Loc []string
	Msg string
}

var (
	repoRe  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)
	tagRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	partRe  = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	hostRe  = regexp.MustCompile(`^[a-z0-9]+(?:[.-][a-z0-9]+)*\.[a-z]{2,}$`)
	sampleV = "1.2.3"
)

// TagFor is the tag template t with the version filled in; an empty
// template means {version}.
func TagFor(t, version string) string {
	if t == "" {
		t = Placeholder
	}
	return strings.ReplaceAll(t, Placeholder, version)
}

// VersionOf is the version a release tag stands for: the first group of
// the block's tag pattern re. ok is false when the tag does not match.
func VersionOf(re *regexp.Regexp, tag string) (string, bool) {
	m := re.FindStringSubmatch(tag)
	if len(m) < 2 || m[1] == "" {
		return "", false
	}
	return m[1], true
}

// Pattern compiles the block's tag pattern.
func (u *Update) Pattern() (*regexp.Regexp, error) {
	return regexp.Compile(u.Tag)
}

// Check validates the block.
func Check(u *Update) []Problem {
	var ps []Problem
	add := func(msg string, loc ...string) { ps = append(ps, Problem{Loc: loc, Msg: msg}) }
	switch u.Watch {
	case WatchGitHub:
		if u.Repo == "" {
			add("repo is required with watch: github-releases: the GitHub project as owner/name, such as louislam/uptime-kuma", "repo")
		} else if !repoRe.MatchString(u.Repo) || strings.HasSuffix(u.Repo, "/.") || strings.HasSuffix(u.Repo, "/..") {
			add(fmt.Sprintf("repo %q is not a GitHub project; write owner/name, such as louislam/uptime-kuma", u.Repo), "repo")
		}
	case WatchRegistry:
		if u.Repo != "" {
			add("repo is only for watch: github-releases; registry-tags reads the tags of the first image", "repo")
		}
	case "":
		add("watch is required: github-releases or registry-tags", "watch")
	default:
		add(fmt.Sprintf("watch %q is not known; use github-releases or registry-tags", u.Watch), "watch")
	}
	checkPattern(u.Tag, add)
	if u.ImageTag != "" {
		checkTagTemplate("image_tag", u.ImageTag, add, "image_tag")
	}
	if len(u.Images) > MaxImages {
		add(fmt.Sprintf("%d images; at most %d", len(u.Images), MaxImages), "images")
	}
	seen := map[string]bool{}
	for i, im := range u.Images {
		loc := func(f string) []string { return []string{"images", strconv.Itoa(i), f} }
		if msg := fileProblem(im.File); msg != "" {
			add("file "+msg, loc("file")...)
		}
		if msg := imageProblem(im.Image); msg != "" {
			add(msg, loc("image")...)
		}
		if im.Tag != "" {
			checkTagTemplate("tag", im.Tag, add, loc("tag")...)
		}
		if im.DigestTag != "" {
			checkTagTemplate("digest_tag", im.DigestTag, add, loc("digest_tag")...)
		}
		key := im.File + " " + im.Image
		if seen[key] {
			add(fmt.Sprintf("%s in %s is listed twice", im.Image, im.File), loc("image")...)
		}
		seen[key] = true
	}
	if u.Chart != nil && u.Chart.AppVersion != "" {
		if !strings.Contains(u.Chart.AppVersion, Placeholder) {
			add("chart app_version must hold {version}, such as v{version}", "chart", "app_version")
		} else if len(u.Chart.AppVersion) > 64 || strings.ContainsAny(u.Chart.AppVersion, " \t\r\n") {
			add("chart app_version must be one short word, such as v{version}", "chart", "app_version")
		}
	}
	return ps
}

func checkPattern(tag string, add func(string, ...string)) {
	if tag == "" {
		add(`tag is required: a pattern for release tags whose first group is the version, such as '^v?(\d+\.\d+\.\d+)$'`, "tag")
		return
	}
	if len(tag) > 200 {
		add("tag is longer than 200 characters", "tag")
		return
	}
	if !strings.HasPrefix(tag, "^") || !strings.HasSuffix(tag, "$") {
		add("tag must start with ^ and end with $, so it matches a whole tag and not part of one", "tag")
	}
	re, err := regexp.Compile(tag)
	if err != nil {
		add(fmt.Sprintf("tag is not a pattern Go can read: %s", strings.TrimPrefix(err.Error(), "error parsing regexp: ")), "tag")
		return
	}
	if re.NumSubexp() < 1 {
		add(`tag needs a group, in brackets, around the version, such as '^v?(\d+\.\d+\.\d+)$'`, "tag")
	}
}

func checkTagTemplate(field, t string, add func(string, ...string), loc ...string) {
	if !strings.Contains(t, Placeholder) {
		add(fmt.Sprintf("%s %q must hold {version}, such as v{version} or {version}-alpine", field, t), loc...)
		return
	}
	if !tagRe.MatchString(TagFor(t, sampleV)) {
		add(fmt.Sprintf("%s %q does not make an image tag: letters, digits, '.', '_' and '-' only, at most 128", field, t), loc...)
	}
}

func fileProblem(f string) string {
	switch {
	case f == "":
		return "is required: where the image is pinned, relative to the entry's folder"
	case len(f) > 200:
		return "is longer than 200 characters"
	case strings.Contains(f, `\`) || path.IsAbs(f) || path.Clean(f) != f || f == "." || strings.HasPrefix(f, "../") || f == "..":
		return fmt.Sprintf("%q must be a plain path inside the entry's folder, such as values.yaml or image/Dockerfile", f)
	}
	return ""
}

func imageProblem(image string) string {
	if image == "" {
		return "image is required: the registry and repository, such as docker.io/library/postgres"
	}
	if strings.ContainsAny(image, "@:") {
		return fmt.Sprintf("image %q must not hold a tag or digest; write only the registry and repository, such as docker.io/library/postgres", image)
	}
	host, repo, ok := strings.Cut(image, "/")
	if !ok || !hostRe.MatchString(host) {
		return fmt.Sprintf("image %q must start with its registry, such as docker.io/library/postgres or ghcr.io/owner/app", image)
	}
	for _, part := range strings.Split(repo, "/") {
		if !partRe.MatchString(part) {
			return fmt.Sprintf("image %q is not a repository name", image)
		}
	}
	if host == "docker.io" && !strings.Contains(repo, "/") {
		return fmt.Sprintf("image %q: write official Docker Hub images in full, such as docker.io/library/%s", image, repo)
	}
	return ""
}
