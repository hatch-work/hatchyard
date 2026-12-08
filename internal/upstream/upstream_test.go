package upstream

import (
	"strings"
	"testing"
)

func TestCheckAcceptsGoodBlocks(t *testing.T) {
	for _, u := range []Update{
		{Watch: WatchGitHub, Repo: "louislam/uptime-kuma", Tag: `^v?(\d+\.\d+\.\d+)$`},
		{Watch: WatchRegistry, Tag: `^(17\.\d+)$`},
		{Watch: WatchGitHub, Repo: "go-gitea/gitea", Tag: `^v(\d+\.\d+\.\d+)$`, Images: []Image{
			{File: "values.yaml", Image: "docker.io/gitea/gitea", DigestTag: "{version}-rootless"},
		}},
		{Watch: WatchGitHub, Repo: "argoproj/argo-cd", Tag: `^v(\d+\.\d+\.\d+)$`, Chart: &Chart{AppVersion: "v{version}"}},
		{Watch: WatchGitHub, Repo: "jenkinsci/jenkins", Tag: `^jenkins-(\d+\.\d+\.\d+)$`, ImageTag: "{version}-lts-jdk21", Images: []Image{
			{File: "image/Dockerfile", Image: "docker.io/jenkins/jenkins"},
		}},
	} {
		if ps := Check(&u); len(ps) > 0 {
			t.Errorf("%+v: unexpected problems %v", u, ps)
		}
	}
}

func TestCheckRefusesBadBlocks(t *testing.T) {
	good := func() Update {
		return Update{Watch: WatchGitHub, Repo: "a/b", Tag: `^v(\d+\.\d+\.\d+)$`}
	}
	cases := []struct {
		name string
		edit func(*Update)
		want string
	}{
		{"no watch", func(u *Update) { u.Watch = "" }, "watch is required"},
		{"unknown watch", func(u *Update) { u.Watch = "rss" }, `watch "rss" is not known`},
		{"no repo", func(u *Update) { u.Repo = "" }, "repo is required"},
		{"bad repo", func(u *Update) { u.Repo = "https://github.com/a/b" }, "is not a GitHub project"},
		{"dot repo", func(u *Update) { u.Repo = "a/.." }, "is not a GitHub project"},
		{"repo with registry", func(u *Update) { u.Watch = WatchRegistry }, "repo is only for watch: github-releases"},
		{"no tag", func(u *Update) { u.Tag = "" }, "tag is required"},
		{"unanchored", func(u *Update) { u.Tag = `v(\d+)` }, "must start with ^ and end with $"},
		{"bad regexp", func(u *Update) { u.Tag = `^v(\d+$` }, "not a pattern Go can read"},
		{"no group", func(u *Update) { u.Tag = `^v\d+$` }, "needs a group"},
		{"image_tag without version", func(u *Update) { u.ImageTag = "latest" }, "must hold {version}"},
		{"image_tag bad chars", func(u *Update) { u.ImageTag = "v{version}/x" }, "does not make an image tag"},
		{"no file", func(u *Update) { u.Images = []Image{{Image: "docker.io/a/b"}} }, "file is required"},
		{"escaping file", func(u *Update) { u.Images = []Image{{File: "../x.yaml", Image: "docker.io/a/b"}} }, "plain path inside"},
		{"absolute file", func(u *Update) { u.Images = []Image{{File: "/etc/x", Image: "docker.io/a/b"}} }, "plain path inside"},
		{"backslash file", func(u *Update) { u.Images = []Image{{File: `a\b`, Image: "docker.io/a/b"}} }, "plain path inside"},
		{"image with tag", func(u *Update) { u.Images = []Image{{File: "v.yaml", Image: "docker.io/a/b:1"}} }, "must not hold a tag"},
		{"image without registry", func(u *Update) { u.Images = []Image{{File: "v.yaml", Image: "gitea/gitea"}} }, "must start with its registry"},
		{"short official image", func(u *Update) { u.Images = []Image{{File: "v.yaml", Image: "docker.io/postgres"}} }, "docker.io/library/postgres"},
		{"twice", func(u *Update) {
			u.Images = []Image{{File: "v.yaml", Image: "docker.io/a/b"}, {File: "v.yaml", Image: "docker.io/a/b"}}
		}, "listed twice"},
		{"too many", func(u *Update) {
			for i := range MaxImages + 1 {
				u.Images = append(u.Images, Image{File: "f" + string(rune('a'+i)), Image: "docker.io/a/b"})
			}
		}, "at most 8"},
		{"bad digest_tag", func(u *Update) { u.Images = []Image{{File: "v.yaml", Image: "docker.io/a/b", DigestTag: "x"}} }, "digest_tag"},
		{"chart without version", func(u *Update) { u.Chart = &Chart{AppVersion: "v1"} }, "chart app_version must hold"},
	}
	for _, c := range cases {
		u := good()
		c.edit(&u)
		ps := Check(&u)
		var msgs []string
		for _, p := range ps {
			msgs = append(msgs, p.Msg)
		}
		if !strings.Contains(strings.Join(msgs, "\n"), c.want) {
			t.Errorf("%s: want a problem containing %q, got %q", c.name, c.want, msgs)
		}
	}
}

func TestVersionOfAndTagFor(t *testing.T) {
	u := Update{Tag: `^jenkins-(\d+\.\d+\.\d+)$`}
	re, err := u.Pattern()
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := VersionOf(re, "jenkins-2.580.3"); !ok || v != "2.580.3" {
		t.Errorf("got %q %v", v, ok)
	}
	if _, ok := VersionOf(re, "jenkins-2.581"); ok {
		t.Error("a weekly release matched the LTS pattern")
	}
	if got := TagFor("", "1.2.3"); got != "1.2.3" {
		t.Errorf("TagFor default: %q", got)
	}
	if got := TagFor("v{version}-rootless", "1.2.3"); got != "v1.2.3-rootless" {
		t.Errorf("TagFor: %q", got)
	}
}
