package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// AppsBundle is the built-in bundle that lets an AI see and install apps:
//
//   - read:   apps.list, apps.get, apps.allow_from, apps.access
//     (reading who can reach or open an app; changing either needs
//     admin, apps_allow.go and apps_access.go) and apps.incidents (the
//     times an app's address was not answering, probe.go)
//   - deploy: read, plus apps.install, apps.restart, apps.stop, apps.start
//   - admin:  deploy, plus apps.remove, and changing who can reach an app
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
		`"config":{"type":"object","additionalProperties":{"type":"string"},"description":"The recipe's plain settings, by name"},` +
		`"secrets":{"type":"object","additionalProperties":{"type":"string"},"description":"The recipe's secret settings, by name, such as admin_password. Write-only: never shown or logged."}` +
		`},"required":["recipe","name"],"additionalProperties":false}`)
	setSecretSchema := json.RawMessage(`{"type":"object","properties":{` +
		`"app":{"type":"string","description":"The app's name"},` +
		`"name":{"type":"string","description":"The secret setting's name, such as admin_password"},` +
		`"value":{"type":"string","description":"Its value. Write-only: never shown or logged."}` +
		`},"required":["app","name","value"],"additionalProperties":false}`)
	controlSchema := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The app's name"}},"required":["name"],"additionalProperties":false}`)
	removeSchema := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The app's name"},"purge":{"type":"boolean","description":"Delete the app's data at once. Without it the data is kept until the app is removed again with purge."}},"required":["name"],"additionalProperties":false}`)
	allowSchema := json.RawMessage(`{"type":"object","properties":{` +
		`"name":{"type":"string","description":"The app's name"},` +
		`"mode":{"type":"string","enum":["anyone","networks","` + AllowPrivateNetworkWord + `"],"description":"Leave out to read who can reach the app. anyone: every network. networks: only the networks in allow_from; with none listed, nobody can reach it. ` + AllowPrivateNetworkWord + `: only through the team's private network (its office connectors and people's VPN devices, network.status), with no allow_from."},` +
		`"allow_from":{"type":"array","maxItems":` + fmt.Sprint(model.MaxAllowEntries) + `,"description":"With mode networks: the networks that may reach the app, replacing the list. A network is an address (203.0.113.10) or a range (203.0.113.0/24, 2001:db8::/48), with a label such as Head office.",` +
		`"items":{"type":"object","properties":{"cidr":{"type":"string"},"label":{"type":"string","maxLength":` + fmt.Sprint(model.MaxAllowLabel) + `}},"required":["cidr"],"additionalProperties":false}}` +
		`},"required":["name"],"additionalProperties":false}`)
	accessSchema := json.RawMessage(`{"type":"object","properties":{` +
		`"name":{"type":"string","description":"The app's name"},` +
		`"access":{"type":"string","enum":["anyone","members"],"description":"Leave out to read who can open the app. anyone: anyone with its address. members: only your team's members, after they sign in with Hatchyard."},` +
		`"member_scope":{"type":"string","enum":["team","listed"],"description":"With members access: team lets everyone on the team in; listed lets in only the people in members (with nobody listed, only team admins). Left out, it stays as it is; a private app starts with team."},` +
		`"members":{"type":"array","maxItems":` + fmt.Sprint(model.MaxMembers) + `,"items":{"type":"string"},"description":"The email addresses of the team members who may open it when member_scope is listed, replacing the list. Team admins can always open it. Not with members_add or members_remove."},` +
		`"members_add":{"type":"array","maxItems":` + fmt.Sprint(model.MaxMembers) + `,"items":{"type":"string"},"description":"Email addresses to add to the list, as it is when saved."},` +
		`"members_remove":{"type":"array","maxItems":` + fmt.Sprint(model.MaxMembers) + `,"items":{"type":"string"},"description":"Email addresses to take off the list, as it is when saved. With member_scope listed, taking off the last person leaves team admins only."}` +
		`},"required":["name"],"additionalProperties":false}`)
	incidentsSchema := json.RawMessage(`{"type":"object","properties":{` +
		`"app":{"type":"string","description":"The app's name; leave out for every app"},` +
		`"open_only":{"type":"boolean","description":"Only the incidents still open: the address is not answering now"}` +
		`},"additionalProperties":false}`)
	read := []string{"apps.list", "apps.get", "apps.allow_from", "apps.access", "apps.incidents"}
	deploy := append(append([]string{}, read...), "apps.install", "apps.set_secret", "apps.restart", "apps.stop", "apps.start")
	admin := append(append([]string{}, deploy...), "apps.remove")
	return Bundle{
		Name: "apps",
		Tools: []Tool{
			{Name: "apps.list", Description: "List the apps on this stack: " + listWords + ". A removed app whose data is kept is listed with data_kept: its data stays until it is removed again with purge. One removed with its data is not listed.", InputSchema: json.RawMessage(`{"type":"object"}`),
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
			{Name: "apps.get", Description: "One app's " + getWords + ", and which credentials are bound (never their values). " +
				"For a site built from its own code (a template install), build is the newest build of its repository: state (queued, running, succeeded, failed, cancelled), commit, " +
				"and for a failed one the end of its log in log_tail; next says what to do. Check it after sites.upload or a push. " +
				"An install whose setup stopped has state needs-setup: message says why, in words to show the person, and next what you do about it.", InputSchema: nameSchema,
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
					v := g.viewOf(a)
					c := ctxOf(ctx)
					v.Build = g.appBuild(c, mcpKeyName(c), a)
					return json.Marshal(v)
				}},
			{Name: "apps.incidents", Description: "The times an app's public address was not answering, newest first: when each started and ended (no ended_at: still open), why (cause: not_found, server_error, client_error, timeout, tls, dns, refused or no_deploy), a sentence saying what was seen, the last HTTP status and how many checks failed. Hatchyard checks each running app's address every minute; three failed checks in a row open an incident and two good ones end it. Ended incidents are kept 90 days.", InputSchema: incidentsSchema,
				Handler: g.mcpIncidents},
			{Name: "apps.install", Description: "Install an app from a recipe, or install again an app that was removed. " + model.ChangeWaitsNote + " Secret settings (such as an admin password) go in secrets: they are stored sealed and never shown or logged. " + aiSecretsNote + " Credentials from the team's vault are never passed here: a recipe that needs one installs only after a person binds it in the console.", InputSchema: installSchema,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Recipe  string            `json:"recipe"`
						Name    string            `json:"name"`
						Size    string            `json:"size"`
						Config  map[string]string `json:"config"`
						Secrets map[string]string `json:"secrets"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments must be recipe, name, size, config and secrets (objects of strings)")
					}
					defer clear(in.Secrets)
					return g.mcpInstall(ctxOf(ctx), in.Recipe, in.Name, in.Size, in.Config, in.Secrets)
				}},
			{Name: "apps.set_secret", Description: "Set one secret setting of an app, such as admin_password: the value is stored sealed and never shown or logged. An app that is installed is deployed again to take it. " + model.ChangeWaitsNote + " " + aiSecretsNote, InputSchema: setSecretSchema,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						App   string `json:"app"`
						Name  string `json:"name"`
						Value string `json:"value"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments must be app, name and value")
					}
					defer func() { in.Value = "" }()
					return g.mcpSetSecret(ctxOf(ctx), in.App, in.Name, in.Value)
				}},
			{Name: "apps.allow_from", Description: "Read or set who can reach an app's addresses: anyone, only the networks listed (a client's office, for example), or only through the team's private network (" + AllowPrivateNetworkWord + ", which needs the network on with a connector or VPN device: network.status). With only name it reads the setting. With mode it sets it: networks with allow_from replaces the list, networks alone keeps it, and an empty allow_from means nobody yet. The app is deployed again to apply it, so a stopped app must be started first. Ranges wider than /8 (IPv4) or /16 (IPv6) are refused; only a team admin's key or token may change it. Anyone else gets a plain 403 page, and a sleeping app is not woken for them. Every change is kept in the app's history.", InputSchema: allowSchema,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Name      string        `json:"name"`
						Mode      *string       `json:"mode"`
						AllowFrom *[]AllowEntry `json:"allow_from"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments must be name, and to change it mode and allow_from (a list of cidr and label)")
					}
					return g.mcpAllowFrom(ctxOf(ctx), in.Name, in.Mode, in.AllowFrom)
				}},
			{Name: "apps.access", Description: "Read or set who can open an app: anyone with its address, or only your team's members after they sign in with Hatchyard, either everyone on the team (member_scope team) or only the people listed by email (member_scope listed). Team admins can always open it. With only name it reads the setting. member_scope and members change who on the team and apply at once; changing access deploys the app again, so a stopped app must be started first. The parts an app must keep open (webhooks, a tracking script, public forms) stay open. Only a team admin's key or token may change it, and every change is kept in the app's history.", InputSchema: accessSchema,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Name          string    `json:"name"`
						Access        *string   `json:"access"`
						MemberScope   *string   `json:"member_scope"`
						Members       *[]string `json:"members"`
						MembersAdd    *[]string `json:"members_add"`
						MembersRemove *[]string `json:"members_remove"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments must be name, and to change it access, member_scope (team or listed), and members or members_add and members_remove (lists of email addresses)")
					}
					return g.mcpAccess(ctxOf(ctx), in.Name, in.Access, in.MemberScope, in.Members, in.MembersAdd, in.MembersRemove)
				}},
			{Name: "apps.restart", Description: "Restart a running app: its pods are replaced and it keeps running.", InputSchema: controlSchema,
				Handler: g.mcpAppControl("restart", g.RestartApp, "The restart has started; the app keeps running.")},
			{Name: "apps.stop", Description: "Stop an app until it is started again: it uses no CPU or memory, its address says it is stopped, and its data and backups stay. Refused while other apps use it.", InputSchema: controlSchema,
				Handler: g.mcpAppControl("stop", g.StopApp, "The app is stopped. Start it with apps.start.")},
			{Name: "apps.start", Description: "Start an app that was stopped. Nothing happens for an app that runs.", InputSchema: controlSchema,
				Handler: g.mcpAppControl("start", g.StartApp, "The app is starting; check on it with apps.get.")},
			{Name: "apps.remove", Description: "Remove an app, or a template install made with templates.install (the ArgoCD applications it made go first; its Git repository stays; one made in the console is removed there). With purge its data is deleted at once; without, its data is kept until it is removed again with purge. A removal waits for approval, unless you act as an admin, then goes live at once, outside the change windows but never during a freeze. An install that only waits for its own change is removed all the same (that change is closed); one that is building or being set up is refused with what it is doing and what to do.", InputSchema: removeSchema,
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
					if a.Template != "" {
						return g.removeTemplateApp(c, mcpKeyName(c), a, in.Purge)
					}
					hc := withInstallHold(c, model.ChangeKindRemove, "Remove "+a.Name+".")
					req, err := g.QueueInstall(hc, mcpKeyName(c), InstallInput{Kind: "recipe", Action: "remove", App: a.ID, Purge: in.Purge, RequestedBy: RequestedByMCP + mcpKeyName(c)})
					if err != nil {
						return nil, err
					}
					return g.requestAnswer(map[string]any{"app": g.viewOf(a), "request": req.ID}, req, "The remove is queued; the agent on the box runs it.")
				}},
		},
		Scopes: map[string][]string{"read": read, "deploy": deploy, "admin": admin},
	}
}

// mcpAllowFrom reads who can reach an app or, with mode, sets it. Setting
// it needs the apps:admin grant: only team admins' keys and tokens carry
// it (the console gives it by role).
func (g *Gateway) mcpAllowFrom(ctx context.Context, name string, mode *string, from *[]AllowEntry) (json.RawMessage, error) {
	a, err := g.AppByName(ctx, name)
	if err != nil {
		return nil, err
	}
	if gone(a) {
		return nil, fmt.Errorf("there is no app %s: it was removed with its data", a.Name)
	}
	view := func(a App, note string) (json.RawMessage, error) {
		out := map[string]any{"name": a.Name, "allow_mode": allowModeWord(a.AllowMode), "allow_from": a.AllowFrom}
		if a.AllowMode == AllowNetworks && len(a.AllowFrom) == 0 {
			out["message"] = "Nobody can reach it yet. Add the networks that may."
		}
		if note != "" {
			out["message"] = note
		}
		return json.Marshal(out)
	}
	if mode == nil && from == nil {
		return view(a, "")
	}
	k, _ := keyFrom(ctx)
	if !slices.Contains(k.Grants, AppsAdminGrant) {
		return nil, errors.New("only a team admin can change who can reach an app; this key or token is not a team admin's. Ask a team admin, or have them change it in the console")
	}
	m := AllowNetworks
	if mode != nil {
		m = *mode
	}
	// The AI's word and the stored one alike: whichever it sends, an app
	// is made private only when someone could reach it then.
	if w := strings.ToLower(strings.TrimSpace(m)); w == AllowPrivateNetworkWord || w == AllowTunnel {
		if err := g.privateNetworkUsable(ctx); err != nil {
			return nil, err
		}
		m = AllowTunnel
	}
	var list []AllowEntry // nil: networks keeps the app's own list
	if from != nil {
		if list = *from; list == nil {
			list = []AllowEntry{}
		}
	}
	res, err := g.SetAppAllow(withInstallHold(ctx, model.ChangeKindSettings, "Change who can reach "+a.Name+"."), k.Name, a.ID, m, list)
	if err != nil {
		return nil, err
	}
	note := res.Note
	if res.App.AllowMode == AllowNetworks && len(res.App.AllowFrom) == 0 {
		note += " Nobody can reach it yet. Add the networks that may."
	}
	return view(res.App, note)
}

// AllowPrivateNetworkWord is the word an AI uses for an app reached only
// through the team's private network (stored as AllowTunnel).
const AllowPrivateNetworkWord = "private_network"

// allowModeWord is an app's allow mode as an AI reads and sets it.
func allowModeWord(mode string) string {
	if mode == AllowTunnel {
		return AllowPrivateNetworkWord
	}
	return mode
}

// privateNetworkUsable refuses making an app private while nobody could
// reach it then: the network off, or no connector or VPN device yet (the
// console's rule, netNoDevicesText).
func (g *Gateway) privateNetworkUsable(ctx context.Context) error {
	v, err := g.Network(ctx)
	if err != nil {
		return err
	}
	if !v.Enabled || len(v.Connectors)+len(v.People) == 0 {
		return refuse(http.StatusConflict, "nobody could reach the app through the private network yet: it needs the network on with a connector or a VPN device. %s Nothing was changed.", NetworkConsoleOnlyText)
	}
	return nil
}

// mcpAccess reads who may open an app or, with access or members, sets
// it. Setting it needs the apps:admin grant. People are given and shown
// by email, resolved through the console's list of the team's members.
func (g *Gateway) mcpAccess(ctx context.Context, name string, access, scope *string, members, add, remove *[]string) (json.RawMessage, error) {
	a, err := g.AppByName(ctx, name)
	if err != nil {
		return nil, err
	}
	if gone(a) {
		return nil, fmt.Errorf("there is no app %s: it was removed with its data", a.Name)
	}
	view := func(a App, note string) (json.RawMessage, error) {
		out := map[string]any{"name": a.Name, "access": a.Access}
		if a.Access == AccessMembers {
			out["member_scope"] = curScope(a)
			switch {
			case curScope(a) == MemberScopeTeam:
				out["members"] = "everyone on the team"
			case len(a.Members) == 0:
				out["members"] = "team admins only: nobody else is listed"
			default:
				people := []map[string]any{}
				team, _ := g.DoorMembers(ctx)
				for _, id := range a.Members {
					p := map[string]any{"id": id}
					for _, m := range team {
						if m.ID == id {
							p["email"], p["name"] = m.Email, m.Name
						}
					}
					people = append(people, p)
				}
				out["members"] = people
			}
		}
		if g.accessFixed() && a.Access != AccessMembers {
			out["message"] = accessNoDoorText
			if g.ipMode() {
				out["message"] = accessIPModeText
			}
		}
		if note != "" {
			out["message"] = note
		}
		return json.Marshal(out)
	}
	if access == nil && scope == nil && members == nil && add == nil && remove == nil {
		return view(a, "")
	}
	k, _ := keyFrom(ctx)
	if !slices.Contains(k.Grants, AppsAdminGrant) {
		return nil, errors.New("only a team admin can change who can open an app; this key or token is not a team admin's. Ask a team admin, or have them change it in the console")
	}
	var team []DoorMember
	resolve := func(emails *[]string) (*[]int64, error) {
		if emails == nil {
			return nil, nil
		}
		if team == nil {
			var err error
			if team, err = g.DoorMembers(ctx); err != nil {
				return nil, err
			}
		}
		list := []int64{}
		for _, e := range *emails {
			found := false
			for _, m := range team {
				if strings.EqualFold(strings.TrimSpace(e), m.Email) {
					list, found = append(list, m.ID), true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("%s is not a member of the team; invite them in the console first", e)
			}
		}
		return &list, nil
	}
	ids, err := resolve(members)
	if err != nil {
		return nil, err
	}
	addIDs, err := resolve(add)
	if err != nil {
		return nil, err
	}
	removeIDs, err := resolve(remove)
	if err != nil {
		return nil, err
	}
	res, err := g.SetAppAccess(withInstallHold(ctx, model.ChangeKindSettings, "Change who can open "+a.Name+"."), k.Name, a.ID, AccessChange{Access: access, MemberScope: scope, Members: ids, MembersAdd: addIDs, MembersRemove: removeIDs})
	if err != nil {
		return nil, err
	}
	return view(res.App, res.Note)
}

// AppsAdminGrant is the grant that may change who can reach an app.
const AppsAdminGrant = "apps:admin"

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
	Name     string            `json:"name"`
	Recipe   string            `json:"recipe,omitempty"`
	Template string            `json:"template,omitempty"`
	Version  string            `json:"version"`
	Size     string            `json:"size,omitempty"`
	Config   map[string]string `json:"config"`
	State    string            `json:"state"`
	Message  string            `json:"message,omitempty"`
	// Next is what the AI does about an install whose run stopped: the
	// tools to use and the tool to call again. Message is for the
	// customer and never names a tool; a client shows Message and passes
	// Next to its AI.
	Next        string   `json:"next,omitempty"`
	URLs        []string `json:"urls"`
	Credentials []string `json:"credentials_bound"`
	// DataKept says a removed app's data is kept. It has no day: the
	// data stays until the app is removed again with purge.
	DataKept bool `json:"data_kept,omitempty"`
	// Progress is a template install's run that an AI started
	// (templates.install, apps.remove): its steps and how far it got.
	Progress *templateProgress `json:"progress,omitempty"`
	// Build is a template install's newest build, in apps.get only
	// (appBuild): apps.list would read the builds once per app.
	Build *model.AppBuild `json:"build,omitempty"`
	// Health is whether the app's public address answers (probe.go), the
	// same object the console reads.
	Health *AppHealth `json:"health,omitempty"`
}

// gone reports whether a is removed with nothing of it kept: removed with
// its data, or with nothing on the server to keep. The AI's list leaves
// it out; the record stays until the console forgets it.
func gone(a App) bool { return a.State == "removed" && !a.DataKept }

// oldKeptUntilRe finds the deletion day older agents put in the message
// of a removed app whose data is kept. Nothing deletes kept data any
// more, so that day is not true: viewOf words it as it is now.
var oldKeptUntilRe = regexp.MustCompile(`the data is kept until \d{4}-\d{2}-\d{2}`)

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
		State: a.State, Message: a.Message, URLs: a.URLs(), Credentials: needs, Health: a.Health}
	if a.Template != "" {
		v.Template, v.Progress = a.Template, g.progressOf(a.ID)
		// An install whose run stopped is not still setting up: it waits
		// for the same tool to be called again, so it needs input. The
		// run's reason, in the customer's words, is its message; what the
		// AI does about it is Next.
		if p := v.Progress; p != nil && p.Action == runInstall && p.State == runFailed {
			v.State, v.Message, v.Next = appNeedsInput, p.Detail, p.Next
		}
	}
	if a.State == "removed" && a.DataKept {
		v.DataKept = true
		v.Message = oldKeptUntilRe.ReplaceAllString(a.Message, "its data is kept until you delete it")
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
func (g *Gateway) mcpInstall(ctx context.Context, recipe, name, size string, config, secrets map[string]string) (json.RawMessage, error) {
	keyName := mcpKeyName(ctx)
	// Refused before an app is recorded: while the workspace is held
	// (hold.go) nothing is installed.
	if err := g.refuseHeld(); err != nil {
		return nil, err
	}
	// Every secret is checked before anything is recorded.
	if len(secrets) > 0 {
		if g.aiKeepsSecretsOut(mcpChanger(ctx)) {
			return nil, refuse(http.StatusBadRequest, "%s", AppAISecretRefusal)
		}
		r, err := g.recipe(recipe)
		if err != nil {
			return nil, err
		}
		for n, v := range secrets {
			if err := checkSecretSetting(r, n, v); err != nil {
				return nil, err
			}
		}
	}
	a, err := g.AppByName(ctx, name)
	switch {
	case err == nil:
		if a.Recipe != recipe {
			if keepsData(a) {
				return nil, errors.New(keptDataHoldsName(a, fmt.Sprintf("To install %s again with its data, call apps.install with recipe %s and name %s", a.Name, a.Recipe, a.Name)))
			}
			return nil, fmt.Errorf("an app named %s already exists with recipe %s; choose another name", name, a.Recipe)
		}
		if a.State != "new" && a.State != "removed" && a.State != "failed" {
			return nil, fmt.Errorf("app %s is already %s", name, a.State)
		}
		if (size != "" && size != a.Size) || (len(config) > 0 && !maps.Equal(config, a.Config)) {
			return nil, fmt.Errorf("app %s was recorded with other settings; change them in the console, or install it again without size and config", name)
		}
	case isNotFound(err):
		a, err = g.CreateApp(ctx, keyName, AppInput{Name: name, Recipe: recipe, Size: size, Config: config, CreatedBy: RequestedByMCP + keyName})
		if err != nil {
			return nil, g.toolCapacity(ctx, keyName, name, err)
		}
	default:
		return nil, err
	}
	for _, n := range sortedKeys(secrets) {
		if err := g.PutAppCredential(ctx, keyName, a.ID, recipes.SettingsNeed+"."+settingName(n), []byte(secrets[n])); err != nil {
			return nil, err
		}
	}
	hc := withInstallHold(ctx, model.ChangeKindInstall, "Install "+a.Name+" ("+a.Recipe+").")
	req, err := g.QueueInstall(hc, keyName, InstallInput{Kind: "recipe", Action: "add", App: a.ID, RequestedBy: RequestedByMCP + keyName})
	if err != nil {
		return nil, err
	}
	return g.requestAnswer(map[string]any{"app": g.viewOf(a), "request": req.ID}, req, "The install is queued; the agent on the box runs it. Check on it with apps.get.")
}

func isNotFound(err error) bool {
	var qe *queueError
	return errors.As(err, &qe) && qe.status == 404
}

// settingName is a secret setting's name without the "settings." an AI
// may put before it (the name it is kept under).
func settingName(n string) string { return strings.TrimPrefix(n, recipes.SettingsNeed+".") }

// checkSecretSetting checks one secret setting an AI sends. Its error
// never quotes the value.
func checkSecretSetting(r *recipes.Recipe, name, value string) error {
	n := settingName(name)
	if c, ok := r.Config[n]; ok && !c.Secret {
		return fmt.Errorf("setting %s of %s is not secret; give it in config", n, r.Name)
	}
	if err := recipes.CheckSetting(r, n, value); err != nil {
		secret := r.SecretSettings()
		if len(secret) == 0 {
			return fmt.Errorf("%s has no secret settings", r.Name)
		}
		return fmt.Errorf("%v; the secret settings of %s are %s", err, r.Name, strings.Join(secret, ", "))
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// mcpSetSecret stores one secret setting of an app. An app that is
// installed is deployed again as it is, so it takes the value; a stopped
// one is deployed when it starts.
func (g *Gateway) mcpSetSecret(ctx context.Context, appName, name, value string) (json.RawMessage, error) {
	if g.aiKeepsSecretsOut(mcpChanger(ctx)) {
		return nil, refuse(http.StatusBadRequest, "%s", AppAISecretRefusal)
	}
	keyName := mcpKeyName(ctx)
	a, err := g.AppByName(ctx, appName)
	if err != nil {
		return nil, err
	}
	if a.Template != "" {
		return nil, fmt.Errorf("%s is a template install; its inputs are given when it is installed", a.Name)
	}
	if a.State == "removing" || gone(a) {
		return nil, fmt.Errorf("app %s is %s, so there is nothing to set", a.Name, a.State)
	}
	r, err := g.appRecipe(a)
	if err != nil {
		return nil, err
	}
	if err := checkSecretSetting(r, name, value); err != nil {
		return nil, err
	}
	n := settingName(name)
	deployed := appDeployed(a)
	if !neverPlaced(a) && g.callerHeld(ctx) {
		// What runs takes it only through a change: saved as pending,
		// which no deploy reads (a start of a stopped app, a wake from
		// sleep included), until the change goes live.
		chp, err := g.SetAppCredential(ctx, keyName, a.ID, recipes.SettingsNeed+"."+n, []byte(value))
		if err != nil {
			return nil, err
		}
		ch := *chp
		a, err = g.GetApp(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		ans := map[string]any{"app": g.viewOf(a), "secret": n}
		addChange(ans, ch)
		msg := "Saved and live. A running app is deployed again to take it; a stopped one takes it when it is started."
		if ch.State != model.ChangeLive {
			msg = "Saved, not live yet: the app keeps its current value until the change goes live. " + heldMessage(ch, "")
		}
		ans["message"] = strings.TrimSpace(msg)
		return json.Marshal(ans)
	}
	if err := g.PutAppCredential(ctx, keyName, a.ID, recipes.SettingsNeed+"."+n, []byte(value)); err != nil {
		return nil, err
	}
	msg := "Saved. It is used when the app is installed."
	if deployed {
		msg = g.redeployForSecret(ctx, keyName, a, n)
	}
	a, err = g.GetApp(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	return g.requestAnswer(map[string]any{"app": g.viewOf(a), "secret": n, "done": true}, InstallRequest{}, msg)
}

// redeployForSecret deploys app a again to take its secret setting n,
// now live; the plain words of how that went.
func (g *Gateway) redeployForSecret(ctx context.Context, keyName string, a App, n string) string {
	_, err := g.QueueInstall(ctx, keyName, InstallInput{Kind: "recipe", Action: "upgrade", App: a.ID, RequestedBy: RequestedByMCP + keyName + ", for its secret setting " + n})
	switch {
	case err == nil:
		return "Saved. The app is being deployed again to take it; check on it with apps.get. An app that made its admin on its first start keeps that admin's password: change it in the app."
	case RefusalReason(err) == ReasonAppStopped:
		return "Saved. The app is stopped; it takes the value when it is started."
	}
	return "Saved, but the app could not be deployed again yet (" + strings.TrimSuffix(sentenceOf(err), ".") + "). It takes the value on its next deploy."
}
