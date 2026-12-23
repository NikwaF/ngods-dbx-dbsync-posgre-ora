package deploy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/state"
)

type fakeHEAD struct {
	files map[string]string
}

func (f fakeHEAD) ShowFileAtHEAD(_ context.Context, _ string, relPath string) (string, error) {
	if s, ok := f.files[relPath]; ok {
		return s, nil
	}
	return "", os.ErrNotExist
}

func TestDetectDriftAddedModifiedDeleted(t *testing.T) {
	repo := t.TempDir()
	cfg := config.DefaultTeamConfig(config.DialectPostgres)
	ws := config.WorkspaceMapping{
		ID:              "ws-1",
		Name:            "Test PG",
		Dialect:         config.DialectPostgres,
		RepoPath:        repo,
		DefaultDatabase: "appdb",
		Environment:     "dev",
	}

	// Write existing unchanged file, modified file, and brand new file.
	writeTestFile(t, repo, "public/tables/unchanged.sql", "CREATE TABLE public.unchanged (\n  id integer\n);\n")
	writeTestFile(t, repo, "public/views/v_sales.sql", "CREATE VIEW public.v_sales AS SELECT 2 AS x;\n")
	writeTestFile(t, repo, "public/functions/fn_new.sql", "CREATE FUNCTION public.fn_new() RETURNS integer AS $$ SELECT 1 $$ LANGUAGE sql;\n")

	unchangedNorm := ddl.NormalizeDDL("CREATE TABLE public.unchanged (\n  id integer\n);\n", cfg.Dialect, ddl.TypeTable, cfg.Normalization)
	oldViewNorm := ddl.NormalizeDDL("CREATE VIEW public.v_sales AS SELECT 1 AS x;\n", cfg.Dialect, ddl.TypeView, cfg.Normalization)

	st := &state.WorkspaceState{
		WorkspaceID: ws.ID,
		Objects: map[string]state.TrackedObject{
			"appdb.public/tables/unchanged": {
				Key:          "appdb.public/tables/unchanged",
				Ref:          ddl.ObjectRef{Database: "appdb", Schema: "public", Type: ddl.TypeTable, Name: "unchanged"},
				RelativePath: "public/tables/unchanged.sql",
				ContentHash:  ddl.HashDDL(unchangedNorm),
			},
			"appdb.public/views/v_sales": {
				Key:          "appdb.public/views/v_sales",
				Ref:          ddl.ObjectRef{Database: "appdb", Schema: "public", Type: ddl.TypeView, Name: "v_sales"},
				RelativePath: "public/views/v_sales.sql",
				ContentHash:  ddl.HashDDL(oldViewNorm),
			},
			"appdb.public/tables/dropped_tbl": {
				Key:          "appdb.public/tables/dropped_tbl",
				Ref:          ddl.ObjectRef{Database: "appdb", Schema: "public", Type: ddl.TypeTable, Name: "dropped_tbl"},
				RelativePath: "public/tables/dropped_tbl.sql",
				ContentHash:  "deadbeef",
			},
		},
	}

	rep, err := DetectDrift(ws, cfg, st)
	if err != nil {
		t.Fatalf("DetectDrift error: %v", err)
	}
	if rep.AddedCount != 1 || rep.ModifiedCount != 1 || rep.DeletedCount != 1 {
		t.Fatalf("expected 1/1/1 drift, got added=%d modified=%d deleted=%d", rep.AddedCount, rep.ModifiedCount, rep.DeletedCount)
	}

	// Verify Git-accelerated fast path skips reading clean files whose GitBlobSHA1 matches index OID.
	unchangedOID := ddl.GitBlobSHA1(unchangedNorm)
	obj := st.Objects["appdb.public/tables/unchanged"]
	obj.GitBlobSHA1 = unchangedOID
	st.Objects["appdb.public/tables/unchanged"] = obj

	fastRep, backfilled, err := DetectDriftWithGit(ws, cfg, st, &GitDriftInput{
		IndexOIDs: map[string]string{
			"public/tables/unchanged.sql": unchangedOID,
			"public/views/v_sales.sql":    "changed-oid",
		},
		DirtyPaths: map[string]bool{
			"public/tables/dropped_tbl.sql": true,
		},
		UntrackedPaths: []string{"public/functions/fn_new.sql"},
	})
	if err != nil {
		t.Fatalf("DetectDriftWithGit error: %v", err)
	}
	if backfilled {
		t.Fatalf("expected backfilled=false when unchanged file already had matching GitBlobSHA1")
	}
	if fastRep.AddedCount != 1 || fastRep.ModifiedCount != 1 || fastRep.DeletedCount != 1 {
		t.Fatalf("expected 1/1/1 fast drift, got added=%d modified=%d deleted=%d", fastRep.AddedCount, fastRep.ModifiedCount, fastRep.DeletedCount)
	}
	if fastRep.FilesRead != 3 {
		t.Fatalf("expected fast scan to skip unchanged file (FilesRead=3), got FilesRead=%d", fastRep.FilesRead)
	}
	if fastRep.ScanMode != "git-fast" {
		t.Fatalf("expected scanMode=git-fast, got %q", fastRep.ScanMode)
	}
}

func TestBuildDeployPreviewOracleAndTableDiff(t *testing.T) {
	repo := t.TempDir()
	cfg := config.DefaultTeamConfig(config.DialectOracle)
	ws := config.WorkspaceMapping{
		ID:          "ws-ora",
		Name:        "Oracle Test",
		Dialect:     config.DialectOracle,
		RepoPath:    repo,
		Environment: "prod",
	}

	oldTbl := "CREATE TABLE MCGDATA.EMP (\n  ID NUMBER(10) NOT NULL,\n  NAME VARCHAR2(100)\n);\n"
	newTbl := "CREATE TABLE MCGDATA.EMP (\n  ID NUMBER(10) NOT NULL,\n  NAME VARCHAR2(200),\n  EMAIL VARCHAR2(120)\n);\n"
	procSQL := "CREATE PROCEDURE MCGDATA.SP_HELLO AS\nBEGIN\n  NULL;\nEND;\n"

	writeTestFile(t, repo, "MCGDATA/tables/EMP.sql", newTbl)
	writeTestFile(t, repo, "MCGDATA/procedures/SP_HELLO.sql", procSQL)

	items := []DriftItem{
		{Path: "MCGDATA/tables/EMP.sql", Schema: "MCGDATA", Type: ddl.TypeTable, Name: "EMP", Kind: DriftModified},
		{Path: "MCGDATA/procedures/SP_HELLO.sql", Schema: "MCGDATA", Type: ddl.TypeProcedure, Name: "SP_HELLO", Kind: DriftAdded},
		{Path: "MCGDATA/views/OLD_V.sql", Schema: "MCGDATA", Type: ddl.TypeView, Name: "OLD_V", Kind: DriftDeleted},
	}

	head := fakeHEAD{files: map[string]string{"MCGDATA/tables/EMP.sql": oldTbl}}
	preview := BuildDeployPreview(context.Background(), ws, cfg, head, items, PreviewOptions{
		IncludeDrops: false,
		Branch:       "master",
	})

	if !strings.Contains(preview.SQL, "ALTER TABLE MCGDATA.EMP ADD (EMAIL VARCHAR2(120));") {
		t.Fatalf("expected Oracle ADD column SQL, got:\n%s", preview.SQL)
	}
	if !strings.Contains(preview.SQL, "CREATE OR REPLACE PROCEDURE MCGDATA.SP_HELLO") {
		t.Fatalf("expected CREATE OR REPLACE upgrade, got:\n%s", preview.SQL)
	}
	if !strings.Contains(preview.SQL, "\n/") {
		t.Fatalf("expected Oracle PL/SQL '/' terminator, got:\n%s", preview.SQL)
	}
	if !strings.Contains(preview.SQL, "-- DROP VIEW MCGDATA.OLD_V;") {
		t.Fatalf("expected commented DROP by default, got:\n%s", preview.SQL)
	}
	if preview.HasDestructive {
		t.Fatalf("expected HasDestructive=false when IncludeDrops=false")
	}

	previewDrops := BuildDeployPreview(context.Background(), ws, cfg, head, items, PreviewOptions{
		IncludeDrops: true,
	})
	if !strings.Contains(previewDrops.SQL, "\nDROP VIEW MCGDATA.OLD_V;") || !previewDrops.HasDestructive {
		t.Fatalf("expected uncommented DROP when IncludeDrops=true, got:\n%s", previewDrops.SQL)
	}
}

func TestBuildDeployPreviewPostgresTransaction(t *testing.T) {
	repo := t.TempDir()
	cfg := config.DefaultTeamConfig(config.DialectPostgres)
	ws := config.WorkspaceMapping{ID: "ws-pg", Name: "PG", Dialect: config.DialectPostgres, RepoPath: repo}
	writeTestFile(t, repo, "public/views/v_ok.sql", "CREATE VIEW public.v_ok AS SELECT 1")

	preview := BuildDeployPreview(context.Background(), ws, cfg, nil, []DriftItem{
		{Path: "public/views/v_ok.sql", Schema: "public", Type: ddl.TypeView, Name: "v_ok", Kind: DriftAdded},
	}, PreviewOptions{WrapTransaction: true})

	if !strings.Contains(preview.SQL, "BEGIN;") || !strings.Contains(preview.SQL, "COMMIT;") {
		t.Fatalf("expected BEGIN/COMMIT wrapper for PG, got:\n%s", preview.SQL)
	}
	if !strings.Contains(preview.SQL, "CREATE OR REPLACE VIEW public.v_ok AS SELECT 1;") {
		t.Fatalf("expected trailing semicolon and OR REPLACE, got:\n%s", preview.SQL)
	}
}

func TestExportMigrationFile(t *testing.T) {
	repo := t.TempDir()
	rel, abs, err := ExportMigrationFile(repo, "Release V1 / hotfix", "SELECT 1;\n")
	if err != nil {
		t.Fatalf("ExportMigrationFile error: %v", err)
	}
	if !strings.HasPrefix(rel, "migrations/") || !strings.HasSuffix(rel, "_release_v1___hotfix.sql") {
		t.Fatalf("unexpected relPath: %s", rel)
	}
	data, err := os.ReadFile(abs)
	if err != nil || string(data) != "SELECT 1;\n" {
		t.Fatalf("unexpected exported file content: %q (err=%v)", string(data), err)
	}
}

func writeTestFile(t *testing.T, repo, rel, content string) {
	t.Helper()
	abs := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
