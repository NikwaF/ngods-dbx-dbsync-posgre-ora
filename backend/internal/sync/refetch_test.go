package sync

import (
	"strings"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
)

func TestOracleOneTimeRefetchAfterUpgrade(t *testing.T) {
	e, ws, cfg := newTestEngine(t, config.DialectOracle)
	o := &OraclePlanner{}
	rows := [][]any{
		{"HR", "TABLE", "T", "2026-01-01", "ts", "VALID", nil},
		{"HR", "VIEW", "V", "2026-01-01", "ts", "VALID", nil},
		{"HR", "PROCEDURE", "P", "2026-01-01", "ts", "VALID", nil},
	}
	// State written by v0.1.29: same DB versions, unmarked fingerprints.
	var objs []ddl.SchemaObject
	for _, r := range rows {
		typ := mapOracleType(r[1].(string))
		objs = append(objs, buildSchemaObject("db", "HR", typ, r[2].(string), "", "CREATE "+r[2].(string)+";\n", "2026-01-01|ts|VALID"))
	}
	mustApply(t, e, ws, cfg, objs)

	diff := func() []ddl.ObjectRef {
		e.BeginSession(ws.ID, "db")
		e.ResetFingerprintBuffer(ws.ID, "db")
		fps, err := o.ParseFingerprints("db", QueryResult{Rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		e.PushFingerprints(ws.ID, "db", fps)
		ch, _, err := e.ComputeFingerprintDiff(ws.ID, "db", cfg, true)
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	if ch := diff(); len(ch) != 2 {
		t.Fatalf("expected table and view (not the procedure) to be fetched again, got %+v", ch)
	}
	for i := range objs {
		objs[i].Fingerprint = "" // taken from the streamed fingerprints, as in a real sync
	}
	if rep := mustApply(t, e, ws, cfg, objs[:2]); rep.Unchanged != 2 {
		t.Fatalf("identical content must not rewrite files: %+v", rep)
	}
	if ch := diff(); len(ch) != 0 {
		t.Fatalf("refetch must happen only once, got %+v", ch)
	}
}

func TestOracleCharLengthSemantics(t *testing.T) {
	o, cfg := &OraclePlanner{}, config.DefaultTeamConfig(config.DialectOracle)
	for _, s := range o.BuildCatalogPlan(cfg, "db", []string{"HR"}, nil) {
		if s.ID == "ora_columns" && !strings.Contains(s.SQL, "THEN c.CHAR_LENGTH ELSE c.DATA_LENGTH END") {
			t.Fatalf("character columns must use CHAR_LENGTH:\n%s", s.SQL)
		}
	}
}

func TestPostgresFingerprintSQLIsWellFormed(t *testing.T) {
	cfg := config.DefaultTeamConfig(config.DialectPostgres)
	for _, s := range (&PostgresPlanner{}).BuildFingerprintSteps(cfg, "db", []string{"app"}) {
		if strings.Contains(s.SQL, "%!") || strings.Contains(s.SQL, "%%") {
			t.Fatalf("%s has broken formatting:\n%s", s.ID, s.SQL)
		}
		if s.ID == "pg_fp_views" && !strings.Contains(s.SQL, "ILIKE '%tablespace%'") {
			t.Fatalf("missing refetch marker:\n%s", s.SQL)
		}
	}
}
