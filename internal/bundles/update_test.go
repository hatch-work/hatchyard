package bundles

import (
	"strings"
	"testing"
)

func TestUpdateBlock(t *testing.T) {
	good := validManifest + "update:\n  watch: github-releases\n  repo: go-gitea/gitea\n  tag: '^v(\\d+\\.\\d+\\.\\d+)$'\n  images:\n    - { file: values.yaml, image: docker.io/gitea/gitea, digest_tag: '{version}-rootless' }\n"
	m, err := Parse("gitea/hatchyard.yaml", []byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if m.Update == nil || len(m.Update.Images) != 1 {
		t.Fatalf("update not read: %+v", m.Update)
	}
	cases := []struct{ name, block, want string }{
		{"nothing to move", "update:\n  watch: github-releases\n  repo: a/b\n  tag: '^(\\d+)$'\n", "update needs images"},
		{"registry tags without images", "update:\n  watch: registry-tags\n  tag: '^(\\d+)$'\n  chart: {}\n", "registry-tags reads the tags of the first image"},
		{"unknown field", "update:\n  watch: github-releases\n  repo: a/b\n  tag: '^(\\d+)$'\n  chart: { name: x }\n", "name"},
		{"bad watch", "update:\n  watch: rss\n  tag: '^(\\d+)$'\n  chart: {}\n", "watch"},
	}
	for _, c := range cases {
		vs := parseViolations(t, "gitea/hatchyard.yaml", validManifest+c.block)
		if !strings.Contains(vs.Error(), c.want) {
			t.Errorf("%s: want %q in %v", c.name, c.want, vs)
		}
	}
}
