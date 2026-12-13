package gateway

// The line in a built component's deploy file that loads its own Secret:
//
//	envFrom:
//	  - secretRef:
//	      name: <component>-vars
//	      optional: false
//
// The deploy files are the team's, so Hatchyard checks them rather than
// rewriting them: the gateway commits that one change (a normal commit,
// in the repository's history) only when a person or their AI adds the
// component's first variable, or asks for it back (POST
// /api/apps/{id}/env/wire), and only once the Secret is written, so a pod
// never waits for it. sites.publish warns, and never refuses, when a
// change takes the line away from a component that has variables.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// envWireTools are the tools the deploy-file commit uses.
var envWireTools = []string{"gitea.repo_get", "gitea.repo_get_contents", "gitea.repo_change_files"}

// WireAppEnv puts the line that loads the component's Secret back into its
// deploy file, once the Secret is written.
func (g *Gateway) WireAppEnv(ctx context.Context, who envChanger, id, component string) error {
	t, err := g.envTargetOf(ctx, id, component)
	if err != nil {
		return err
	}
	st, err := g.store.GetEnvState(t.app.ID, t.component)
	if err != nil {
		return asServerError("the settings of "+t.app.Name+" could not be read", err)
	}
	if st.WrittenVersion == 0 {
		return refuse(http.StatusConflict, "%s's settings aren't on the server yet, so its deploy file is left as it is: a new pod would wait for them. Try again in a minute.", t.app.Name)
	}
	return g.wireEnv(ctx, who, t)
}

// wireEnv commits the line to the component's workload file in its deploy
// folder, when it is not there already.
func (g *Gateway) wireEnv(ctx context.Context, who envChanger, t envTarget) error {
	s, err := g.siteOf(ctx, who.key, t.app, envWireTools)
	if err != nil {
		return err
	}
	tg := s.target
	unlock, err := g.repoLock(ctx, tg.org, tg.repo)
	if err != nil {
		return err
	}
	defer unlock()
	dir := s.tmpl.DeployDir(t.component)
	secret := model.EnvSecretName(t.component)
	for _, f := range []string{templates.DeploymentFile, templates.RolloutFile} {
		p := path.Join(dir, f)
		cur, err := g.runTool(ctx, who.key, "gitea.repo_get_contents", map[string]any{"owner": tg.org, "repo": tg.repo, "filepath": p, "ref": s.branch})
		if isNotThere(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%s could not be read from %s: %s", p, tg.full(), sentenceOf(err))
		}
		content, _ := cur["content"].(string)
		sha, _ := cur["sha"].(string)
		data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(content, "\n", ""))
		if err != nil || sha == "" {
			return fmt.Errorf("Gitea did not give %s's content, so it was left as it is", p)
		}
		out, found, changed, err := wireEnvFrom(data, t.component, secret)
		if err != nil {
			return refuse(http.StatusConflict, "%s in %s is not valid YAML (%v), so the line that loads %s's settings could not be added. Fix the file first.", p, tg.full(), err, t.component)
		}
		if !found {
			continue
		}
		if changed {
			author := commitAuthor(who.by)
			msg := fmt.Sprintf("Load %s's settings from %s\n\nAdded by Hatchyard when its environment was saved: the variables are in the Secret %s on the server, never in Git.", t.component, secret, secret)
			res, err := g.runTool(ctx, who.key, "gitea.repo_change_files", map[string]any{"owner": tg.org, "repo": tg.repo,
				"body": map[string]any{"files": []map[string]any{{"operation": "update", "path": p, "sha": sha, "content": base64.StdEncoding.EncodeToString(out)}},
					"branch": s.branch, "message": msg, "author": author, "committer": author}})
			if err != nil {
				return fmt.Errorf("Gitea did not take the change to %s: %s", p, sentenceOf(err))
			}
			g.audit(ctx, who.key, envWireAudit, fmt.Sprintf(`{"app":%q,"name":%q,"component":%q,"repo":%q,"file":%q,"commit":%q,"by":%q}`,
				t.app.ID, t.app.Name, t.component, tg.full(), p, commitOf(res, "sha"), who.by), StatusOK, "")
		}
		if err := g.store.SetEnvWired(t.app.ID, t.component, g.now()); err != nil {
			return asServerError("the settings of "+t.app.Name+" could not be saved", err)
		}
		return nil
	}
	return refuse(http.StatusConflict, "No Deployment or Rollout for %s was found in %s/ of %s, so the line that loads its settings could not be added. Add it to the container in your deploy file: envFrom with secretRef name %s and optional false.", t.component, dir, tg.full(), secret)
}

// yamlDocs are the documents of a YAML file.
func yamlDocs(data []byte) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var docs []*yaml.Node
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, err
		}
		docs = append(docs, &n)
	}
}

// mapValue is the value of key in the mapping m, or nil.
func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// mapPath is mapValue down keys.
func mapPath(m *yaml.Node, keys ...string) *yaml.Node {
	for _, k := range keys {
		m = mapValue(m, k)
	}
	return m
}

// workloadContainers are the containers of a document that is a
// Deployment or a Rollout, or nil.
func workloadContainers(doc *yaml.Node) []*yaml.Node {
	if doc == nil || len(doc.Content) == 0 {
		return nil
	}
	root := doc.Content[0]
	kind := mapValue(root, "kind")
	if kind == nil || (kind.Value != "Deployment" && kind.Value != "Rollout") {
		return nil
	}
	cs := mapPath(root, "spec", "template", "spec", "containers")
	if cs == nil || cs.Kind != yaml.SequenceNode {
		return nil
	}
	return cs.Content
}

// componentContainer is the container named component, or the only one.
func componentContainer(cs []*yaml.Node, component string) *yaml.Node {
	for _, c := range cs {
		if n := mapValue(c, "name"); n != nil && n.Value == component {
			return c
		}
	}
	if len(cs) == 1 {
		return cs[0]
	}
	return nil
}

// secretRefTo is the envFrom entry of c that names secret, or nil.
func secretRefTo(c *yaml.Node, secret string) *yaml.Node {
	from := mapValue(c, "envFrom")
	if from == nil || from.Kind != yaml.SequenceNode {
		return nil
	}
	for _, e := range from.Content {
		ref := mapValue(e, "secretRef")
		if n := mapValue(ref, "name"); n != nil && n.Value == secret {
			return ref
		}
	}
	return nil
}

func scalar(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: v} }

// wireEnvFrom gives the component's container in the file's Deployment or
// Rollout the envFrom entry for secret, not optional. found says there is
// such a container; changed that the file changed.
func wireEnvFrom(data []byte, component, secret string) (out []byte, found, changed bool, err error) {
	docs, err := yamlDocs(data)
	if err != nil {
		return nil, false, false, err
	}
	for _, doc := range docs {
		c := componentContainer(workloadContainers(doc), component)
		if c == nil {
			continue
		}
		found = true
		if ref := secretRefTo(c, secret); ref != nil {
			opt := mapValue(ref, "optional")
			switch {
			case opt == nil:
				ref.Content = append(ref.Content, scalar("optional"), &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"})
				changed = true
			case opt.Value != "false":
				opt.Value, opt.Tag = "false", "!!bool"
				changed = true
			}
			continue
		}
		entry := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{scalar("secretRef"), {Kind: yaml.MappingNode, Content: []*yaml.Node{
			scalar("name"), scalar(secret), scalar("optional"), {Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}}}}}
		if from := mapValue(c, "envFrom"); from != nil && from.Kind == yaml.SequenceNode {
			from.Content = append(from.Content, entry)
		} else {
			c.Content = append(c.Content, scalar("envFrom"), &yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{entry}})
		}
		changed = true
	}
	if !changed {
		return data, found, false, nil
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	for _, doc := range docs {
		if err := enc.Encode(doc); err != nil {
			return nil, found, false, err
		}
	}
	if err := enc.Close(); err != nil {
		return nil, found, false, err
	}
	return buf.Bytes(), found, true, nil
}

// workloadLoads reports whether the file holds a Deployment or Rollout,
// and whether one of their containers loads secret, not optional.
func workloadLoads(data []byte, secret string) (workload, loads bool) {
	docs, err := yamlDocs(data)
	if err != nil {
		return false, false
	}
	for _, doc := range docs {
		cs := workloadContainers(doc)
		if cs == nil {
			continue
		}
		workload = true
		for _, c := range cs {
			if ref := secretRefTo(c, secret); ref != nil {
				if opt := mapValue(ref, "optional"); opt == nil || opt.Value != "true" {
					loads = true
				}
			}
		}
	}
	return workload, loads
}

// envDeployWarnings are sentences for each built component of a with
// variables whose workload, in the changed files of its deploy folder, no
// longer loads its settings. A warning only: the change is the team's.
func (g *Gateway) envDeployWarnings(a App, t *templates.Template, changes []siteChange) []string {
	var out []string
	for _, c := range t.BuiltComponents() {
		st, err := g.store.GetEnvState(a.ID, c.Name)
		if err != nil || st.SavedVersion == 0 {
			continue
		}
		dir := t.DeployDir(c.Name) + "/"
		secret := model.EnvSecretName(c.Name)
		saw, loads := false, false
		for _, ch := range changes {
			ext := strings.ToLower(path.Ext(ch.path))
			if ch.delete || !strings.HasPrefix(ch.path, dir) || (ext != ".yaml" && ext != ".yml") {
				continue
			}
			w, l := workloadLoads(ch.data, secret)
			saw, loads = saw || w, loads || l
		}
		if saw && !loads {
			out = append(out, fmt.Sprintf("This change takes away the line in %s that loads %s's settings (envFrom with secretRef %s, optional false), so it will start without them. Put it back, or use Add it back under Environment in the console.", dir, c.Name, secret))
		}
	}
	return out
}
