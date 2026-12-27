package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/state"
)

func TestEngineIncrementalWriteAndSafeDelete(t *testing.T) {
	dataDir := t.TempDir()
	repoDir := t.TempDir()

	// Create a user-owned file that must NEVER be touched or deleted by sync.
	userFile := filepath.Join(repoDir, "README.md")
	if err := os.WriteFile(userFile, []byte("# Keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := state.NewStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(store, nil)

	ws := config.WorkspaceMapping{
		ID:       "ws-1",
		Name:     "Test PG",
		Dialect:  config.DialectPostgres,
		RepoPath: repoDir,
	}
	cfg := config.DefaultTeamConfig(config.DialectPostgres)

	objects := []ddl.SchemaObject{
		{
			Ref: ddl.ObjectRef{Schema: "public", Type: ddl.TypeTable, Name: "orders"},
			DDL: "CREATE TABLE public.orders (id bigint NOT NULL);\nALTER TABLE public.orders OWNER TO admin;\n",
		},
		{
			Ref: ddl.ObjectRef{Schema: "public", Type: ddl.TypeFunction, Name: "fn_calc", Signature: "integer"},
			DDL: "CREATE FUNCTION public.fn_calc(a integer) RETURNS integer AS $$ BEGIN RETURN a; END; $$ LANGUAGE plpgsql;\n",
		},
		{
			Ref: ddl.ObjectRef{Schema: "public", Type: ddl.TypeFunction, Name: "fn_calc", Signature: "text"},
			DDL: "CREATE FUNCTION public.fn_calc(a text) RETURNS text AS $$ BEGIN RETURN a; END; $$ LANGUAGE plpgsql;\n",
		},
	}

	// First sync writes all 3 files (and gives overloaded functions signature suffixes).
	rep, err := engine.ApplySnapshot(ws, cfg, objects, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Added) != 3 || len(rep.Updated) != 0 || len(rep.Deleted) != 0 {
		t.Fatalf("unexpected initial report: %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "public", "functions", "fn_calc__int4.sql")); err != nil {
		t.Fatalf("expected overloaded int4 function file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "public", "functions", "fn_calc__text.sql")); err != nil {
		t.Fatalf("expected overloaded text function file: %v", err)
	}

	// Second sync with identical DDL writes nothing.
	rep2, err := engine.ApplySnapshot(ws, cfg, objects, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.Added) != 0 || len(rep2.Updated) != 0 || rep2.Unchanged != 3 {
		t.Fatalf("expected 3 unchanged, got %+v", rep2)
	}

	// Incomplete full reconcile MUST NOT delete files (Safe Delete Guard).
	repIncomplete, err := engine.ApplySnapshot(ws, cfg, objects[:1], true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !repIncomplete.SkippedDelete || len(repIncomplete.Deleted) != 0 {
		t.Fatalf("expected Safe Delete Guard to skip deletion: %+v", repIncomplete)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "public", "functions", "fn_calc__int4.sql")); err != nil {
		t.Fatalf("file should still exist when complete=false: %v", err)
	}

	// Verified complete reconcile removes dropped objects, leaves README.md untouched.
	repDrop, err := engine.ApplySnapshot(ws, cfg, objects[:1], true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(repDrop.Deleted) != 2 {
		t.Fatalf("expected 2 deleted, got %+v", repDrop)
	}
	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("user file README.md was deleted! %v", err)
	}

	// Fuzzy index reflects remaining object.
	matches := engine.IndexFor(ws.ID).Search("pub ord", 10)
	if len(matches) != 1 || matches[0].Item.Name != "orders" {
		t.Fatalf("unexpected fuzzy index results: %+v", matches)
	}
}

func TestOracleAllSourceReassembly(t *testing.T) {
	planner := &OraclePlanner{}
	cfg := config.DefaultTeamConfig(config.DialectOracle)
	res := []QueryResult{
		{
			StepID: "ora_all_source",
			Rows: [][]any{
				{"HR", "PACKAGE", "EMP_PKG", 1, "PACKAGE EMP_PKG AS\n"},
				{"HR", "PACKAGE", "EMP_PKG", 2, "  PROCEDURE PROMOTE(P_ID NUMBER);\n"},
				{"HR", "PACKAGE", "EMP_PKG", 3, "END EMP_PKG;\n"},
				{"HR", "PACKAGE BODY", "EMP_PKG", 1, "PACKAGE BODY EMP_PKG AS\n"},
				{"HR", "PACKAGE BODY", "EMP_PKG", 2, "  PROCEDURE PROMOTE(P_ID NUMBER) IS BEGIN NULL; END;\n"},
				{"HR", "PACKAGE BODY", "EMP_PKG", 3, "END EMP_PKG;\n"},
			},
		},
	}

	objs, complete, err := planner.ParseObjects(cfg, "", res)
	if err != nil || !complete {
		t.Fatalf("ParseObjects failed: err=%v complete=%v", err, complete)
	}
	if len(objs) != 2 {
		t.Fatalf("expected 2 objects (package + package_body), got %d", len(objs))
	}
	if objs[0].Ref.Type != ddl.TypePackage || objs[1].Ref.Type != ddl.TypePackageBody {
		t.Fatalf("expected PACKAGE and PACKAGE BODY, got %s and %s", objs[0].Ref.Type, objs[1].Ref.Type)
	}
	if !strings.Contains(objs[0].DDL, "CREATE OR REPLACE PACKAGE EMP_PKG AS") {
		t.Fatalf("unexpected package DDL: %s", objs[0].DDL)
	}
}

func TestPostgresTableReconstruction(t *testing.T) {
	planner := &PostgresPlanner{}
	cfg := config.DefaultTeamConfig(config.DialectPostgres)
	res := []QueryResult{
		{
			StepID: "pg_columns",
			Rows: [][]any{
				{"public", "orders", "id", "bigint", true, "nextval('orders_id_seq'::regclass)", 1, "Primary key"},
				{"public", "orders", "total", "numeric(12,2)", false, "0", 2, ""},
			},
		},
		{
			StepID: "pg_constraints",
			Rows: [][]any{
				{"public", "orders", "orders_pkey", "p", "PRIMARY KEY (id)"},
			},
		},
		{
			StepID: "pg_table_comments",
			Rows: [][]any{
				{"public", "orders", "Customer orders"},
			},
		},
	}
	objs, complete, err := planner.ParseObjects(cfg, "app", res)
	if err != nil || !complete || len(objs) != 1 {
		t.Fatalf("unexpected ParseObjects result: len=%d complete=%v err=%v", len(objs), complete, err)
	}
	got := objs[0].DDL
	for _, want := range []string{"CREATE TABLE public.orders (", "id bigint DEFAULT", "NOT NULL", "CONSTRAINT orders_pkey PRIMARY KEY (id)", "COMMENT ON TABLE public.orders IS 'Customer orders';", "COMMENT ON COLUMN public.orders.id IS 'Primary key';"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in DDL:\n%s", want, got)
		}
	}
}

func TestEngineSkipStateSaveFlushesOnFinalize(t *testing.T) {
	dataDir := t.TempDir()
	repoDir := t.TempDir()

	store, err := state.NewStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(store, nil)
	ws := config.WorkspaceMapping{
		ID:       "ws-chunk",
		Name:     "Chunk Test",
		Dialect:  config.DialectPostgres,
		RepoPath: repoDir,
	}
	cfg := config.DefaultTeamConfig(config.DialectPostgres)
	stateFile := filepath.Join(dataDir, "states", "ws-chunk.json")

	engine.BeginSession(ws.ID, "app")
	obj := []ddl.SchemaObject{{
		Ref: ddl.ObjectRef{Database: "app", Schema: "public", Type: ddl.TypeView, Name: "v_orders"},
		DDL: "CREATE VIEW public.v_orders AS SELECT 1;\n",
	}}

	// Chunked apply with skipIndexRebuild=true and skipStateSave=true must not write state yet.
	rep, err := engine.ApplySnapshot(ws, cfg, obj, false, true, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Added) != 1 {
		t.Fatalf("expected 1 added, got %+v", rep)
	}
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("expected state file not to be written during skipStateSave chunk, err=%v", err)
	}

	// Even when FinalizeSession runs with complete=false (e.g. truncated/cancelled), dirty state must flush.
	fin, err := engine.FinalizeSession(ws, cfg, "app", false)
	if err != nil {
		t.Fatal(err)
	}
	if !fin.SkippedDelete {
		t.Fatalf("expected SkippedDelete=true when complete=false")
	}
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("expected state file to be flushed on FinalizeSession, err=%v", err)
	}
}

func TestPostgresFingerprintStepsAndSelectiveCatalog(t *testing.T) {
	p := &PostgresPlanner{}
	cfg := config.DefaultTeamConfig(config.DialectPostgres)

	fpSteps := p.BuildFingerprintSteps(cfg, "mcgdata", []string{"mcgdata"})
	if len(fpSteps) != 8 {
		t.Fatalf("expected 8 PG fingerprint steps, got %d", len(fpSteps))
	}
	for _, s := range fpSteps {
		if s.ID == "pg_fp_types" {
			if !strings.Contains(s.SQL, "c2.relkind = 'c'") || !strings.Contains(s.SQL, "n2.nspname IN ('mcgdata')") {
				t.Fatalf("expected pg_fp_types comp_def to filter relkind='c' and schema:\n%s", s.SQL)
			}
		}
	}

	catSteps := p.BuildCatalogPlan(cfg, "mcgdata", []string{"mcgdata"}, nil)
	foundTypes := false
	for _, s := range catSteps {
		if s.ID == "pg_types" {
			foundTypes = true
			if !strings.Contains(s.SQL, "c2.relkind = 'c'") || !strings.Contains(s.SQL, "n2.nspname IN ('mcgdata')") {
				t.Fatalf("expected pg_types comp_def to filter relkind='c' and schema:\n%s", s.SQL)
			}
		}
	}
	if !foundTypes {
		t.Fatalf("expected pg_types step in full catalog plan")
	}

	// Selective catalog fetches ONLY changed objects using tuple IN (...).
	changed := []ddl.ObjectRef{
		{Database: "mcgdata", Schema: "mcgdata", Type: ddl.TypeTable, Name: "orders"},
		{Database: "mcgdata", Schema: "mcgdata", Type: ddl.TypeFunction, Name: "fn_calc", Signature: "integer"},
		{Database: "mcgdata", Schema: "mcgdata", Type: ddl.TypeFunction, Name: "fn_calc", Signature: "text"},
	}
	selSteps := p.BuildCatalogPlan(cfg, "mcgdata", []string{"mcgdata"}, changed)
	if len(selSteps) != 4 {
		t.Fatalf("expected 4 selective steps (3 table + 1 routines), got %d", len(selSteps))
	}
	if !strings.Contains(selSteps[0].SQL, "('mcgdata', 'orders')") {
		t.Fatalf("expected selective table tuple filter:\n%s", selSteps[0].SQL)
	}
	if !strings.Contains(selSteps[3].SQL, "('mcgdata', 'fn_calc')") {
		t.Fatalf("expected selective routine tuple filter:\n%s", selSteps[3].SQL)
	}

	// Targeted table plan should return 3 single-table steps (not full schema).
	tblPlan := p.BuildTargetedPlan(cfg, "mcgdata", ddl.ParsedDDL{
		Action: "ALTER",
		Type:   ddl.TypeTable,
		Schema: "mcgdata",
		Name:   "niko_test",
	})
	if len(tblPlan) != 3 || !strings.Contains(tblPlan[0].SQL, "c.relname = 'niko_test'") {
		t.Fatalf("unexpected targeted table plan: %+v", tblPlan)
	}

	// Verify-exists query for DROP.
	vq := p.BuildVerifyExistsQuery("mcgdata", ddl.ObjectRef{Database: "mcgdata", Schema: "mcgdata", Type: ddl.TypeTable, Name: "niko_test"})
	if vq == nil || !strings.Contains(vq.SQL, "c.relname = 'niko_test'") {
		t.Fatalf("unexpected verifyDrop query: %+v", vq)
	}
}

func TestEngineFingerprintSessionSafeDeleteAndStamp(t *testing.T) {
	dataDir := t.TempDir()
	repoDir := t.TempDir()
	store, err := state.NewStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(store, nil)
	ws := config.WorkspaceMapping{
		ID:       "ws-fp",
		Name:     "FP Test",
		Dialect:  config.DialectPostgres,
		RepoPath: repoDir,
	}
	cfg := config.DefaultTeamConfig(config.DialectPostgres)

	// Seed 2 objects initially.
	initial := []ddl.SchemaObject{
		{
			Ref: ddl.ObjectRef{Database: "app", Schema: "public", Type: ddl.TypeView, Name: "v_keep"},
			DDL: "CREATE VIEW public.v_keep AS SELECT 1;\n",
		},
		{
			Ref: ddl.ObjectRef{Database: "app", Schema: "public", Type: ddl.TypeView, Name: "v_drop"},
			DDL: "CREATE VIEW public.v_drop AS SELECT 2;\n",
		},
	}
	if _, err := engine.ApplySnapshot(ws, cfg, initial, true, true); err != nil {
		t.Fatal(err)
	}

	// First fingerprint run: v_keep has new hash (stamped via fpBuf), v_drop is gone!
	engine.BeginSession(ws.ID, "app")
	engine.ResetFingerprintBuffer(ws.ID, "app")
	engine.PushFingerprints(ws.ID, "app", []ddl.ObjectFingerprint{
		{
			Ref:         ddl.ObjectRef{Database: "app", Schema: "public", Type: ddl.TypeView, Name: "v_keep"},
			Fingerprint: "md5-keep-1",
		},
	})
	changed, total, err := engine.ComputeFingerprintDiff(ws.ID, "app", cfg, true)
	if err != nil || total != 1 || len(changed) != 1 || changed[0].Name != "v_keep" {
		t.Fatalf("expected 1 changed (v_keep), got changed=%+v total=%d err=%v", changed, total, err)
	}
	// Apply v_keep WITHOUT passing Fingerprint on SchemaObject -> should stamp from fpBuf.
	if _, err := engine.ApplySnapshot(ws, cfg, initial[:1], false, true, true, true); err != nil {
		t.Fatal(err)
	}
	fin, err := engine.FinalizeSession(ws, cfg, "app", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(fin.Deleted) != 1 || !strings.Contains(fin.Deleted[0], "v_drop.sql") {
		t.Fatalf("expected v_drop deleted by Safe Delete Guard, got %+v", fin.Deleted)
	}

	// Second fingerprint run with identical md5-keep-1 -> 0 changed!
	engine.BeginSession(ws.ID, "app")
	engine.ResetFingerprintBuffer(ws.ID, "app")
	engine.PushFingerprints(ws.ID, "app", []ddl.ObjectFingerprint{
		{
			Ref:         ddl.ObjectRef{Database: "app", Schema: "public", Type: ddl.TypeView, Name: "v_keep"},
			Fingerprint: "md5-keep-1",
		},
	})
	changed2, total2, err := engine.ComputeFingerprintDiff(ws.ID, "app", cfg, true)
	if err != nil || total2 != 1 || len(changed2) != 0 {
		t.Fatalf("expected 0 changed on second fingerprint run, got changed=%+v total=%d err=%v", changed2, total2, err)
	}
}

func TestPostgresFingerprintTypesAndMassDeleteSanityGuard(t *testing.T) {
	p := &PostgresPlanner{}
	cfg := config.DefaultTeamConfig(config.DialectPostgres)

	// Every SQL step in BuildFingerprintSteps must emit plural canonical ObjectType strings.
	for _, s := range p.BuildFingerprintSteps(cfg, "mcgdata", []string{"mcgdata"}) {
		for _, bad := range []string{"'table'::text", "'view'::text", "'materialized_view'::text", "'index'::text", "'trigger'::text", "'sequence'::text", "'type'::text", "'procedure' ELSE 'function'"} {
			if strings.Contains(s.SQL, bad) {
				t.Fatalf("step %s emitted singular object type %s:\n%s", s.ID, bad, s.SQL)
			}
		}
	}

	// ParseFingerprints must normalize both plural and singular inputs to canonical ObjectType.
	fps, err := p.ParseFingerprints("mcgdata", QueryResult{
		StepID: "pg_fp_tables",
		Rows: [][]any{
			{"mcgdata", "table", "t1", "", "fp1"},
			{"mcgdata", "tables", "t2", "", "fp2"},
			{"mcgdata", "function", "f1", "int", "fp3"},
			{"mcgdata", "procedures", "p1", "", "fp4"},
			{"mcgdata", "materialized_view", "mv1", "", "fp5"},
		},
	})
	if err != nil || len(fps) != 5 {
		t.Fatalf("unexpected ParseFingerprints result: %+v err=%v", fps, err)
	}
	wantTypes := []ddl.ObjectType{ddl.TypeTable, ddl.TypeTable, ddl.TypeFunction, ddl.TypeProcedure, ddl.TypeMaterializedView}
	for i, w := range wantTypes {
		if fps[i].Ref.Type != w || !cfg.AllowsObjectType(string(fps[i].Ref.Type)) {
			t.Fatalf("row %d: got type %q (allowed=%v), want %q", i, fps[i].Ref.Type, cfg.AllowsObjectType(string(fps[i].Ref.Type)), w)
		}
	}

	// End-to-end: ComputeFingerprintDiff must return all 5 as changed (not filtered out!).
	dataDir := t.TempDir()
	repoDir := t.TempDir()
	store, err := state.NewStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(store, nil)
	ws := config.WorkspaceMapping{ID: "ws-guard", Name: "Guard", Dialect: config.DialectPostgres, RepoPath: repoDir}
	engine.BeginSession(ws.ID, "mcgdata")
	engine.ResetFingerprintBuffer(ws.ID, "mcgdata")
	engine.PushFingerprints(ws.ID, "mcgdata", fps)
	changed, total, err := engine.ComputeFingerprintDiff(ws.ID, "mcgdata", cfg, true)
	if err != nil || total != 5 || len(changed) != 5 {
		t.Fatalf("expected all 5 objects reported as changed, got changed=%d total=%d err=%v", len(changed), total, err)
	}

	// Mass-delete sanity guard: seed 25 tracked objects, then finalize with 25 mismatched seen keys.
	st, _ := store.LoadState(ws.ID)
	for i := 0; i < 25; i++ {
		name := "tbl_" + string(rune('a'+i))
		ref := ddl.ObjectRef{Database: "mcgdata", Schema: "mcgdata", Type: ddl.TypeTable, Name: name}
		rel := "mcgdata/mcgdata/tables/" + name + ".sql"
		abs := ddl.AbsolutePath(repoDir, rel)
		_ = os.MkdirAll(filepath.Dir(abs), 0o755)
		_ = os.WriteFile(abs, []byte("CREATE TABLE x (id int);\n"), 0o644)
		st.Objects[ref.Key()] = state.TrackedObject{Key: ref.Key(), Ref: ref, RelativePath: rel, ContentHash: "h"}
	}
	_ = store.SaveState(st)

	engine.BeginSession(ws.ID, "mcgdata")
	engine.RecordSeen(ws.ID, "mcgdata", []string{"mcgdata.mcgdata/bogus/wrong_key"})
	fin, err := engine.FinalizeSession(ws, cfg, "mcgdata", true)
	if err != nil {
		t.Fatal(err)
	}
	if !fin.SkippedDelete || len(fin.Deleted) != 0 {
		t.Fatalf("expected mass-delete sanity guard to block deletion, got %+v", fin)
	}
	if _, err := os.Stat(ddl.AbsolutePath(repoDir, "mcgdata/mcgdata/tables/tbl_a.sql")); err != nil {
		t.Fatalf("expected tracked file preserved by sanity guard, err=%v", err)
	}
}

func TestOracle11gCompatibilityQueries(t *testing.T) {
	o := &OraclePlanner{}
	sc := o.ListSchemasQuery("")
	if strings.Contains(strings.ToUpper(sc.SQL), "ORACLE_MAINTAINED") {
		t.Fatalf("ListSchemasQuery must not use 12c-only ORACLE_MAINTAINED column: %s", sc.SQL)
	}
	vq := o.BuildVerifyExistsQuery("", ddl.ObjectRef{Schema: "hr", Type: ddl.TypeTable, Name: "employees"})
	if vq == nil || !strings.Contains(vq.SQL, "ROWNUM <= 1") || !strings.Contains(vq.SQL, "OWNER = 'HR'") {
		t.Fatalf("unexpected Oracle verifyDrop query: %+v", vq)
	}

	// BuildCatalogPlan must use direct ALL_* views (never DBMS_METADATA.GET_DDL which throws ORA-31603).
	cfg := config.DefaultTeamConfig(config.DialectOracle)
	fp := o.BuildFingerprintQuery(cfg, "", []string{"MCGDATA"})
	if fp == nil || !strings.Contains(fp.SQL, "SYS_C%") || !strings.Contains(fp.SQL, "ALL_MVIEWS") {
		t.Fatalf("expected Oracle fingerprint query to exclude SYS_C%% implicit indexes and mview container tables:\n%+v", fp)
	}
	steps := o.BuildCatalogPlan(cfg, "", []string{"MCGDATA"}, nil)
	for _, s := range steps {
		if strings.Contains(strings.ToUpper(s.SQL), "DBMS_METADATA") {
			t.Fatalf("step %s should not call DBMS_METADATA.GET_DDL:\n%s", s.ID, s.SQL)
		}
	}

	objs, complete, err := o.ParseObjects(cfg, "", []QueryResult{
		{
			StepID: "ora_columns",
			Rows: [][]any{
				{"MCGDATA", "ORDERS", "ID", "NUMBER", 22, 10, 0, "N", "", 1, "Primary key", "B"},
				{"MCGDATA", "ORDERS", "NAME", "VARCHAR2", 30, nil, nil, "Y", "", 2, "", "C"},
			},
		},
		{
			StepID: "ora_constraints",
			Rows: [][]any{
				{"MCGDATA", "ORDERS", "PK_ORDERS", "P", "ID", 1, "", "", "", ""},
				{"MCGDATA", "ORDERS", "SYS_C00123", "C", "ID", 1, "", "", "", `"ID" IS NOT NULL`},
			},
		},
		{
			StepID: "ora_matviews",
			Rows: [][]any{
				{"MCGDATA", "MV_RAK_TOKO_OTI", "SELECT * FROM RAK_TOKO"},
			},
		},
	})
	if err != nil || !complete || len(objs) != 2 {
		t.Fatalf("unexpected Oracle ParseObjects: len=%d complete=%v err=%v", len(objs), complete, err)
	}
	foundMV, foundTbl := false, false
	for _, obj := range objs {
		if obj.Ref.Type == ddl.TypeMaterializedView && strings.Contains(obj.DDL, "CREATE MATERIALIZED VIEW MCGDATA.MV_RAK_TOKO_OTI AS") {
			foundMV = true
		}
		if obj.Ref.Type == ddl.TypeTable && strings.Contains(obj.DDL, "NAME VARCHAR2(30 CHAR)") && strings.Contains(obj.DDL, "CONSTRAINT PK_ORDERS PRIMARY KEY (ID)") && !strings.Contains(obj.DDL, "SYS_C00123") {
			foundTbl = true
		}
	}
	if !foundMV || !foundTbl {
		t.Fatalf("expected reconstructed Oracle table and matview: %+v", objs)
	}
}

func TestAttributionExternalConflictAndDiscard(t *testing.T) {
	dataDir := t.TempDir()
	repoDir := t.TempDir()

	store, err := state.NewStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(store, nil)
	ws := config.WorkspaceMapping{
		ID:       "ws-attr",
		Name:     "Attr Test",
		Dialect:  config.DialectPostgres,
		RepoPath: repoDir,
	}
	cfg := config.DefaultTeamConfig(config.DialectPostgres)

	viewRef := ddl.ObjectRef{Database: "app", Schema: "public", Type: ddl.TypeView, Name: "v_sales"}
	viewPath := "public/views/v_sales.sql"
	viewAbs := filepath.Join(repoDir, filepath.FromSlash(viewPath))

	// 1. Initial baseline via OriginRealtime -> NOT marked external.
	rep, err := engine.ApplySnapshotWithOrigin(ws, cfg, []ddl.SchemaObject{{
		Ref:         viewRef,
		DDL:         "CREATE VIEW public.v_sales AS SELECT 1 AS a;\n",
		Fingerprint: "fp-v1",
	}}, false, true, OriginRealtime, false, false)
	if err != nil || len(rep.Added) != 1 {
		t.Fatalf("expected initial realtime add, got rep=%+v err=%v", rep, err)
	}
	attr, _ := store.LoadAttribution(ws.ID)
	if len(attr.External) != 0 || len(attr.Conflicts) != 0 {
		t.Fatalf("expected empty attribution after realtime write, got %+v", attr)
	}

	// 2. User edits local file (My Changeset) and DB also changes -> Sync Now (external) MUST NOT overwrite!
	localEdit := "CREATE VIEW public.v_sales AS SELECT 2 AS my_local_col;\n"
	if err := os.WriteFile(viewAbs, []byte(localEdit), 0o644); err != nil {
		t.Fatal(err)
	}
	repConflict, err := engine.ApplySnapshotWithOrigin(ws, cfg, []ddl.SchemaObject{{
		Ref:         viewRef,
		DDL:         "CREATE VIEW public.v_sales AS SELECT 9 AS other_dev_col;\n",
		Fingerprint: "fp-v2",
	}}, false, true, OriginExternal, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(repConflict.Conflicts) != 1 || repConflict.Conflicts[0] != viewPath {
		t.Fatalf("expected conflict on %s, got %+v", viewPath, repConflict)
	}
	gotDisk, _ := os.ReadFile(viewAbs)
	if string(gotDisk) != localEdit {
		t.Fatalf("Sync Now overwrote local My Changeset edit! got:\n%s", string(gotDisk))
	}
	st, _ := store.LoadState(ws.ID)
	if st.Objects[viewRef.Key()].Fingerprint != "fp-v1" {
		t.Fatalf("expected state fingerprint to stay at fp-v1 on conflict, got %q", st.Objects[viewRef.Key()].Fingerprint)
	}
	attr, _ = store.LoadAttribution(ws.ID)
	if attr.Conflicts[viewPath].Reason != "modified_in_both" {
		t.Fatalf("expected modified_in_both conflict, got %+v", attr.Conflicts)
	}

	// 3. Drop in DB while local file is modified -> FinalizeSessionWithOrigin keeps local file and marks dropped_in_db.
	engine.BeginSession(ws.ID, "app")
	finConflict, err := engine.FinalizeSessionWithOrigin(ws, cfg, "app", true, OriginExternal)
	if err != nil {
		t.Fatal(err)
	}
	// The only tracked object vanished, so the delete guard asks for confirmation first.
	if finConflict.PendingDelete == nil {
		t.Fatalf("expected deletion to be held, got %+v", finConflict)
	}
	finConflict, err = engine.ConfirmPendingDeletes(ws, cfg, "app", finConflict.PendingDelete.Token)
	if err != nil {
		t.Fatal(err)
	}
	if len(finConflict.Conflicts) != 1 || len(finConflict.Deleted) != 0 {
		t.Fatalf("expected dropped_in_db conflict and 0 deleted, got %+v", finConflict)
	}
	if _, err := os.Stat(viewAbs); err != nil {
		t.Fatalf("local conflicted file should not be deleted: %v", err)
	}
	attr, _ = store.LoadAttribution(ws.ID)
	if attr.Conflicts[viewPath].Reason != "dropped_in_db" {
		t.Fatalf("expected dropped_in_db reason, got %+v", attr.Conflicts[viewPath])
	}

	// 4. Realtime DDL update clears conflict.
	if _, err := engine.ApplySnapshotWithOrigin(ws, cfg, []ddl.SchemaObject{{
		Ref:         viewRef,
		DDL:         "CREATE VIEW public.v_sales AS SELECT 3 AS resolved;\n",
		Fingerprint: "fp-v3",
	}}, false, true, OriginRealtime, false, false); err != nil {
		t.Fatal(err)
	}
	attr, _ = store.LoadAttribution(ws.ID)
	if _, still := attr.Conflicts[viewPath]; still {
		t.Fatalf("expected conflict cleared after realtime DDL write")
	}

	// 5. External Sync Now updates clean tracked file -> recorded in External with hash.
	extDDL := "CREATE VIEW public.v_sales AS SELECT 4 AS teammate;\n"
	if _, err := engine.ApplySnapshotWithOrigin(ws, cfg, []ddl.SchemaObject{{
		Ref:         viewRef,
		DDL:         extDDL,
		Fingerprint: "fp-v4",
	}}, false, true, OriginExternal, false, false); err != nil {
		t.Fatal(err)
	}
	attr, _ = store.LoadAttribution(ws.ID)
	ext, ok := attr.External[viewPath]
	if !ok || ext.Deleted || ext.Hash != ddl.HashDDL(extDDL) {
		t.Fatalf("expected external entry with hash, got %+v", ext)
	}

	// 6. Editing on top via Realtime keeps ExternalEntry so git/status surfaces mine_on_external.
	if _, err := engine.ApplySnapshotWithOrigin(ws, cfg, []ddl.SchemaObject{{
		Ref:         viewRef,
		DDL:         "CREATE VIEW public.v_sales AS SELECT 5 AS mine_on_ext;\n",
		Fingerprint: "fp-v5",
	}}, false, true, OriginRealtime, false, false); err != nil {
		t.Fatal(err)
	}
	attr, _ = store.LoadAttribution(ws.ID)
	if attr.External[viewPath].Hash != ddl.HashDDL(extDDL) {
		t.Fatalf("expected base external hash preserved for mine_on_external detection, got %+v", attr.External[viewPath])
	}

	// 7. InvalidateDiscardedExternal clears fingerprint (for tracked) and removes key (for untracked).
	newRef := ddl.ObjectRef{Database: "app", Schema: "public", Type: ddl.TypeView, Name: "v_new"}
	newPath := "public/views/v_new.sql"
	if _, err := engine.ApplySnapshotWithOrigin(ws, cfg, []ddl.SchemaObject{{
		Ref:         newRef,
		DDL:         "CREATE VIEW public.v_new AS SELECT 1;\n",
		Fingerprint: "fp-new",
	}}, false, true, OriginExternal, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.InvalidateDiscardedExternal(ws, map[string]bool{viewPath: true, newPath: true}, map[string]bool{newPath: true}, nil); err != nil {
		t.Fatal(err)
	}
	st, _ = store.LoadState(ws.ID)
	if st.Objects[viewRef.Key()].Fingerprint != "" {
		t.Fatalf("expected tracked discarded external fingerprint cleared, got %q", st.Objects[viewRef.Key()].Fingerprint)
	}
	if _, exists := st.Objects[newRef.Key()]; exists {
		t.Fatalf("expected untracked discarded external object removed from state")
	}
	attr, _ = store.LoadAttribution(ws.ID)
	if len(attr.External) != 0 {
		t.Fatalf("expected external entries removed after invalidate, got %+v", attr.External)
	}
}

func TestPostgresSelectiveBatchingAndRoutinesPageSize(t *testing.T) {
	p := &PostgresPlanner{}
	cfg := config.DefaultTeamConfig(config.DialectPostgres)

	// 450 changed tables -> 3 selective batches (200 + 200 + 50) instead of full catalog fallback.
	refs := make([]ddl.ObjectRef, 0, 450)
	for i := 0; i < 450; i++ {
		refs = append(refs, ddl.ObjectRef{
			Database: "oti",
			Schema:   "oti",
			Type:     ddl.TypeTable,
			Name:     "tbl_" + string(rune('a'+(i%26))) + "_" + string(rune('0'+(i/26)%10)) + "_" + string(rune('a'+(i/260)%26)),
		})
	}
	steps := p.BuildCatalogPlan(cfg, "oti", []string{"oti"}, refs)
	colSteps := 0
	for _, s := range steps {
		if s.ID == "pg_columns" {
			colSteps++
			if !strings.Contains(s.SQL, "IN ((") {
				t.Fatalf("expected selective tuple IN-list, got:\n%s", s.SQL)
			}
		}
	}
	if colSteps != 3 {
		t.Fatalf("expected 3 selective pg_columns batches for 450 tables, got %d (total steps=%d)", colSteps, len(steps))
	}

	// Verify pg_routines uses MaxRows=500, deferred pg_get_functiondef, and p.oid tiebreaker.
	fullSteps := p.BuildCatalogPlan(cfg, "mcgdata", []string{"mcgdata"}, nil)
	foundRoutines := false
	for _, s := range fullSteps {
		if s.ID == "pg_routines" {
			foundRoutines = true
			if s.MaxRows != 500 {
				t.Fatalf("expected pg_routines MaxRows=500, got %d", s.MaxRows)
			}
			if !strings.Contains(s.SQL, "pg_get_functiondef(s.oid)") || !strings.Contains(s.SQL, "s.oid") {
				t.Fatalf("expected deferred pg_get_functiondef(s.oid) and oid tiebreaker:\n%s", s.SQL)
			}
		}
	}
	if !foundRoutines {
		t.Fatalf("expected pg_routines step in full catalog plan")
	}
}

func TestOverloadDetectionAcrossChunksAndLongSignatures(t *testing.T) {
	dataDir := t.TempDir()
	repoDir := t.TempDir()
	store, err := state.NewStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(store, nil)
	ws := config.WorkspaceMapping{
		ID:       "ws-ov",
		Name:     "Overload Test",
		Dialect:  config.DialectPostgres,
		RepoPath: repoDir,
	}
	cfg := config.DefaultTeamConfig(config.DialectPostgres)

	refA := ddl.ObjectRef{
		Database:  "mcgdata",
		Schema:    "mcgdata",
		Type:      ddl.TypeProcedure,
		Name:      "insert_acost_dc",
		Signature: "IN p_id integer, IN p_val text",
	}
	refB := ddl.ObjectRef{
		Database:  "mcgdata",
		Schema:    "mcgdata",
		Type:      ddl.TypeProcedure,
		Name:      "insert_acost_dc",
		Signature: "IN p_id integer, IN p_val numeric",
	}

	// Simulate fpBuf having both overloads before chunk 1 arrives.
	engine.ResetFingerprintBuffer(ws.ID, "mcgdata")
	engine.PushFingerprints(ws.ID, "mcgdata", []ddl.ObjectFingerprint{
		{Ref: refA, Fingerprint: "fp-a"},
		{Ref: refB, Fingerprint: "fp-b"},
	})

	// Apply overload A alone (chunk 1) and overload B alone (chunk 2).
	repA, err := engine.ApplySnapshotWithOrigin(ws, cfg, []ddl.SchemaObject{{
		Ref: refA, DDL: "CREATE PROCEDURE mcgdata.insert_acost_dc(p_id int, p_val text) AS $$ BEGIN END; $$ LANGUAGE plpgsql;\n",
	}}, false, true, OriginExternal, false, false)
	if err != nil || len(repA.Added) != 1 {
		t.Fatalf("chunk 1 failed: rep=%+v err=%v", repA, err)
	}
	repB, err := engine.ApplySnapshotWithOrigin(ws, cfg, []ddl.SchemaObject{{
		Ref: refB, DDL: "CREATE PROCEDURE mcgdata.insert_acost_dc(p_id int, p_val numeric) AS $$ BEGIN END; $$ LANGUAGE plpgsql;\n",
	}}, false, true, OriginExternal, false, false)
	if err != nil || len(repB.Added) != 1 {
		t.Fatalf("chunk 2 failed: rep=%+v err=%v", repB, err)
	}

	if repA.Added[0] == repB.Added[0] {
		t.Fatalf("overloads split across chunks collided on %s", repA.Added[0])
	}
	if !strings.Contains(repA.Added[0], "__") || !strings.Contains(repB.Added[0], "__") {
		t.Fatalf("expected both overloads to get __<sig> suffixes: %s, %s", repA.Added[0], repB.Added[0])
	}
}

func TestOracleSelectiveBatchingTypeBodyAndStreamBuffer(t *testing.T) {
	o := &OraclePlanner{}
	cfg := config.DefaultTeamConfig(config.DialectOracle)

	// 1. Fingerprint query combines TYPE + TYPE BODY via BODY_FP and never emits TYPE BODY as separate OBJECT_TYPE.
	fpStep := o.BuildFingerprintQuery(cfg, "mcgdata", []string{"MCGDATA"})
	if fpStep == nil {
		t.Fatalf("expected ora_fingerprints step")
	}
	if !strings.Contains(fpStep.SQL, "BODY_FP") || strings.Contains(fpStep.SQL, "'TYPE BODY')") {
		t.Fatalf("expected BODY_FP scalar subquery and no separate TYPE BODY in OBJECT_TYPE IN-list:\n%s", fpStep.SQL)
	}
	fps, err := o.ParseFingerprints("mcgdata", QueryResult{
		StepID: "ora_fingerprints",
		Rows: [][]any{
			{"MCGDATA", "TYPE", "PLJSON", "2025-01-01T00:00:00", "2025-01-01:00:00:00", "VALID", "2025-01-02T00:00:00|2025-01-02:00:00:00|VALID"},
			{"MCGDATA", "TYPE", "SIMPLE_OBJ", "2025-01-01T00:00:00", "2025-01-01:00:00:00", "VALID", nil},
		},
	})
	if err != nil || len(fps) != 2 {
		t.Fatalf("unexpected ParseFingerprints: %+v err=%v", fps, err)
	}
	if !strings.Contains(fps[0].Fingerprint, "||2025-01-02T00:00:00|") {
		t.Fatalf("expected combined spec||body fingerprint for PLJSON, got %q", fps[0].Fingerprint)
	}
	if strings.Contains(fps[1].Fingerprint, "||") {
		t.Fatalf("expected plain spec fingerprint for SIMPLE_OBJ without body, got %q", fps[1].Fingerprint)
	}

	// 2. Selective BuildCatalogPlan batches procedures (60/batch) and package bodies (15/batch),
	// excludes BIN$%, fetches TYPE+TYPE BODY together, and emits 0 table steps when no tables changed.
	refs := make([]ddl.ObjectRef, 0, 170)
	for i := 0; i < 130; i++ {
		refs = append(refs, ddl.ObjectRef{
			Database: "mcgdata", Schema: "MCGDATA", Type: ddl.TypeProcedure,
			Name: "SP_" + string(rune('A'+(i/26))) + "_" + string(rune('A'+(i%26))),
		})
	}
	for i := 0; i < 35; i++ {
		refs = append(refs, ddl.ObjectRef{
			Database: "mcgdata", Schema: "MCGDATA", Type: ddl.TypePackageBody,
			Name: "PKG_" + string(rune('A'+(i/26))) + "_" + string(rune('A'+(i%26))),
		})
	}
	refs = append(refs, ddl.ObjectRef{Database: "mcgdata", Schema: "MCGDATA", Type: ddl.TypeType, Name: "PLJSON"})

	steps := o.BuildCatalogPlan(cfg, "mcgdata", []string{"MCGDATA"}, refs)
	procBatches, pkgBodyBatches, typeBatches, tableSteps := 0, 0, 0, 0
	for _, s := range steps {
		switch s.ID {
		case "ora_columns", "ora_constraints", "ora_table_comments":
			tableSteps++
		case "ora_all_source":
			if !strings.Contains(s.SQL, "NAME NOT LIKE 'BIN$%'") {
				t.Fatalf("ora_all_source missing BIN$%% filter:\n%s", s.SQL)
			}
			if !strings.Contains(s.SQL, "NAME IN (") {
				t.Fatalf("expected indexed NAME IN (...) batching:\n%s", s.SQL)
			}
			if strings.Contains(s.SQL, "TYPE = 'PROCEDURE'") {
				procBatches++
			} else if strings.Contains(s.SQL, "TYPE = 'PACKAGE BODY'") {
				pkgBodyBatches++
			} else if strings.Contains(s.SQL, "TYPE IN ('TYPE', 'TYPE BODY')") {
				typeBatches++
			}
		}
	}
	if tableSteps != 0 {
		t.Fatalf("expected 0 table steps when only source objects changed, got %d", tableSteps)
	}
	if procBatches != 3 {
		t.Fatalf("expected 3 procedure batches for 130 procedures (60+60+10), got %d", procBatches)
	}
	if pkgBodyBatches != 3 {
		t.Fatalf("expected 3 package body batches for 35 package bodies (15+15+5), got %d", pkgBodyBatches)
	}
	if typeBatches != 1 {
		t.Fatalf("expected 1 TYPE+TYPE BODY batch, got %d", typeBatches)
	}

	// 3. Stream buffer reassembles a PACKAGE BODY split across 2 RPC chunks + combines TYPE & TYPE BODY whole.
	store, err := state.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(store, nil)
	engine.ResetStreamBuffer("ws-ora", "mcgdata")
	engine.PushStreamChunk("ws-ora", "mcgdata", QueryResult{
		StepID: "ora_all_source",
		Rows: [][]any{
			{"MCGDATA", "PACKAGE BODY", "BIG_PKG", 1, "PACKAGE BODY BIG_PKG AS\n"},
			{"MCGDATA", "PACKAGE BODY", "BIG_PKG", 2, "  PROCEDURE P1 IS BEGIN NULL; END;\n"},
			{"MCGDATA", "TYPE", "PLJSON", 1, "TYPE PLJSON AS OBJECT (v NUMBER);\n"},
		},
	})
	engine.PushStreamChunk("ws-ora", "mcgdata", QueryResult{
		StepID: "ora_all_source",
		Rows: [][]any{
			{"MCGDATA", "PACKAGE BODY", "BIG_PKG", 3, "END BIG_PKG;\n"},
			{"MCGDATA", "TYPE BODY", "PLJSON", 1, "TYPE BODY PLJSON AS\n"},
			{"MCGDATA", "TYPE BODY", "PLJSON", 2, "END;\n"},
		},
	})
	buffered, complete := engine.TakeStreamBuffer("ws-ora", "mcgdata")
	if !complete || len(buffered) != 2 {
		t.Fatalf("expected 2 buffered chunks, got len=%d complete=%v", len(buffered), complete)
	}
	objs, parseComplete, err := o.ParseObjects(cfg, "mcgdata", buffered)
	if err != nil || !parseComplete || len(objs) != 2 {
		t.Fatalf("unexpected ParseObjects from streamBuf: len=%d complete=%v err=%v", len(objs), parseComplete, err)
	}
	var gotPkg, gotType string
	for _, obj := range objs {
		if obj.Ref.Type == ddl.TypePackageBody && obj.Ref.Name == "BIG_PKG" {
			gotPkg = obj.DDL
		}
		if obj.Ref.Type == ddl.TypeType && obj.Ref.Name == "PLJSON" {
			gotType = obj.DDL
		}
	}
	if !strings.Contains(gotPkg, "CREATE OR REPLACE PACKAGE BODY BIG_PKG AS") || !strings.Contains(gotPkg, "END BIG_PKG;") {
		t.Fatalf("streamBuf failed to reassemble split PACKAGE BODY:\n%s", gotPkg)
	}
	if !strings.Contains(gotType, "CREATE OR REPLACE TYPE PLJSON AS OBJECT") || !strings.Contains(gotType, "CREATE OR REPLACE TYPE BODY PLJSON AS") {
		t.Fatalf("expected combined TYPE + TYPE BODY DDL:\n%s", gotType)
	}
}
