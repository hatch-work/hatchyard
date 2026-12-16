package gateway

// EnvBundle is the built-in bundle with which an AI reads and changes the
// environment of a site's built parts (env.go):
//
//   - read:  env.list and env.versions (names, plain values and history;
//     never a secret's value);
//   - write: read, plus env.set and env.use.
//
// The console gives read to every team role and write to admins and
// developers (console/mcp_scope.go: write is neither read nor propose, so
// a contributor never gets it). Whether an AI may send a secret's value
// is the team's choice (model.TeamSettingAISecretValues, off unless a
// team admin turns it on in the console): off, a secret's name may be
// added with no value, and a value is refused with EnvAISecretRefusal.
// Nothing here restarts the app: apps.restart is the AI's explicit call.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The env bundle's scopes, and so its grants env:read and env:write.
const (
	EnvBundleName = "env"
	EnvReadScope  = "read"
	EnvWriteScope = "write"
)

// envTarget's arguments, shared by every tool.
const envAppProps = `"app":{"type":"string","description":"The site's name, from apps.list or hatchyard.where"},` +
	`"component":{"type":"string","description":"Which built part, for a site with more than one; left out for a site with one"}`

// EnvBundle is the built-in env bundle.
func EnvBundle(g *Gateway) Bundle {
	read := []string{EnvListTool, EnvVersionsTool}
	write := append(append([]string{}, read...), EnvSetTool, EnvUseTool)
	appSchema := json.RawMessage(`{"type":"object","properties":{` + envAppProps + `},"required":["app"],"additionalProperties":false}`)
	setSchema := json.RawMessage(`{"type":"object","properties":{` + envAppProps + `,` +
		`"base_version":{"type":"integer","minimum":0,"description":"saved_version from env.list: the change is refused as stale if another was saved since"},` +
		`"set":{"type":"object","description":"Variables to add or change, by name (letters, digits and _): {\"value\": \"...\", \"secret\": true|false}. A secret with no value keeps its old one; a new secret with no value is listed as needing one.",` +
		`"additionalProperties":{"type":"object","properties":{"value":{"type":"string"},"secret":{"type":"boolean"}},"additionalProperties":false}},` +
		`"remove":{"type":"array","items":{"type":"string"},"description":"Names of variables to remove"},` +
		`"note":{"type":"string","description":"Why, for the history"}` +
		`},"required":["app","base_version"],"additionalProperties":false}`)
	useSchema := json.RawMessage(`{"type":"object","properties":{` + envAppProps + `,` +
		`"version":{"type":"integer","minimum":1,"description":"The version from env.versions to use again"}},"required":["app","version"],"additionalProperties":false}`)
	return Bundle{
		Name: EnvBundleName,
		Tools: []Tool{
			{Name: EnvListTool, InputSchema: appSchema,
				Description: "List a site's environment variables: names, plain values, which are secret (a secret's value is never shown), the saved version (base_version for env.set), and whether the app has them: written_version is on the server, restarted_version is what the running app was last restarted with.",
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					t, err := g.envToolTarget(ctx, args)
					if err != nil {
						return nil, err
					}
					env, err := g.readEnv(t, true)
					if err != nil {
						return nil, err
					}
					return json.Marshal(env)
				}},
			{Name: EnvVersionsTool, InputSchema: appSchema,
				Description: "A site's environment history, newest first: each saved version with who, when, its note and the names it added, changed and removed. Never a value.",
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					t, err := g.envToolTarget(ctx, args)
					if err != nil {
						return nil, err
					}
					list, err := g.AppEnvVersions(ctxOf(ctx), t.app.ID, t.component)
					if err != nil {
						return nil, err
					}
					return json.Marshal(map[string]any{"versions": list})
				}},
			{Name: EnvSetTool, InputSchema: setSchema,
				Description: "Set or remove a site's environment variables, read by the app when it runs; a build also gets each plain one its Dockerfile declares with ARG, never a secret. The change is saved as a new version and put on the server when its change goes live (" + model.ChangeWaitsNote + "); the running app takes it at its next restart, which this does not do: call apps.restart when the person wants it now. " +
					"Names use letters, digits and _ (lower case too, such as http_proxy); names the site's template sets are refused. Names with words such as KEY, TOKEN or SECRET are secret by default; a secret's value is never shown again. " +
					"Your team may keep secret values out of AI chats: then add the secret's name with no value and ask the person to paste it in the console under Environment.",
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						App         string               `json:"app"`
						Component   string               `json:"component"`
						BaseVersion *int                 `json:"base_version"`
						Set         map[string]EnvChange `json:"set"`
						Remove      []string             `json:"remove"`
						Note        string               `json:"note"`
					}
					if err := strictJSON(args, &in); err != nil || in.BaseVersion == nil {
						return nil, errors.New("the arguments must be app, component, base_version (saved_version from env.list), set ({NAME: {value, secret}}), remove (names) and note")
					}
					defer clear(in.Set)
					c := ctxOf(ctx)
					a, err := g.siteApp(c, in.App)
					if err != nil {
						return nil, err
					}
					env, err := g.PatchAppEnv(c, mcpChanger(c), a.ID, in.Component, EnvPatch{BaseVersion: *in.BaseVersion, Set: in.Set, Remove: in.Remove, Note: in.Note})
					if err != nil {
						return nil, err
					}
					return envToolAnswer(env, fmt.Sprintf("Saved as version %d. The app uses these from its next restart (apps.restart), or when it next starts.", env.SavedVersion))
				}},
			{Name: EnvUseTool, InputSchema: useSchema,
				Description: "Use an earlier version of a site's environment again, from env.versions: it is saved as a new version with that content and put on the server when its change goes live (" + model.ChangeWaitsNote + "); the running app takes it at its next restart (apps.restart).",
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						App       string `json:"app"`
						Component string `json:"component"`
						Version   int    `json:"version"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments must be app, component and version")
					}
					c := ctxOf(ctx)
					a, err := g.siteApp(c, in.App)
					if err != nil {
						return nil, err
					}
					env, err := g.UseAppEnvVersion(c, mcpChanger(c), a.ID, in.Component, in.Version)
					if err != nil {
						return nil, err
					}
					return envToolAnswer(env, fmt.Sprintf("Version %d is used again, saved as version %d. The app uses it from its next restart (apps.restart).", in.Version, env.SavedVersion))
				}},
		},
		Scopes: map[string][]string{EnvReadScope: read, EnvWriteScope: write},
	}
}

// envToolTarget reads app and component from args and finds the
// component.
func (g *Gateway) envToolTarget(ctx HandlerContext, args json.RawMessage) (envTarget, error) {
	if err := g.needSecrets(); err != nil {
		return envTarget{}, err
	}
	var in struct {
		App       string `json:"app"`
		Component string `json:"component"`
	}
	if err := strictJSON(args, &in); err != nil {
		return envTarget{}, errors.New("the arguments must be app and component")
	}
	a, err := g.siteApp(ctxOf(ctx), in.App)
	if err != nil {
		return envTarget{}, err
	}
	return g.envAppTarget(a, in.Component)
}

// mcpChanger is the AI that makes a change.
func mcpChanger(ctx context.Context) envChanger {
	key, _ := keyFrom(ctx)
	return envChanger{key: key.Name, by: RequestedByMCP + key.Name, ai: true}
}

// envToolAnswer is a tool's answer: the environment and a sentence.
func envToolAnswer(env AppEnv, msg string) (json.RawMessage, error) {
	if env.Problem != "" {
		msg += " " + env.Problem
	}
	out := map[string]any{"environment": env}
	if env.Change != nil {
		// The version waits for its change: written to the server once
		// the change goes live.
		out["change"], out["state"], out["state_words"], out["done"] = env.Change.Change, env.Change.State, env.Change.Words, false
		if !env.Change.GoesLiveAt.IsZero() {
			out["goes_live_at"] = env.Change.GoesLiveAt.UTC().Format(time.RFC3339)
		}
		msg += fmt.Sprintf(" It goes on the server when change #%d goes live: %s", env.Change.Change, env.Change.Words)
	} else {
		out["done"] = true
	}
	out["message"] = msg
	return json.Marshal(out)
}
