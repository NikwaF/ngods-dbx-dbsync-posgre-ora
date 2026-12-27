package sync

import (
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
)

func TestScopeFilterMatchesConfig(t *testing.T) {
	cfg := config.TeamConfig{Dialect: config.DialectPostgres, DatabaseSchemas: map[string][]string{"db1": {"app*"}}}
	cfg.Schemas.Include = []string{"pub*"}
	cfg.Schemas.Exclude = []string{"*_tmp"}
	cfg.Objects.Types = []string{"tables", "views"}
	in := scopeFilter(cfg)
	seen := map[bool]int{}
	for i := 0; i < 2; i++ { // the second round is answered from memory
		for _, db := range []string{"", "db1", "db2"} {
			for _, schema := range []string{"app", "App", "app_tmp", "public", "pub_tmp", "x"} {
				for _, typ := range []ddl.ObjectType{ddl.TypeTable, ddl.TypeView, ddl.TypeTrigger} {
					want := cfg.AllowsSchemaInDB(db, schema) && cfg.AllowsObjectType(string(typ))
					if got := in(ddl.ObjectRef{Database: db, Schema: schema, Type: typ, Name: "n"}); got != want {
						t.Errorf("%s.%s %s: got %v, want %v", db, schema, typ, got, want)
					}
					seen[want]++
				}
			}
		}
	}
	if seen[true] == 0 || seen[false] == 0 {
		t.Fatal("test covers only one outcome")
	}
}
