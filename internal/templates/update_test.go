package templates_test

import (
	"strings"
	"testing"
)

func TestUpdateBlock(t *testing.T) {
	block := "update:\n  watch: registry-tags\n  tag: '^(\\d+\\.\\d+)-slim$'\n  image_tag: '{version}-slim'\n  images:\n    - { file: starter/Dockerfile, image: docker.io/library/python }\n"
	tp, vs := parse(t, base+block)
	if vs != nil {
		t.Fatal(vs)
	}
	if tp.Update == nil || tp.Update.Images[0].File != "starter/Dockerfile" {
		t.Fatalf("update not read: %+v", tp.Update)
	}
	cases := []struct{ name, block, want string }{
		{"no images", "update:\n  watch: registry-tags\n  tag: '^(\\d+)$'\n", "update needs images"},
		{"unknown field", "update:\n  watch: registry-tags\n  tag: '^(\\d+)$'\n  every: day\n", "every"},
		{"escaping file", "update:\n  watch: registry-tags\n  tag: '^(\\d+)$'\n  images: [{ file: ../x, image: docker.io/library/python }]\n", "plain path inside"},
	}
	for _, c := range cases {
		_, vs := parse(t, base+c.block)
		if vs == nil || !strings.Contains(vs.Error(), c.want) {
			t.Errorf("%s: want %q in %v", c.name, c.want, vs)
		}
	}
}
