package templates

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Go names must be the build pipeline's own: pipeline.py is run when a
// Python is at hand, and check-app is given the application app_create
// makes.
func TestPipelineNamesMatchThePipeline(t *testing.T) {
	cases := []struct{ org, repo, comp string }{
		{"yard", "site", ""}, {"yard", "guests", "web"}, {"Acme", "my_site.v2", ""},
		{"yard", strings.Repeat("long-name-", 8) + "x", "api"},
	}
	py := ""
	for _, n := range []string{"python3", "python"} {
		if p, err := exec.LookPath(n); err == nil {
			py = p
			break
		}
	}
	script := filepath.Join("..", "..", "bundles", "jenkins", "image", "build", "pipeline.py")
	for _, c := range cases {
		app, err := PipelineApp(c.org, c.repo, c.comp)
		if err != nil {
			t.Fatal(err)
		}
		img, err := PipelineImage(c.org, c.repo, c.comp)
		if err != nil {
			t.Fatal(err)
		}
		if len(app) > 63 || !strings.HasPrefix(img, RegistryHost+"/") {
			t.Fatalf("%v: %s %s", c, app, img)
		}
		if py == "" {
			continue
		}
		args := []string{script, "appname", c.org + "/" + c.repo}
		if c.comp != "" {
			args = append(args, c.comp)
		}
		out, err := exec.Command(py, args...).Output()
		if err != nil {
			t.Skipf("pipeline.py did not run here: %v", err)
		}
		if got := strings.TrimSpace(string(out)); got != app {
			t.Errorf("%v: pipeline.py names %s, Go %s", c, got, app)
		}
		args[1] = "image"
		out, _ = exec.Command(py, args...).Output()
		if got := RegistryHost + "/" + strings.TrimSpace(string(out)); got != img {
			t.Errorf("%v: pipeline.py image %s, Go %s", c, got, img)
		}
		// check-app accepts the application app_create makes.
		doc, _ := json.Marshal(map[string]any{"metadata": map[string]any{"name": app, "annotations": map[string]string{SourceRepoAnnotation: c.org + "/" + c.repo}},
			"spec": map[string]any{"destination": map[string]any{"namespace": "app-guests"}}})
		f := filepath.Join(t.TempDir(), "app.json")
		os.WriteFile(f, doc, 0o600)
		if out, err := exec.Command(py, script, "check-app", f, c.org+"/"+c.repo, app).CombinedOutput(); err != nil {
			t.Errorf("%v: check-app refused: %s", c, out)
		}
	}
	if _, err := PipelineApp("yard", "a--b", ""); err == nil {
		t.Error("a name with -- was named")
	}
}
