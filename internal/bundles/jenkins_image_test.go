package bundles_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// pendingDigest is the comment that says the Jenkins image has not been
// published yet. While it is in values.yaml the digest check is skipped; the
// version check always runs.
const pendingDigest = "# digest: pending the first jenkins-image workflow run (docs/releasing.md)"

func TestJenkinsImageMatchesDockerfile(t *testing.T) {
	dockerfile, err := os.ReadFile("../../bundles/jenkins/image/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	values, err := os.ReadFile("../../bundles/jenkins/values.yaml")
	if err != nil {
		t.Fatal(err)
	}

	from := regexp.MustCompile(`(?m)^FROM jenkins/jenkins:([0-9]+\.[0-9]+\.[0-9]+)-lts`).FindSubmatch(dockerfile)
	if from == nil {
		t.Fatal("bundles/jenkins/image/Dockerfile has no FROM jenkins/jenkins:<version>-lts line")
	}
	tagMatch := regexp.MustCompile(`(?m)^    tag: "([^"]+)"`).FindSubmatch(values)
	if tagMatch == nil {
		t.Fatal(`bundles/jenkins/values.yaml has no controller.image tag: "..." line`)
	}
	tag := string(tagMatch[1])
	version := tag
	if i := strings.IndexAny(tag, "-@"); i >= 0 {
		version = tag[:i]
	}
	if version != string(from[1]) {
		t.Errorf("values.yaml runs Jenkins %s but the Dockerfile builds on %s; make them the same", version, from[1])
	}

	if strings.Contains(string(values), pendingDigest) {
		t.Skip("the Jenkins image digest is pending its first jenkins-image workflow run")
	}
	if !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(tag) {
		t.Errorf("tag %q has no digest; pin the Jenkins image by digest after the jenkins-image workflow publishes it", tag)
	}
}
