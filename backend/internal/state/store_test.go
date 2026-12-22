package state

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
)

func TestStoreWorkspacesAndStateRoundTrip(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	ws := config.WorkspaceMapping{
		ID:           "ws-dev-pg",
		Name:         "Core PG Dev",
		ConnectionID: "conn-1",
		Dialect:      config.DialectPostgres,
		RepoPath:     "D:/repos/app-db",
		Environment:  "dev",
	}
	if err := store.UpsertWorkspace(ws); err != nil {
		t.Fatalf("UpsertWorkspace failed: %v", err)
	}
	list, err := store.ListWorkspaces()
	if err != nil || len(list) != 1 || list[0].ID != ws.ID {
		t.Fatalf("unexpected workspaces: %+v err=%v", list, err)
	}

	st, err := store.LoadState(ws.ID)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}
	ref := ddl.ObjectRef{Schema: "public", Type: ddl.TypeTable, Name: "orders"}
	st.Objects[ref.Key()] = TrackedObject{
		Key:          ref.Key(),
		Ref:          ref,
		RelativePath: "public/tables/orders.sql",
		ContentHash:  "abc123",
	}
	if err := store.SaveState(st); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}

	reloaded, err := store.LoadState(ws.ID)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if got := reloaded.Objects[ref.Key()].RelativePath; got != "public/tables/orders.sql" {
		t.Fatalf("unexpected relativePath: %s", got)
	}
	if reloaded.LastSyncedMs == 0 {
		t.Fatalf("expected LastSyncedMs populated")
	}

	if err := store.DeleteWorkspace(ws.ID); err != nil {
		t.Fatalf("DeleteWorkspace failed: %v", err)
	}
	list, _ = store.ListWorkspaces()
	if len(list) != 0 {
		t.Fatalf("expected empty workspaces after delete")
	}
}

func TestStoreStripsUTF8BOM(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	bom := []byte{0xEF, 0xBB, 0xBF}
	wsJSON := append(bom, []byte(`[{"id":"ws-bom","name":"BOM","connectionId":"c1","dialect":"postgres","repoPath":"D:/repo","environment":"dev"}]`)...)
	if err := os.WriteFile(filepath.Join(dir, "workspaces.json"), wsJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := store.ListWorkspaces()
	if err != nil || len(list) != 1 || list[0].ID != "ws-bom" {
		t.Fatalf("expected BOM-prefixed workspaces.json to parse, got %+v err=%v", list, err)
	}

	stJSON := append(bom, []byte(`{"workspaceId":"ws-bom","lastSyncedMs":123,"objects":{}}`)...)
	if err := os.WriteFile(filepath.Join(dir, "states", "ws-bom.json"), stJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.LoadState("ws-bom")
	if err != nil || st.LastSyncedMs != 123 {
		t.Fatalf("expected BOM-prefixed state JSON to parse, got %+v err=%v", st, err)
	}
}
