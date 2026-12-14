package gateway

// The line in a built component's deploy file that loads its own Secret:
//
//	envFrom:
//	  - secretRef:
//	      name: <component>-vars
//	      optional: true
//
// New installs have it (templates/deploy.go), optional so a part with no
// variables yet still starts; the next restart of the app loads what was
// saved. A save never touches the deploy files: committing one deploys the
// app again, and the app restarts only when a person asks. Older installs
// have no such line: the environment reads "not read" for them, and a
// person adds it with POST /api/apps/{id}/env/wire (Add it under
// Environment), which commits that one line, as optional too. The deploy
// files are the team's, so the commit inserts the lines and leaves the
// rest of the file as it was. sites.publish warns, and never refuses, when
// a change takes the line away from a component that has variables.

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
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// EnvWireNotice is what adding the line does, in the wire's answer and
// the docs.
const EnvWireNotice = "This changes the app's deploy file; the app restarts once when the change is deployed."

// envWireTools are the tools the deploy-file commit uses.
var envWireTools = []string{"gitea.repo_get", "gitea.repo_get_contents", "gitea.repo_change_files"}

// WireAppEnv adds the line that loads the component's Secret to its
// deploy file, on a person's request. It says whether it committed: a
// file that loads it already is left as it is.
func (g *Gateway) WireAppEnv(ctx context.Context, who envChanger, id, component string) (bool, error) {
	t, err := g.envTargetOf(ctx, id, component)
	if err != nil {
		return false, err
	}
	return g.wireEnv(ctx, who, t)
}

// wireEnv commits the line to the component's workload file in its deploy
// folder, when it is not there already.
func (g *Gateway) wireEnv(ctx context.Context, who envChanger, t envTarget) (bool, error) {
	s, err := g.siteOf(ctx, who.key, t.app, envWireTools)
	if err != nil {
		return false, err
	}
	tg := s.target
	unlock, err := g.repoLock(ctx, tg.org, tg.repo)
	if err != nil {
		return false, err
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
			return false, fmt.Errorf("%s could not be read from %s: %s", p, tg.full(), sentenceOf(err))
		}
		content, _ := cur["content"].(string)
		sha, _ := cur["sha"].(string)
		data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(content, "\n", ""))
		if err != nil || sha == "" {
			return false, fmt.Errorf("Gitea did not give %s's content, so it was left as it is", p)
		}
		out, found, changed, err := wireEnvFrom(data, t.component, secret)
		if err != nil {
			return false, refuse(http.StatusConflict, "%s in %s could not be changed (%v), so the line that loads %s's settings was not added. Fix the file first.", p, tg.full(), err, t.component)
		}
		if !found {
			continue
		}
		if changed {
			author := commitAuthor(who.by)
			msg := fmt.Sprintf("Load %s's settings from %s\n\nAdded by Hatchyard at %s's request: the variables are in the Secret %s on the server, never in Git.", t.component, secret, who.by, secret)
			// The commit's change is the caller's, not the push's (made
			// with the gateway's own Gitea account): said before the push,
			// so its webhook opens it as them; an admin's or the
			// operator's goes by their rules, anyone else's waits.
			done := func() {}
			if g.chg.images != nil {
				done = g.expectPush(ctx, tg.full(), "refs/heads/"+s.branch)
			}
			res, err := g.runTool(ctx, who.key, "gitea.repo_change_files", map[string]any{"owner": tg.org, "repo": tg.repo,
				"body": map[string]any{"files": []map[string]any{{"operation": "update", "path": p, "sha": sha, "content": base64.StdEncoding.EncodeToString(out)}},
					"branch": s.branch, "message": msg, "author": author, "committer": author}})
			if err != nil {
				done()
				return false, fmt.Errorf("Gitea did not take the change to %s: %s", p, sentenceOf(err))
			}
			g.audit(ctx, who.key, envWireAudit, fmt.Sprintf(`{"app":%q,"name":%q,"component":%q,"repo":%q,"file":%q,"commit":%q,"by":%q}`,
				t.app.ID, t.app.Name, t.component, tg.full(), p, commitOf(res, "sha"), who.by), StatusOK, "")
			// The webhook may have opened it already (as the caller); this
			// joins it, or opens it when the webhook is still to come. A
			// webhook after that joins it in turn.
			if c := commitOf(res, "sha"); g.chg.images != nil && fullCommitRe.MatchString(c) {
				if _, err := g.OpenCodeChange(ctx, CodePush{Repo: tg.full(), Commit: c, Ref: "refs/heads/" + s.branch}); err != nil {
					g.changeLog().WarnContext(ctx, "changes: the settings line's change could not be opened", "repo", tg.full(), "err", err.Error())
					time.AfterFunc(expectPushWindow, done) // the webhook opens it
				} else {
					done()
				}
			} else {
				done()
			}
		}
		if err := g.store.SetEnvWired(t.app.ID, t.component, g.now()); err != nil {
			return false, asServerError("the settings of "+t.app.Name+" could not be saved", err)
		}
		return changed, nil
	}
	return false, refuse(http.StatusConflict, "No Deployment or Rollout with a container named %s was found in %s/ of %s, so the line that loads its settings could not be added. Add it to that container in your deploy file: envFrom with secretRef name %s and optional true.", t.component, dir, tg.full(), secret)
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
	if k := mapKey(m, key); k >= 0 {
		return m.Content[k+1]
	}
	return nil
}

// mapKey is the index of key's node in the mapping m, or -1.
func mapKey(m *yaml.Node, key string) int {
	if m == nil || m.Kind != yaml.MappingNode {
		return -1
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// mapPath is mapValue down keys.
func mapPath(m *yaml.Node, keys ...string) *yaml.Node {
	for _, k := range keys {
		m = mapValue(m, k)
	}
	return m
}

// componentContainers are the containers named component in the file's
// Deployments and Rollouts: one per such workload. Another container is
// never taken for it.
func componentContainers(docs []*yaml.Node, component string) []*yaml.Node {
	var out []*yaml.Node
	for _, doc := range docs {
		if doc == nil || len(doc.Content) == 0 {
			continue
		}
		root := doc.Content[0]
		kind := mapValue(root, "kind")
		if kind == nil || (kind.Value != "Deployment" && kind.Value != "Rollout") {
			continue
		}
		cs := mapPath(root, "spec", "template", "spec", "containers")
		if cs == nil || cs.Kind != yaml.SequenceNode {
			continue
		}
		for _, c := range cs.Content {
			if n := mapValue(c, "name"); n != nil && n.Value == component {
				out = append(out, c)
			}
		}
	}
	return out
}

// loadsSecret reports whether the container's envFrom names secret,
// optional or not.
func loadsSecret(c *yaml.Node, secret string) bool {
	from := mapValue(c, "envFrom")
	if from == nil || from.Kind != yaml.SequenceNode {
		return false
	}
	for _, e := range from.Content {
		if n := mapValue(mapValue(e, "secretRef"), "name"); n != nil && n.Value == secret {
			return true
		}
	}
	return false
}

// wireEnvFrom gives the container named component, in each of the file's
// Deployments and Rollouts, the envFrom entry for secret (optional true)
// when it has none. found says there is such a container; changed that
// the file changed. The lines are inserted into the text as it is, so
// the team's comments, order and spacing stay; a container written in
// flow style ({...}) can't take an insertion and is refused.
func wireEnvFrom(data []byte, component, secret string) (out []byte, found, changed bool, err error) {
	docs, err := yamlDocs(data)
	if err != nil {
		return nil, false, false, err
	}
	lines := strings.SplitAfter(string(data), "\n")
	type insert struct {
		at   int // insert before this line (0-based)
		text string
	}
	var ins []insert
	for _, c := range componentContainers(docs, component) {
		found = true
		if loadsSecret(c, secret) {
			continue
		}
		if c.Style&yaml.FlowStyle != 0 {
			return nil, true, false, errors.New("its container is written on one line")
		}
		entry := func(dash string) string {
			return dash + "- secretRef:\n" + dash + "    name: " + secret + "\n" + dash + "    optional: true\n"
		}
		if from := mapValue(c, "envFrom"); from != nil {
			if from.Kind != yaml.SequenceNode || from.Style&yaml.FlowStyle != 0 || len(from.Content) == 0 {
				return nil, true, false, errors.New("its envFrom is not a list of entries on their own lines")
			}
			// Before the first entry, at its dash's indent.
			first := from.Content[0]
			line := lines[first.Line-1]
			dash := strings.LastIndex(line[:min(first.Column-1, len(line))], "-")
			if dash < 0 || strings.TrimSpace(line[:dash]) != "" {
				return nil, true, false, errors.New("its envFrom entries are not laid out one per line")
			}
			ins = append(ins, insert{at: first.Line - 1, text: entry(line[:dash])})
			continue
		}
		// After the container's name line, at its keys' indent.
		k := mapKey(c, "name")
		key, val := c.Content[k], c.Content[k+1]
		if val.Line != key.Line || val.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
			return nil, true, false, errors.New("its container's name is not on one line")
		}
		indent := strings.Repeat(" ", key.Column-1)
		ins = append(ins, insert{at: key.Line, text: indent + "envFrom:\n" + entry(indent+"  ")})
	}
	if len(ins) == 0 {
		return data, found, false, nil
	}
	if !strings.HasSuffix(lines[len(lines)-1], "\n") && lines[len(lines)-1] != "" {
		lines[len(lines)-1] += "\n"
	}
	var b strings.Builder
	next := 0
	for i, l := range lines {
		for next < len(ins) && ins[next].at == i {
			b.WriteString(ins[next].text)
			next++
		}
		b.WriteString(l)
	}
	for ; next < len(ins); next++ {
		b.WriteString(ins[next].text)
	}
	out = []byte(b.String())
	// The insertion must read back as the same file with the line added.
	after, err := yamlDocs(out)
	if err != nil {
		return nil, true, false, fmt.Errorf("the change would not be valid YAML: %v", err)
	}
	if len(after) != len(docs) {
		return nil, true, false, errors.New("the change would split the file differently")
	}
	for _, c := range componentContainers(after, component) {
		if !loadsSecret(c, secret) {
			return nil, true, false, errors.New("the line could not be placed in its container")
		}
	}
	return out, true, true, nil
}

// componentLoads reports whether the file holds a Deployment or Rollout
// with a container named component, and whether every such container
// loads secret, optional or not.
func componentLoads(data []byte, component, secret string) (workload, loads bool) {
	docs, err := yamlDocs(data)
	if err != nil {
		return false, false
	}
	cs := componentContainers(docs, component)
	if len(cs) == 0 {
		return false, false
	}
	for _, c := range cs {
		if !loadsSecret(c, secret) {
			return true, false
		}
	}
	return true, true
}

// envDeployWarnings are sentences for each built component of a with
// variables whose container, in the changed files of its deploy folder,
// no longer loads its settings. A warning only: the change is the team's.
func (g *Gateway) envDeployWarnings(a App, t *templates.Template, changes []siteChange) []string {
	var out []string
	for _, c := range t.BuiltComponents() {
		st, err := g.store.GetEnvState(a.ID, c.Name)
		if err != nil || st.SavedVersion == 0 {
			continue
		}
		dir := t.DeployDir(c.Name) + "/"
		secret := model.EnvSecretName(c.Name)
		saw, loads := false, true
		for _, ch := range changes {
			ext := strings.ToLower(path.Ext(ch.path))
			if ch.delete || !strings.HasPrefix(ch.path, dir) || (ext != ".yaml" && ext != ".yml") {
				continue
			}
			if w, l := componentLoads(ch.data, c.Name, secret); w {
				saw, loads = true, loads && l
			}
		}
		if saw && !loads {
			out = append(out, fmt.Sprintf("This change takes away the line in %s that loads %s's settings (envFrom with secretRef %s), so it will start without them. Put it back, or use Add it under Environment in the console.", dir, c.Name, secret))
		}
	}
	return out
}
