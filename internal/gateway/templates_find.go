package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// TemplatesFindTool is the built-in that helps an AI pick a stack template.
// It only reads; templates.install (templates_mcp.go) installs one.
const TemplatesFindTool = "templates.find"

// TemplatesBundle is the built-in bundle with templates.find (read) and
// templates.install (deploy: read, plus installing). Only a key granted
// templates:read or templates:deploy may call them; there is no exception
// for them in allowed(). A key with templates:deploy installs a template
// whose steps create a Gitea repository and ArgoCD applications, so it
// may do that without gitea or argocd grants of its own: only the
// template's own steps, never anything else. Removing an install is
// apps.remove (apps:admin).
func TemplatesBundle(g *Gateway) Bundle {
	return Bundle{
		Name: "templates",
		Tools: []Tool{{
			Name: TemplatesFindTool,
			Description: "Find the stack template that fits a project. Describe the project in `query` (for example 'plain portfolio site' or 'React app with a login') " +
				"and, if you like, require `tags` (all must match, such as [\"database\"] or [\"no-build\"]). " +
				"Returns every template that matches, best first: its name, title, summary, use_when (when to pick it), tags, " +
				"the platform tools it needs and which of those are already installed on this stack, " +
				"kind (\"" + templates.KindTemplate + "\": a project templates.install installs; \"" + templates.KindAppStack + "\": ready-made apps, each installed with apps.install), " +
				"installable (whether templates.install takes it; false for an app stack and for one that needs a credential from the team's vault, which a person installs from the console), " +
				"inputs (each with name, label, required, secret, and default when it has one; a secret never shows a default), and own_repo when it can use the team's own code instead of its starter: a public repository it already has (templates.install input source_repo), or its uploaded files (templates.install files). " +
				"With no query and no tags it lists every template. This tool never installs anything; " +
				"tell the person which template fits and why, then install it with templates.install (it needs the grant templates:deploy).",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` +
				`"query":{"type":"string","description":"The project in plain words, such as 'plain portfolio site'."},` +
				`"tags":{"type":"array","items":{"type":"string"},"description":"Tags every result must have, such as database or static."}},` +
				`"additionalProperties":false}`),
			Handler: func(_ HandlerContext, args json.RawMessage) (json.RawMessage, error) {
				var in struct {
					Query string   `json:"query"`
					Tags  []string `json:"tags"`
				}
				if len(bytes.TrimSpace(args)) > 0 {
					dec := json.NewDecoder(bytes.NewReader(args))
					dec.DisallowUnknownFields()
					if err := dec.Decode(&in); err != nil {
						return nil, fmt.Errorf("the input must be {\"query\": text, \"tags\": [words]}: %v", err)
					}
					if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
						return nil, errors.New("the input must be one JSON object, with nothing after it")
					}
				}
				if utf8.RuneCountInString(in.Query) > 1000 || len(in.Tags) > 20 {
					return nil, fmt.Errorf("the query is at most 1000 characters and at most 20 tags")
				}
				found := findTemplates(g.templates, g.platformInstalled, in.Query, in.Tags)
				return json.Marshal(map[string]any{"templates": found})
			},
		}, templateInstallTool(g)},
		Scopes: map[string][]string{"read": {TemplatesFindTool}, "deploy": {TemplatesFindTool, TemplatesInstallTool}},
	}
}

// platformInstalled reports whether a platform tool from the catalog is
// registered on this gateway, which is how the console sees it installed.
func (g *Gateway) platformInstalled(name string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.bundles[name]
	return ok && g.catalog[name]
}

// foundTemplate is one templates.find result.
type foundTemplate struct {
	Name          string   `json:"name"`
	Title         string   `json:"title"`
	Summary       string   `json:"summary"`
	UseWhen       string   `json:"use_when"`
	Tags          []string `json:"tags"`
	NeedsPlatform []string `json:"needs_platform"`
	// Installed is the part of NeedsPlatform already on this stack.
	Installed []string `json:"installed"`
	// OwnRepo says templates.install may copy the team's own public
	// repository (source_repo), or its uploaded files (files), instead of
	// the starter.
	OwnRepo bool `json:"own_repo,omitempty"`
	// Kind is templates.KindTemplate (a project templates.install
	// installs) or templates.KindAppStack (ready-made apps, each installed
	// with apps.install).
	Kind string `json:"kind"`
	// Installable says templates.install takes it (installRefusal is nil):
	// false for an app stack and for a template that needs a credential
	// from the team's vault. A building block not yet installed is not
	// counted here: that is NeedsPlatform less Installed.
	Installable bool `json:"installable"`
	// Inputs are the template's inputs in file order, never nil.
	Inputs []foundInput `json:"inputs"`
}

// foundInput is one input of a templates.find result, for a client to draw
// the install form without guessing.
type foundInput struct {
	Name string `json:"name"`
	// Label is the name in plain words (templates.InputLabel).
	Label string `json:"label"`
	// Required: the input has no default, so templates.install needs it.
	Required bool `json:"required"`
	// Secret inputs are write-only and never have a default.
	Secret bool `json:"secret"`
	// Default is the value an input left out takes; absent when it has
	// none, and always for a secret.
	Default *string `json:"default,omitempty"`
}

// templateInputsFound is t's inputs as templates.find shows them.
func templateInputsFound(t *templates.Template) []foundInput {
	out := make([]foundInput, 0, len(t.InputOrder))
	for _, n := range t.InputOrder {
		in := t.Inputs[n]
		f := foundInput{Name: n, Label: templates.InputLabel(n), Required: in.Default == nil, Secret: in.Secret}
		if !in.Secret && in.Default != nil {
			d := *in.Default
			f.Default = &d
		}
		out = append(out, f)
	}
	return out
}

// Field weights: what the template says it is for counts most, then its
// tags, then its summary.
const (
	weightTitle   = 3.0
	weightUseWhen = 3.0
	weightTags    = 2.0
	weightSummary = 1.0
)

// stopWords carry no meaning for choosing a template.
var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "with": true, "for": true, "of": true,
	"to": true, "in": true, "on": true, "my": true, "i": true, "me": true, "we": true, "our": true,
	"it": true, "its": true, "that": true, "this": true, "is": true, "be": true, "some": true,
	"need": true, "needs": true, "want": true, "like": true, "just": true, "from": true, "as": true,
}

// negations cancel the next word that means something, in a template's
// text and in the query alike: "no build step" does not match a search for
// a build, and "site without a build" does not search for one.
var negations = map[string]bool{"no": true, "not": true, "without": true}

// words splits text into lower-case words of letters and digits; a dash
// joins nothing, so "build-step" is build and step.
func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// unnegated is words without the negations and the words they cancel. Stop
// words between them are kept ("without a build" cancels build).
func unnegated(ws []string) []string {
	var out []string
	skip := false
	for _, w := range ws {
		switch {
		case negations[w]:
			skip = true
		case skip && stopWords[w]:
			out = append(out, w)
		case skip:
			skip = false
		default:
			out = append(out, w)
		}
	}
	return out
}

// textWords is a template text's words, without those a negation cancels.
func textWords(s string) []string { return unnegated(words(s)) }

// queryWords is the query's words that mean something, once each.
func queryWords(q string) []string {
	var out []string
	for _, w := range unnegated(words(q)) {
		if !stopWords[w] && !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// wordMatch: the same word, or one the start of the other when the shorter
// has 4 or more letters (site and sites, deploy and deploys).
func wordMatch(q, w string) bool {
	if q == w {
		return true
	}
	short, long := q, w
	if len(short) > len(long) {
		short, long = long, short
	}
	return len(short) >= 4 && strings.HasPrefix(long, short)
}

func anyMatch(q string, ws []string) bool {
	for _, w := range ws {
		if wordMatch(q, w) {
			return true
		}
	}
	return false
}

type templateText struct{ title, useWhen, tags, summary []string }

func (tt templateText) weight(q string) float64 {
	best := 0.0
	for _, f := range []struct {
		ws []string
		w  float64
	}{{tt.title, weightTitle}, {tt.useWhen, weightUseWhen}, {tt.tags, weightTags}, {tt.summary, weightSummary}} {
		if f.w > best && anyMatch(q, f.ws) {
			best = f.w
		}
	}
	return best
}

// findTemplates returns the templates that have every tag in tags and, when
// the query has words that mean something, match at least one of them, best
// first. A word scores its best field's weight, scaled up when few
// templates have it (so "react" says more than "site"). Ties, and the list
// without a query, go by name.
func findTemplates(all map[string]*templates.Template, installed func(string) bool, query string, tags []string) []foundTemplate {
	want := make([]string, 0, len(tags))
	for _, t := range tags {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			want = append(want, t)
		}
	}
	var pool []*templates.Template
	for _, t := range all {
		ok := true
		for _, w := range want {
			if !slices.Contains(t.Tags, w) {
				ok = false
				break
			}
		}
		if ok {
			pool = append(pool, t)
		}
	}
	text := map[string]templateText{}
	for _, t := range pool {
		var tagWords []string
		for _, tag := range t.Tags {
			tagWords = append(tagWords, textWords(strings.ReplaceAll(tag, "-", " "))...)
		}
		text[t.Name] = templateText{title: textWords(t.Title), useWhen: textWords(t.UseWhen), tags: tagWords, summary: textWords(t.Summary)}
	}
	qs := queryWords(query)
	score := map[string]float64{}
	for _, q := range qs {
		df := 0
		for _, t := range pool {
			if text[t.Name].weight(q) > 0 {
				df++
			}
		}
		if df == 0 {
			continue
		}
		idf := 1 + math.Log(float64(len(pool))/float64(df))
		for _, t := range pool {
			score[t.Name] += text[t.Name].weight(q) * idf
		}
	}
	if len(qs) > 0 {
		kept := pool[:0]
		for _, t := range pool {
			if score[t.Name] > 0 {
				kept = append(kept, t)
			}
		}
		pool = kept
	}
	sort.Slice(pool, func(i, j int) bool {
		if score[pool[i].Name] != score[pool[j].Name] {
			return score[pool[i].Name] > score[pool[j].Name]
		}
		return pool[i].Name < pool[j].Name
	})
	out := make([]foundTemplate, 0, len(pool))
	for _, t := range pool {
		f := foundTemplate{Name: t.Name, Title: t.Title, Summary: t.Summary, UseWhen: t.UseWhen,
			Tags: append([]string{}, t.Tags...), NeedsPlatform: append([]string{}, t.NeedsPlatform...), Installed: []string{}, OwnRepo: t.TakesOwnRepo(),
			Kind: t.KindName(), Installable: installRefusal(t, t.Name) == nil, Inputs: templateInputsFound(t)}
		for _, p := range t.NeedsPlatform {
			if installed(p) {
				f.Installed = append(f.Installed, p)
			}
		}
		out = append(out, f)
	}
	return out
}
