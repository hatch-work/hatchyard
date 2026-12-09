package backup

import (
	"fmt"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// sharedItem is the item of the app's requirement as when the gateway
// recorded it on a shared database instance (lean servers): a dump of the
// app's one database, taken and restored inside the shared instance's pod
// in the data namespace. It is shown and kept like a dedicated instance's
// dump (same id, same file name, "database dump"), and restoring it
// touches no other app's database. shared is false when the requirement
// is an instance of the app's own.
func sharedItem(app model.App, as, id, title string, all map[string]*recipes.Recipe) (it Item, shared bool, err error) {
	for _, d := range app.Dependencies {
		if d.As != as || !d.Shared {
			continue
		}
		in, ok := shareddb.ByName(d.Instance)
		if !ok {
			return Item{}, false, fmt.Errorf("app %s's %s is recorded on a shared instance %q that this hatchyard does not know", app.Name, as, d.Instance)
		}
		name, err := shareddb.DatabaseName(app.ID, as)
		if err != nil {
			return Item{}, false, err
		}
		db := shareddb.Database{Name: name}
		dump, err := in.DumpCommand(db)
		if err != nil {
			return Item{}, false, err
		}
		restore, err := in.RestoreCommand(db)
		if err != nil {
			return Item{}, false, err
		}
		it := Item{ID: id, Title: title, Namespace: shareddb.Namespace, Kind: KindHook,
			Selector: appSelectorKey + "=" + in.Name, Container: appContainer,
			Command: dump, Restore: restore, Name: in.DumpName}
		if r := all[in.Recipe]; r != nil {
			it.MustSnapshot = r.Upgrade.Backup
		}
		return it, true, nil
	}
	return Item{}, false, nil
}
