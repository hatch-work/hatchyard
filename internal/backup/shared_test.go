package backup

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// A database on the shared instance is one dump of that database alone,
// run in the shared instance's pod, shown like a dedicated one's.
func TestAppItemsSharedDatabase(t *testing.T) {
	all := shipped(t)
	app := model.App{ID: appID, Name: "stats", Recipe: "umami", Namespace: "app-stats",
		Dependencies: []model.AppDependency{{As: "db", Recipe: "postgres", Shared: true, Instance: "postgres"}}}
	items, err := AppItems(app, all)
	if err != nil || len(items) != 1 {
		t.Fatalf("items %+v %v", items, err)
	}
	db, _ := shareddb.DatabaseName(appID, "db")
	it := items[0]
	if it.ID != "app:"+appID+"/db" || it.Namespace != "hatchyard-data" || it.Selector != "hatchyard.dev/app=postgres" ||
		it.Kind != KindHook || it.How() != "database dump" || !it.Restorable() || it.Name != "postgres.dump" ||
		strings.Join(it.Command, " ") != "pg_dump --format=custom --username=postgres --dbname="+db ||
		!strings.Contains(strings.Join(it.Restore, " "), "--dbname="+db) || !ValidItemID(it.ID) {
		t.Errorf("shared item %+v", it)
	}
	// Recorded before shared databases: the dedicated instance's item.
	app.Dependencies = nil
	items, _ = AppItems(app, all)
	if len(items) != 1 || items[0].Namespace != "app-stats" || items[0].Selector != "hatchyard.dev/app=stats-d-db" {
		t.Errorf("legacy item %+v", items)
	}
	// MySQL: the name is the script's argument.
	app = model.App{ID: appID, Name: "blog", Recipe: "ghost", Namespace: "app-blog",
		Dependencies: []model.AppDependency{{As: "db", Recipe: "mysql", Shared: true, Instance: "mysql"}}}
	items, err = AppItems(app, all)
	if err != nil {
		t.Fatal(err)
	}
	var my Item
	for _, i := range items {
		if i.ID == "app:"+appID+"/db" {
			my = i
		}
	}
	if my.Selector != "hatchyard.dev/app=mysql" || my.Name != "mysql.sql" || my.Command[len(my.Command)-1] != db {
		t.Errorf("mysql item %+v", my)
	}
}
