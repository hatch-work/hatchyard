package upload

import "testing"

func TestIgnored(t *testing.T) {
	for p, want := range map[string]bool{
		".git/config": true, "site/node_modules/x/y.js": true, "__MACOSX/._a": true, "img/.DS_Store": true,
		"index.html": false, "git/config": false, "my.git/x": false, "node_modules_x/a": false,
	} {
		if Ignored(p) != want {
			t.Errorf("Ignored(%q) = %v", p, !want)
		}
	}
}
