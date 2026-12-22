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
