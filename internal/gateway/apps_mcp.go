package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"
)

// AppsBundle is the built-in bundle that lets an AI see and install apps:
//
//   - read:   apps.list, apps.get
//   - deploy: read, plus apps.install, apps.restart, apps.stop, apps.start
//   - admin:  deploy, plus apps.remove
//
// The tools go through the same records and queue as the console. They
// never show a credential value, and they cannot bind one: an app whose
// recipe needs a credential installs only after a person bound it in the
// console.
func AppsBundle(g *Gateway) Bundle {
	nameSchema := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The app's name"}},"required":["name"]}`)
	sizeProp, listWords, getWords := `"size":{"type":"string","enum":`+sizeEnum(g)+`,"description":"How much CPU, memory and disk it gets; small when left out"},`, "name, recipe, version, size, state and addresses", "state, addresses, recipe, size and settings"
	if g.sizesHidden() {
		sizeProp, listWords, getWords = "", "name, recipe, version, state and addresses", "state, addresses, recipe and settings"
	}
	installSchema := json.RawMessage(`{"type":"object","properties":{` +
		`"recipe":{"type":"string","description":"The recipe to install, such as uptime-kuma"},` +
		`"name":{"type":"string","description":"The app's name: lower-case letters, digits and dashes"},` +
		sizeProp +
		`"config":{"type":"object","additionalProperties":{"type":"string"},"description":"The recipe's settings, by name"}` +
		`},"required":["recipe","name"],"additionalProperties":false}`)
	controlSchema := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The app's name"}},"required":["name"],"additionalProperties":false}`)
	removeSchema := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The app's name"},"purge":{"type":"boolean","description":"Delete the app's data at once instead of keeping it 7 days"}},"required":["name"],"additionalProperties":false}`)
	read := []string{"apps.list", "apps.get"}
	deploy := append(append([]string{}, read...), "apps.install", "apps.restart", "apps.stop", "apps.start")
	admin := append(append([]string{}, deploy...), "apps.remove")
	return Bundle{
		Name: "apps",
		Tools: []Tool{
			{Name: "apps.list", Description: "List the apps on this stack: " + listWords + ". A removed app whose data is kept is listed with the day its data is deleted (data_kept_until); one removed with its data is not listed.", InputSchema: json.RawMessage(`{"type":"object"}`),
				Handler: func(ctx HandlerContext, _ json.RawMessage) (json.RawMessage, error) {
					apps, err := g.ListApps(context.Background())
					if err != nil {
						return nil, errors.New("the apps could not be read")
					}
					out := make([]appView, 0, len(apps))
					for _, a := range apps {
						if gone(a) {
							continue
						}
						out = append(out, g.viewOf(a))
					}
					return json.Marshal(map[string]any{"apps": out, "recipes": g.RecipeNames()})
				}},
			{Name: "apps.get", Description: "One app's " + getWords + ", and which credentials are bound (never their values).", InputSchema: nameSchema,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Name string `json:"name"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments are not valid JSON")
					}
					a, err := g.AppByName(context.Background(), in.Name)
					if err != nil {
						return nil, err
					}
					if gone(a) {
						return nil, fmt.Errorf("there is no app %s: it was removed with its data", a.Name)
					}
					return json.Marshal(g.viewOf(a))
				}},
			{Name: "apps.install", Description: "Install an app from a recipe, or install again an app that was removed. Credentials are never passed here: a recipe that needs one installs only after a person binds it in the console.", InputSchema: installSchema,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Recipe string            `json:"recipe"`
						Name   string            `json:"name"`
						Size   string            `json:"size"`
						Config map[string]string `json:"config"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments must be recipe, name, size and config (an object of strings)")
					}
					return g.mcpInstall(ctxOf(ctx), in.Recipe, in.Name, in.Size, in.Config)
				}},
			{Name: "apps.restart", Description: "Restart a running app: its pods are replaced and it keeps running.", InputSchema: controlSchema,
				Handler: g.mcpAppControl("restart", g.RestartApp, "The restart has started; the app keeps running.")},
			{Name: "apps.stop", Description: "Stop an app until it is started again: it uses no CPU or memory, its address says it is stopped, and its data and backups stay. Refused while other apps use it.", InputSchema: controlSchema,
				Handler: g.mcpAppControl("stop", g.StopApp, "The app is stopped. Start it with apps.start.")},
			{Name: "apps.start", Description: "Start an app that was stopped. Nothing happens for an app that runs.", InputSchema: controlSchema,
				Handler: g.mcpAppControl("start", g.StartApp, "The app is starting; check on it with apps.get.")},
			{Name: "apps.remove", Description: "Remove an app. Its data is kept 7 days unless purge is true.", InputSchema: removeSchema,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Name  string `json:"name"`
						Purge bool   `json:"purge"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments must be name and purge")
					}
					c := ctxOf(ctx)
					a, err := g.AppByName(c, in.Name)
					if err != nil {
						return nil, err
					}
					req, err := g.QueueInstall(c, mcpKeyName(c), InstallInput{Kind: "recipe", Action: "remove", App: a.ID, Purge: in.Purge, RequestedBy: "mcp:" + mcpKeyName(c)})
					if err != nil {
						return nil, err
					}
					return json.Marshal(map[string]any{"app": g.viewOf(a), "request": req.ID, "message": "The remove is queued; the agent on the box runs it."})
				}},
		},
		Scopes: map[string][]string{"read": read, "deploy": deploy, "admin": admin},
	}
}

// mcpAppControl is the handler of apps.restart, apps.stop or apps.start:
// the app by name, then do with the calling key's name.
func (g *Gateway) mcpAppControl(verb string, do func(ctx context.Context, keyName, id string) error, done string) func(HandlerContext, json.RawMessage) (json.RawMessage, error) {
	return func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
		var in struct {
			Name string `json:"name"`
		}
		if err := strictJSON(args, &in); err != nil {
			return nil, fmt.Errorf("the only argument of apps.%s is name", verb)
		}
		c := ctxOf(ctx)
		a, err := g.AppByName(c, in.Name)
		if err != nil {
			return nil, err
		}
		if err := do(c, mcpKeyName(c), a.ID); err != nil {
			return nil, err
		}
		if a, err = g.GetApp(c, a.ID); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"app": g.viewOf(a), "message": done})
	}
}

func ctxOf(h HandlerContext) context.Context {
	if c, ok := h.(context.Context); ok {
		return c
	}
	return context.Background()
}

// KeyFromContext is the key a tool call came with, for executors that
// decide per key (the kube tools).
func KeyFromContext(ctx context.Context) (Key, bool) { return keyFrom(ctx) }

// WithKey is ctx carrying key, as a tool call's context does (tests of
// executors).
func WithKey(ctx context.Context, key Key) context.Context {
	return context.WithValue(ctx, keyCtx, key)
}

// CanSeeApps reports whether the key holds a grant on the apps bundle
// (read, deploy or admin). Other tools that reach into app namespaces,
// such as the kube tools' pod logs, ask it first: an app may log its
// credentials, and only keys meant to look after apps may read them.
func CanSeeApps(k Key) bool {
	for _, g := range k.Grants {
		if strings.HasPrefix(g, "apps:") {
			return true
		}
	}
	return false
}

func mcpKeyName(ctx context.Context) string {
	k, _ := keyFrom(ctx)
	return k.Name
}

// strictJSON decodes a tool's arguments, refusing any field the tool does
// not take, so an AI cannot slip in something like credentials.
func strictJSON(args json.RawMessage, v any) error {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// appView is what an AI sees of an app: no ids that open anything, no
// values.
type appView struct {
	Name        string            `json:"name"`
	Recipe      string            `json:"recipe"`
	Version     string            `json:"version"`
	Size        string            `json:"size,omitempty"`
	Config      map[string]string `json:"config"`
	State       string            `json:"state"`
	Message     string            `json:"message,omitempty"`
	URLs        []string          `json:"urls"`
	Credentials []string          `json:"credentials_bound"`
	// DataKept says a removed app's data is kept; DataKeptUntil is the
	// day after which it is deleted, when it has one (a database on the
	// server's shared instance is kept until its data is deleted).
	DataKept      bool   `json:"data_kept,omitempty"`
	DataKeptUntil string `json:"data_kept_until,omitempty"`
}

// gone reports whether a is removed with nothing of it kept: removed with
// its data, or with nothing on the server to keep. The AI's list leaves
// it out; the record stays until the console forgets it.
func gone(a App) bool { return a.State == "removed" && !a.DataKept }

// keptUntilRe finds the day in the message the agent reports for a
// removed app whose data is kept (engine.remove).
var keptUntilRe = regexp.MustCompile(`kept until (\d{4}-\d{2}-\d{2})`)

// sizesHidden says the server allows only the smallest size, as a hosted
// standard plan does: there is no size to choose, so the MCP tools leave
// sizes out entirely.
func (g *Gateway) sizesHidden() bool {
	return len(g.AllowedSizes()) == 1
}

func (g *Gateway) viewOf(a App) appView {
	bound := map[string]bool{}
	for _, c := range a.Credentials {
		need, _, _ := strings.Cut(c, ".")
		bound[need] = true
	}
	needs := make([]string, 0, len(bound))
	for n := range bound {
		needs = append(needs, n)
	}
	sort.Strings(needs)
	size := a.Size
	if g.sizesHidden() {
		size = ""
	}
	v := appView{Name: a.Name, Recipe: a.Recipe, Version: a.RecipeVersion, Size: size, Config: a.Config,
		State: a.State, Message: a.Message, URLs: a.URLs(), Credentials: needs}
	if a.State == "removed" && a.DataKept {
		v.DataKept = true
		if m := keptUntilRe.FindStringSubmatch(a.Message); m != nil {
			v.DataKeptUntil = m[1]
		}
	}
	return v
}

// sizeEnum is the sizes apps.install offers, as a JSON array: only those
// the server allows (Gateway.MaxSize).
func sizeEnum(g *Gateway) string {
	b, _ := json.Marshal(g.AllowedSizes())
	return string(b)
}

// mcpInstall records the app (or takes the one a person recorded in the
// console with its credentials) and queues its install.
func (g *Gateway) mcpInstall(ctx context.Context, recipe, name, size string, config map[string]string) (json.RawMessage, error) {
	keyName := mcpKeyName(ctx)
	// Refused before an app is recorded: while the workspace is held
	// (hold.go) nothing is installed.
	if err := g.refuseHeld(); err != nil {
		return nil, err
	}
	a, err := g.AppByName(ctx, name)
	switch {
	case err == nil:
		if a.Recipe != recipe {
			return nil, fmt.Errorf("an app named %s already exists with recipe %s; choose another name", name, a.Recipe)
		}
		if a.State != "new" && a.State != "removed" && a.State != "failed" {
			return nil, fmt.Errorf("app %s is already %s", name, a.State)
		}
		if (size != "" && size != a.Size) || (len(config) > 0 && !maps.Equal(config, a.Config)) {
			return nil, fmt.Errorf("app %s was recorded with other settings; change them in the console, or install it again without size and config", name)
		}
	case isNotFound(err):
		a, err = g.CreateApp(ctx, keyName, AppInput{Name: name, Recipe: recipe, Size: size, Config: config, CreatedBy: "mcp:" + keyName})
		if err != nil {
			return nil, g.toolCapacity(ctx, keyName, name, err)
		}
	default:
		return nil, err
	}
	req, err := g.QueueInstall(ctx, keyName, InstallInput{Kind: "recipe", Action: "add", App: a.ID, RequestedBy: "mcp:" + keyName})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"app": g.viewOf(a), "request": req.ID, "message": "The install is queued; the agent on the box runs it. Check on it with apps.get."})
}

func isNotFound(err error) bool {
	var qe *queueError
	return errors.As(err, &qe) && qe.status == 404
}
