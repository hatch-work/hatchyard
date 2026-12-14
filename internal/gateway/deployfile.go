package gateway

// What may be committed to an install's deploy/ folder, which ArgoCD
// renders with kustomize and deploys into the install's namespace. The
// namespace itself enforces pod security restricted; these checks refuse
// a change before it is committed, with what to change, instead of
// letting the cluster refuse its pods later.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/podsecurity"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// deployExts are the files in deploy/ that are checked, and the only
// files its kustomization may name.
var deployExts = []string{".yaml", ".yml", ".json"}

// kustomizationNames are the names kustomize reads a folder's
// kustomization from.
var kustomizationNames = []string{"kustomization.yaml", "kustomization.yml", "Kustomization"}

// kustomizeRefused are the kustomization fields whose output Hatchyard
// cannot check before ArgoCD renders it: they make or change objects
// from other sources (plugins, charts, other folders, copied values).
var kustomizeRefused = []string{"components", "configurations", "crds", "generators", "helmChartInflationGenerator",
	"helmCharts", "helmGlobals", "openapi", "replacements", "transformers", "validators"}

// kustomizePathLists are the kustomization fields that list files.
var kustomizePathLists = []string{"resources", "bases", "patchesStrategicMerge"}

// podPatchRe finds a pod's settings in a patch: what a patch may not
// change, since only a whole pod in its own file can be checked.
var podPatchRe = regexp.MustCompile(`\b(template|containers|initContainers|ephemeralContainers|securityContext|volumes|hostNetwork|hostPID|hostIPC|hostUsers|serviceAccountName|automountServiceAccountToken)\b`)

// checkDeployFile refuses a file under deploy/ that ArgoCD would refuse
// or that could run a pod the namespace refuses:
//
//   - a document that is not valid YAML, or not a Kubernetes object;
//   - a kind the install's ArgoCD project refuses
//     (templates.DeployKindAllowed), first of all an Ingress;
//   - a pod (a Deployment's or Rollout's template) that does not meet pod
//     security restricted (podsecurity.RestrictedPod);
//   - a patch that changes a pod's settings, and a kustomization that
//     names a file other than deploy/'s own .yaml, .yml and .json, or uses
//     a field whose output cannot be checked (kustomizeRefused).
func checkDeployFile(p string, data []byte) error {
	if !strings.HasPrefix(p, templates.DeployFolder) || !slices.Contains(deployExts, strings.ToLower(path.Ext(p))) {
		return nil
	}
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("%s: %s. Nothing was committed", p, fmt.Sprintf(format, a...))
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s is not valid YAML, so ArgoCD could not read it (%v); nothing was committed", p, err)
		}
		if len(node.Content) == 0 {
			continue // an empty document
		}
		root := node.Content[0]
		if root.Kind == yaml.SequenceNode {
			// A JSON 6902 patch: a list of operations.
			var ops []map[string]any
			if root.Decode(&ops) != nil {
				return refuse("it is a list that is not a JSON patch, so it cannot be checked")
			}
			for _, op := range ops {
				if s, _ := op["path"].(string); podPatchRe.MatchString(s) {
					return refuse("the patch changes %s, a pod's settings. Hatchyard can check a pod only whole, so change it in the file that holds it", s)
				}
			}
			continue
		}
		var obj map[string]any
		if root.Kind != yaml.MappingNode || root.Decode(&obj) != nil {
			return refuse("it holds a document that is not a Kubernetes object, so it cannot be checked")
		}
		apiVersion, _ := obj["apiVersion"].(string)
		kind, _ := obj["kind"].(string)
		if kind == "Kustomization" || slices.Contains(kustomizationNames, path.Base(p)) {
			if err := checkKustomization(obj); err != nil {
				return refuse("%v", err)
			}
			continue
		}
		if kind == "" {
			continue // not an object ArgoCD deploys; kustomize reads only what the kustomization names
		}
		if strings.Contains(kind, "Ingress") {
			return fmt.Errorf("%s holds an %s. Hatchyard owns the site's public addresses, not deploy/, so it is refused and nothing was committed. To add a domain, a person uses the Domains page of the console", p, kind)
		}
		if !templates.DeployKindAllowed(apiVersion, kind) {
			return fmt.Errorf("%s holds a %s, which ArgoCD does not deploy for an install: deploy/ may hold only Deployments, Rollouts, Services, ConfigMaps, volume claims and its kustomization.yaml. Nothing was committed", p, kind)
		}
		if msgs := podsecurity.RestrictedPod(obj); len(msgs) > 0 {
			return refuse("in the %s %v, %s. An install's pods run under Kubernetes' restricted pod security: never as root, with no extra privileges, so the cluster would refuse them. The %s Hatchyard wrote shows the settings it needs",
				kind, podsecurity.Nested(obj, "metadata", "name"), strings.Join(msgs, "; "), templates.DeployFolder+templates.RolloutFile)
		}
	}
}

// checkKustomization refuses a kustomization whose output cannot be
// checked: a field in kustomizeRefused, a file that is not one of
// deploy/'s own .yaml, .yml or .json files, or an inline patch that
// changes a pod's settings.
func checkKustomization(k map[string]any) error {
	for _, f := range kustomizeRefused {
		if _, ok := k[f]; ok {
			return fmt.Errorf("the kustomization uses %s, whose output Hatchyard cannot check before ArgoCD renders it; remove it", f)
		}
	}
	checkPath := func(field, s string) error {
		ext := strings.ToLower(path.Ext(s))
		if strings.Contains(s, "://") || strings.HasPrefix(s, "/") || slices.Contains(strings.Split(s, "/"), "..") || !slices.Contains(deployExts, ext) {
			return fmt.Errorf("the kustomization's %s names %s; it may name only deploy/'s own .yaml, .yml and .json files, which Hatchyard checks", field, s)
		}
		return nil
	}
	checkInline := func(field, s string) error {
		if podPatchRe.MatchString(s) {
			return fmt.Errorf("an inline patch in the kustomization's %s changes a pod's settings. Hatchyard can check a pod only whole, so change it in the file that holds it", field)
		}
		return nil
	}
	for _, field := range kustomizePathLists {
		for _, e := range podsecurity.List(k[field]) {
			s, ok := e.(string)
			switch {
			case !ok:
				return fmt.Errorf("the kustomization's %s holds something other than file names", field)
			case strings.Contains(s, "\n"): // an inline strategic merge patch
				if err := checkInline(field, s); err != nil {
					return err
				}
			default:
				if err := checkPath(field, s); err != nil {
					return err
				}
			}
		}
	}
	for _, field := range []string{"patches", "patchesJson6902"} {
		for _, e := range podsecurity.List(k[field]) {
			m, ok := e.(map[string]any)
			if !ok {
				return fmt.Errorf("the kustomization's %s holds something other than patches", field)
			}
			if s, ok := m["path"].(string); ok {
				if err := checkPath(field, s); err != nil {
					return err
				}
			}
			if s, ok := m["patch"].(string); ok {
				if err := checkInline(field, s); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
