package templates_test

import (
	"io/fs"
	"strings"
	"testing"

	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// The website's Dockerfile, which a copied repository without one gets,
// never serves the build and deploy files, whatever the repository's own
// .dockerignore says: the image copies the site out of a stage that
// removed them.
func TestWebsiteDockerfileServesNoBuildFiles(t *testing.T) {
	data, err := fs.ReadFile(templatesfs.FS, "website/starter/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	var rm []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "RUN rm -rf ") {
			rm = strings.Fields(strings.TrimPrefix(line, "RUN rm -rf "))
		}
	}
	for _, p := range []string{"/site/.git", "/site/.dockerignore", "/site/.hatchyard", "/site/Dockerfile", "/site/deploy"} {
		found := false
		for _, r := range rm {
			found = found || r == p
		}
		if !found {
			t.Errorf("the site stage keeps %s", p)
		}
	}
	df := string(data)
	if !strings.Contains(df, "COPY --from=site /site/ /usr/share/nginx/html/") || strings.Contains(df, "COPY . /usr/share/nginx/html/") {
		t.Fatalf("the image copies the repository as it is:\n%s", df)
	}
}
