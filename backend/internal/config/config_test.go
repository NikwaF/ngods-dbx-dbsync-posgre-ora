package config

import (
	"path/filepath"
	"testing"
)

func TestTeamConfigFilters(t *testing.T) {
	cfg := DefaultTeamConfig("postgresql")
	cfg.BaseDir = "database"
	cfg.Databases = []string{"app_core"}
	cfg.Schemas.Include = []string{"public", "billing"}
	cfg.Objects.ExcludePatterns = []string{"tmp_*", "*_backup"}

	if cfg.Dialect != DialectPostgres {
		t.Fatalf("expected postgres dialect, got %s", cfg.Dialect)
	}
	if !cfg.AllowsDatabase("app_core") || cfg.AllowsDatabase("other_db") {
		t.Fatalf("database filter mismatch")
	}
	if !cfg.AllowsSchema("public") || !cfg.AllowsSchema("billing") {
		t.Fatalf("expected public and billing schemas allowed")
	}
	if cfg.AllowsSchema("pg_catalog") || cfg.AllowsSchema("analytics") {
		t.Fatalf("expected pg_catalog and analytics excluded")
	}
	cfg.Databases = []string{"mcgdata", "oti"}
	cfg.DatabaseSchemas = map[string][]string{
		"mcgdata": {"mcgdata", "public"},
		"oti":     {"oti", "public"},
	}
	if !cfg.MultiDatabase() {
		t.Fatalf("expected MultiDatabase() true for 2 databases")
	}
	if !cfg.AllowsSchemaInDB("mcgdata", "mcgdata") || cfg.AllowsSchemaInDB("mcgdata", "oti") {
		t.Fatalf("mcgdata per-db schema filter mismatch")
	}
	if !cfg.AllowsSchemaInDB("oti", "oti") || !cfg.AllowsSchemaInDB("oti", "public") || cfg.AllowsSchemaInDB("oti", "mcgdata") {
		t.Fatalf("oti per-db schema filter mismatch")
	}
	if cfg.AllowsObjectName("tmp_orders") || cfg.AllowsObjectName("users_backup") {
		t.Fatalf("expected tmp_* and *_backup excluded")
	}
	if !cfg.AllowsObjectName("orders") {
		t.Fatalf("expected orders allowed")
	}
	if got := cfg.RootDir(filepath.FromSlash("/repo")); got != filepath.FromSlash("/repo/database") {
		t.Fatalf("unexpected RootDir: %s", got)
	}
}

func TestOracleCaseInsensitiveAndBranchGuard(t *testing.T) {
	cfg := DefaultTeamConfig("oracle")
	cfg.Schemas.Include = []string{"HR", "FINANCE"}

	if !cfg.AllowsSchema("hr") || !cfg.AllowsSchema("Finance") {
		t.Fatalf("expected case-insensitive Oracle schema matching")
	}
	if cfg.AllowsSchema("APEX_240100") {
		t.Fatalf("expected APEX_* excluded")
	}

	blocked, warnOnly, pat := cfg.CheckBranchGuard("dev", "main")
	if !blocked || warnOnly || pat != "main" {
		t.Fatalf("expected dev->main blocked, got blocked=%v warn=%v pat=%s", blocked, warnOnly, pat)
	}
	blocked, _, _ = cfg.CheckBranchGuard("dev", "feature/orders")
	if blocked {
		t.Fatalf("expected dev->feature/orders allowed")
	}
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	orig := DefaultTeamConfig("postgres")
	orig.BaseDir = "db"
	orig.Schemas.Include = []string{"public"}
	if err := SaveTeamConfig(dir, orig); err != nil {
		t.Fatalf("save failed: %v", err)
	}
	loaded, exists, err := LoadTeamConfig(dir, "oracle")
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if !exists {
		t.Fatalf("expected exists=true")
	}
	if loaded.Dialect != DialectPostgres || loaded.BaseDir != "db" {
		t.Fatalf("unexpected loaded config: %+v", loaded)
	}
}
