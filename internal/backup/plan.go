package backup

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Kind is how an item is backed up.
type Kind string

const (
	// KindHook streams a dump from a command in the item's pod.
	KindHook Kind = "hook"
	// KindFiles copies the item's volumes file by file.
	KindFiles Kind = "files"
	// KindGateway is the gateway's database and master key, in one tar.
	KindGateway Kind = "gateway"
)

// GatewayItemID is the gateway's item id.
const GatewayItemID = "gateway"

// itemIDRe is an item id: app:<32 hex>[/<alias>...], a tool's name or gateway.
var itemIDRe = regexp.MustCompile(`^(app:[0-9a-f]{32}(/[a-z][a-z0-9-]{0,30}){0,3}|[a-z][a-z0-9-]{0,40})$`)

// ValidItemID reports whether s is shaped like an item id.
func ValidItemID(s string) bool { return itemIDRe.MatchString(s) }

// Item is one thing backed up on its own.
type Item struct {
	ID        string
	Title     string
	Namespace string
	Kind      Kind
	// Selector picks the item's pod (key=value), and Container the
	// container a hook runs in.
	Selector  string
	Container string
	// Command writes the dump to stdout; Restore reads it from stdin
	// (empty: Hatchyard cannot put it back by itself). Name is the dump's
	// file name in the snapshot.
	Command, Restore []string
	Name             string
	// Claims are the volumes a files item copies; User is the uid the
	// backup pod reads them as (0: root). Exclude patterns are relative
	// to a volume's root.
	Claims  []Claim
	User    int64
	Exclude []string
	// MustSnapshot makes a snapshot before an upgrade mandatory
	// (recipe upgrade.backup).
	MustSnapshot bool
}

// Claim is one volume of a files item, and the paths in it to copy
// (relative to its root; none means all of it). Dir is the volume's name
// in the snapshot: the recipe's volume name or the tool's claim, so a
// snapshot fits the same app on another box whatever the app is called.
type Claim struct {
	Name  string
	Dir   string
	Paths []string
}

// Restorable reports whether Hatchyard can put the item back by itself.
func (it Item) Restorable() bool {
	switch it.Kind {
	case KindHook:
		return len(it.Restore) > 0
	case KindFiles:
		return true
	}
	return false
}

// How says in words how the item is backed up.
func (it Item) How() string {
	switch it.Kind {
	case KindHook:
		if len(it.Restore) > 0 {
			return "database dump"
		}
		return "tool dump"
	case KindGateway:
		return "gateway database and key"
	}
	return "files"
}

// tag is the restic tag that marks the item's snapshots.
func (it Item) tag() string { return "item=" + it.ID }

// baseStatus is the item's status line before anything is known.
func (it Item) baseStatus() model.BackupItem {
	return model.BackupItem{ID: it.ID, Title: it.Title, How: it.How(), RunsAsRoot: it.Kind == KindFiles && it.User == 0, Restorable: it.Restorable()}
}

// appSelectorKey is the pod label the engine's generator puts on an app's
// pods (generate.LabelApp), and appContainer its container's name.
const (
	appSelectorKey = "hatchyard.dev/app"
	appContainer   = "app"
)

// ErrNotInCatalog is an app whose recipe is no longer in the catalog.
var ErrNotInCatalog = errors.New("this app is no longer in the catalog")

// AppItems are the items of one app: the app itself when it keeps data,
// and each dependency (requires) that does, in the app's namespace. all is
// the recipe catalog the app was deployed from.
//
// An app whose recipe was taken out of the catalog has no items: which of
// its volumes hold data, and as which user, is in the recipe. AppItems
// says so with an error that wraps ErrNotInCatalog.
func AppItems(app model.App, all map[string]*recipes.Recipe) ([]Item, error) {
	rec, ok := all[app.Recipe]
	if !ok {
		return nil, fmt.Errorf("%w: app %s (recipe %s) is not backed up, because Hatchyard no longer knows which of its volumes hold its data. It keeps running; you can remove it or keep it", ErrNotInCatalog, app.Name, app.Recipe)
	}
	var out []Item
	var walk func(r *recipes.Recipe, name, id, title string, depth int) error
	walk = func(r *recipes.Recipe, name, id, title string, depth int) error {
		if depth > 3 {
			return fmt.Errorf("app %s requires apps more than 3 deep", app.Name)
		}
		if r.HasData() {
			out = append(out, recipeItem(r, app.Namespace, name, id, title))
		}
		for _, q := range r.Requires {
			if depth == 0 {
				it, shared, err := sharedItem(app, q.As, id+"/"+q.As, title+" ("+q.As+")", all)
				if err != nil {
					return err
				}
				if shared {
					out = append(out, it)
					continue
				}
			}
			dep, ok := all[q.Recipe]
			if !ok {
				return fmt.Errorf("the recipe %s that app %s requires is not built into hatchyard on this box", q.Recipe, app.Name)
			}
			if err := walk(dep, recipes.DependencyApp(name, q.As), id+"/"+q.As, title+" ("+q.As+")", depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(rec, app.Name, "app:"+app.ID, app.Name, 0); err != nil {
		return nil, err
	}
	return out, nil
}

func recipeItem(r *recipes.Recipe, ns, name, id, title string) Item {
	it := Item{ID: id, Title: title, Namespace: ns, Selector: appSelectorKey + "=" + name, Container: appContainer,
		MustSnapshot: r.Upgrade.Backup}
	if r.Backup != nil && r.Backup.Hook != nil {
		it.Kind = KindHook
		it.Command = r.Backup.Hook.Command
		it.Restore = r.Backup.Hook.Restore
		it.Name = r.Backup.Hook.Name
		return it
	}
	it.Kind = KindFiles
	if r.Run.User != nil {
		it.User = *r.Run.User
	}
	byVol := map[string]*Claim{}
	whole := map[string]bool{}
	for _, p := range r.BackupFiles() {
		v, rest, ok := r.VolumeFor(p)
		if !ok {
			continue // validation refuses this; never back up a path off the volumes
		}
		claim := name + "-v-" + v.Name // generate.volumeName
		c := byVol[claim]
		if c == nil {
			c = &Claim{Name: claim, Dir: v.Name}
			byVol[claim] = c
		}
		if rest == "" {
			whole[claim] = true
		}
		if !whole[claim] {
			c.Paths = append(c.Paths, rest)
		} else {
			c.Paths = nil // the whole volume wins
		}
	}
	names := make([]string, 0, len(byVol))
	for n := range byVol {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		it.Claims = append(it.Claims, *byVol[n])
	}
	return it
}

// toolTitles are the plain names of the platform tools.
var toolTitles = map[string]string{"gitea": "Gitea", "jenkins": "Jenkins", "registry": "Registry", "argocd": "ArgoCD"}

// ToolItem is the item of an installed platform tool, or false when its
// manifest declares no backup.
func ToolItem(m *bundles.Manifest) (Item, bool) {
	b := m.Backup
	if b == nil {
		return Item{}, false
	}
	title := toolTitles[m.Name]
	if title == "" {
		title = m.Name
	}
	it := Item{ID: m.Name, Title: title, Namespace: m.Name, Selector: b.Pod, Container: b.Container}
	switch {
	case b.Hook != nil:
		it.Kind = KindHook
		it.Command = b.Hook.Command
		it.Name = b.Hook.Name
	case b.Files != nil:
		it.Kind = KindFiles
		it.User = b.Files.User
		it.Exclude = b.Files.Exclude
		it.Claims = []Claim{{Name: b.Files.Claim, Dir: b.Files.Claim}}
	default:
		return Item{}, false
	}
	return it, true
}

// GatewayItem is the gateway's item.
func GatewayItem() Item {
	return Item{ID: GatewayItemID, Title: "Gateway", Namespace: "hatchyard", Kind: KindGateway, Name: "gateway.tar"}
}

// Find is the item with this id in items.
func Find(items []Item, id string) (Item, bool) {
	for _, it := range items {
		if it.ID == id {
			return it, true
		}
	}
	return Item{}, false
}

// IDs lists the items' ids, for a message.
func IDs(items []Item) string {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	return strings.Join(ids, ", ")
}
