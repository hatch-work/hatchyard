package templates

// The Jenkins pipeline's names, in Go (bundles/jenkins/image/build/pipeline.py:
// dns, app_name, image_repository). A push to <org>/<repo> builds the image
// <registry>/<org>/<repo>[--c-<component>] and deploys it only to the ArgoCD
// application <org>-<repo>[-<component>] that carries the annotation
// hatchyard.dev/source-repo: <org>/<repo>. A template install names its
// applications and images the same way, so its first push deploys.

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// RegistryHost is the in-cluster registry the pipeline pushes to
// (cluster.RegistryHost).
const RegistryHost = "registry.registry.svc.cluster.local:5000"

// SourceRepoAnnotation marks an ArgoCD application as a repository's.
const SourceRepoAnnotation = "hatchyard.dev/source-repo"

var pipelineLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// pipelineDNS is pipeline.py's dns: a Gitea name as a DNS label, one to one.
func pipelineDNS(part string) (string, error) {
	low := strings.ToLower(part)
	if strings.Contains(low, "--") {
		return "", fmt.Errorf("%q holds '--', which the build pipeline cannot name an application for", part)
	}
	out := strings.NewReplacer("_", "--u-", ".", "--d-").Replace(low)
	if !pipelineLabel.MatchString(out) {
		return "", fmt.Errorf("%q cannot be used in an application or image name", part)
	}
	return out, nil
}

// PipelineApp is the ArgoCD application a push to org/repo deploys to;
// component is empty for a repository with one built component.
func PipelineApp(org, repo, component string) (string, error) {
	o, err := pipelineDNS(org)
	if err != nil {
		return "", err
	}
	r, err := pipelineDNS(repo)
	if err != nil {
		return "", err
	}
	parts := []string{o, r}
	if component != "" {
		parts = append(parts, component)
	}
	full := strings.Join(parts, "-")
	if len(full) > 63 {
		sum := sha1.Sum([]byte(full))
		full = strings.TrimRight(full[:54], "-") + "-" + hex.EncodeToString(sum[:])[:8]
	}
	return full, nil
}

// PipelineImage is the image (without tag) a push to org/repo builds.
func PipelineImage(org, repo, component string) (string, error) {
	o, err := pipelineDNS(org)
	if err != nil {
		return "", err
	}
	r, err := pipelineDNS(repo)
	if err != nil {
		return "", err
	}
	img := RegistryHost + "/" + o + "/" + r
	if component != "" {
		img += "--c-" + component
	}
	return img, nil
}

// pipelineFile is .hatchyard/pipeline.yaml for the built components: one
// row per component, so a push builds each with its own Dockerfile.
func pipelineFile(built []Component) string {
	var b strings.Builder
	b.WriteString("# Written by Hatchyard for this template: what a push builds.\non_push: build+scan+deploy\n")
	if len(built) == 1 {
		c := built[0]
		fmt.Fprintf(&b, "dockerfile: %s\ncontext: %s\n", orDefault(c.Build.Dockerfile, DockerfileName), orDefault(c.Build.Context, "."))
		return b.String()
	}
	b.WriteString("components:\n")
	for _, c := range built {
		fmt.Fprintf(&b, "  - name: %s\n    dockerfile: %s\n    context: %s\n", c.Name, orDefault(c.Build.Dockerfile, DockerfileName), orDefault(c.Build.Context, "."))
	}
	return b.String()
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
