package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/state"
)

func newTestEngine(t *testing.T, dialect string) (*Engine, config.WorkspaceMapping, config.TeamConfig) {
	t.Helper()
	store, err := state.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := config.WorkspaceMapping{ID: "w", Dialect: dialect, RepoPath: t.TempDir(), DefaultDatabase: "db"}
	return NewEngine(store, nil), ws, config.DefaultTeamConfig(dialect)
}

func testViews(n int, body, fp string) []ddl.SchemaObject {
	var out []ddl.SchemaObject
	for i := 0; i < n; i++ {
		out = append(out, buildSchemaObject("db", "public", ddl.TypeView, fmt.Sprintf("v%02d", i), "", "CREATE VIEW x AS "+body+";", fp))
	}
	return out
}

func mustApply(t *testing.T, e *Engine, ws config.WorkspaceMapping, cfg config.TeamConfig, objs []ddl.SchemaObject) *SyncReport {
	t.Helper()
	rep, err := e.ApplySnapshot(ws, cfg, objs, false, true)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func finalizeSeeing(t *testing.T, e *Engine, ws config.WorkspaceMapping, cfg config.TeamConfig, objs []ddl.SchemaObject) *SyncReport {
	t.Helper()
	e.BeginSession(ws.ID, "db")
	var keys []string
	for _, o := range objs {
		keys = append(keys, o.Ref.Key())
	}
	e.RecordSeen(ws.ID, "db", keys)
	rep, err := e.FinalizeSession(ws, cfg, "db", true)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func countSQL(t *testing.T, repo string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(repo, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, ".sql") {
			n++
		}
		return nil
	})
	return n
}

func TestDeleteGuardThresholds(t *testing.T) {
	cases := []struct {
		name    string
		dialect string
		seen    int // of 50 tracked
		reason  string
	}{
		{"db returned nothing", config.DialectPostgres, 0, DeleteReasonNoMatch},
		{"only one matched", config.DialectPostgres, 1, DeleteReasonMass},
		{"just above ten percent", config.DialectPostgres, 44, DeleteReasonMass},
		{"exactly ten percent", config.DialectPostgres, 45, ""},
		{"all matched", config.DialectPostgres, 50, ""},
		{"single oracle drop", config.DialectOracle, 49, DeleteReasonVisibility},
		{"oracle nothing dropped", config.DialectOracle, 50, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, ws, cfg := newTestEngine(t, tc.dialect)
			objs := testViews(50, "SELECT 1", "f")
			mustApply(t, e, ws, cfg, objs)
			rep := finalizeSeeing(t, e, ws, cfg, objs[:tc.seen])
			dropped := 50 - tc.seen
			if tc.reason == "" {
				if rep.PendingDelete != nil || rep.SkippedDelete || len(rep.Deleted) != dropped || countSQL(t, ws.RepoPath) != tc.seen {
					t.Fatalf("expected %d direct deletes, got %+v", dropped, rep)
				}
				return
			}
			pd := rep.PendingDelete
			if pd == nil || pd.Reason != tc.reason || pd.Count != dropped || !rep.SkippedDelete || len(rep.Deleted) != 0 {
				t.Fatalf("expected %s to be held, got %+v pending=%+v", tc.reason, rep, pd)
			}
			if n := countSQL(t, ws.RepoPath); n != 50 {
				t.Fatalf("files deleted before confirmation: %d left", n)
			}
			if _, err := e.ConfirmPendingDeletes(ws, cfg, "db", "wrong"); err == nil {
				t.Fatal("wrong token must be rejected")
			}
			done, err := e.ConfirmPendingDeletes(ws, cfg, "db", pd.Token)
			if err != nil || len(done.Deleted) != dropped || countSQL(t, ws.RepoPath) != tc.seen {
				t.Fatalf("confirm: %+v err=%v", done, err)
			}
			if _, err := e.ConfirmPendingDeletes(ws, cfg, "db", pd.Token); err == nil {
				t.Fatal("a token must work only once")
			}
		})
	}
}

func TestConfirmPendingDeletesKeepsResyncedObject(t *testing.T) {
	e, ws, cfg := newTestEngine(t, config.DialectPostgres)
	objs := testViews(10, "SELECT 1", "f")
	mustApply(t, e, ws, cfg, objs)
	pd := finalizeSeeing(t, e, ws, cfg, nil).PendingDelete
	mustApply(t, e, ws, cfg, testViews(1, "SELECT 2", "f2")) // v00 is back in the DB
	rep, err := e.ConfirmPendingDeletes(ws, cfg, "db", pd.Token)
	if err != nil || len(rep.Deleted) != 9 || countSQL(t, ws.RepoPath) != 1 {
		t.Fatalf("got %+v err=%v", rep, err)
	}
}

func TestDeleteKeepsFileOwnedByLiveObject(t *testing.T) {
	e, ws, cfg := newTestEngine(t, config.DialectPostgres)
	objs := testViews(30, "SELECT 1", "f")
	mustApply(t, e, ws, cfg, objs)
	st, _ := e.store.LoadState(ws.ID)
	stale := st.Objects[objs[0].Ref.Key()]
	stale.Key = "db.public/views/V00"
	stale.Ref.Name = "V00"
	st.Objects[stale.Key] = stale
	rep := finalizeSeeing(t, e, ws, cfg, objs)
	if _, still := st.Objects[stale.Key]; still || len(rep.Deleted) != 0 || countSQL(t, ws.RepoPath) != 30 {
		t.Fatalf("shared file must survive: %+v", rep)
	}
}

func TestFailedWriteIsRetriedOnNextSync(t *testing.T) {
	e, ws, cfg := newTestEngine(t, config.DialectPostgres)
	v1 := testViews(6, "SELECT 1", "f1")
	mustApply(t, e, ws, cfg, v1)

	// A directory in place of the file makes both create and replace fail on every OS.
	bad := filepath.Join(ws.RepoPath, "public", "views", "v01.sql")
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bad, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	v2 := testViews(6, "SELECT 2", "f2")
	rep := mustApply(t, e, ws, cfg, v2)
	if len(rep.Failed) != 1 || rep.Failed[0].Path != "public/views/v01.sql" || len(rep.Updated) != 5 {
		t.Fatalf("expected 1 failure and 5 updates, got %+v", rep)
	}

	diff := func() []ddl.ObjectRef {
		var fps []ddl.ObjectFingerprint
		for _, o := range v2 {
			fps = append(fps, ddl.ObjectFingerprint{Ref: o.Ref, Fingerprint: o.Fingerprint})
		}
		e.BeginSession(ws.ID, "db")
		e.ResetFingerprintBuffer(ws.ID, "db")
		e.PushFingerprints(ws.ID, "db", fps)
		changed, _, err := e.ComputeFingerprintDiff(ws.ID, "db", cfg, true)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	if ch := diff(); len(ch) != 1 || ch[0].Name != "v01" {
		t.Fatalf("only the failed object must be fetched again, got %+v", ch)
	}
	if err := os.RemoveAll(bad); err != nil {
		t.Fatal(err)
	}
	if rep := mustApply(t, e, ws, cfg, v2[1:2]); len(rep.Failed) != 0 {
		t.Fatalf("retry failed: %+v", rep.Failed)
	}
	if ch := diff(); len(ch) != 0 {
		t.Fatalf("expected clean state after retry, got %+v", ch)
	}
	if data, _ := os.ReadFile(bad); !strings.Contains(string(data), "SELECT 2") {
		t.Fatalf("file not updated: %q", data)
	}
	if left, _ := filepath.Glob(filepath.Join(ws.RepoPath, "public", "views", "*tmp*")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestReplaceFileKeepsOldContentOnFailure(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.sql")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p+".dbsync-tmp", 0o755); err != nil { // temp write cannot succeed
		t.Fatal(err)
	}
	if err := replaceFile(p, []byte("new")); err == nil {
		t.Fatal("expected failure")
	}
	if data, _ := os.ReadFile(p); string(data) != "old" {
		t.Fatalf("old content lost: %q", data)
	}
}

func TestMovedFileKeepsLocalEdit(t *testing.T) {
	e, ws, cfg := newTestEngine(t, config.DialectPostgres)
	fn := func(sig string) ddl.SchemaObject {
		return buildSchemaObject("db", "public", ddl.TypeFunction, "f", sig, "CREATE FUNCTION f("+sig+") AS 1;", "f")
	}
	mustApply(t, e, ws, cfg, []ddl.SchemaObject{fn("a integer")})
	old := filepath.Join(ws.RepoPath, "public", "functions", "f.sql")
	if err := os.WriteFile(old, []byte("-- my edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustApply(t, e, ws, cfg, []ddl.SchemaObject{fn("a integer"), fn("a text")})
	if data, _ := os.ReadFile(old); string(data) != "-- my edit\n" {
		t.Fatalf("local edit lost when the path changed: %q", data)
	}
}
