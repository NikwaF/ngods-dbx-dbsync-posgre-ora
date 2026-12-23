package ddl

import (
	"strings"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
)

func TestParseDDLStatement(t *testing.T) {
	cases := []struct {
		sql      string
		def      string
		wantNil  bool
		action   string
		objType  ObjectType
		schema   string
		name     string
		reconcil bool
	}{
		{
			sql:     "SELECT * FROM public.orders WHERE id = 1",
			def:     "public",
			wantNil: true,
		},
		{
			sql:     "-- comment\nCREATE OR REPLACE PROCEDURE hr.sp_promote_emp(p_id NUMBER) AS BEGIN NULL; END;",
			def:     "HR",
			action:  "CREATE",
			objType: TypeProcedure,
			schema:  "hr",
			name:    "sp_promote_emp",
		},
		{
			sql:     "CREATE OR REPLACE EDITIONABLE PACKAGE BODY \"HR\".\"EMP_PKG\" AS END;",
			def:     "HR",
			action:  "CREATE",
			objType: TypePackageBody,
			schema:  "HR",
			name:    "EMP_PKG",
		},
		{
			sql:      "CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_orders_created ON public.orders(created_at);",
			def:      "public",
			action:   "CREATE",
			objType:  TypeIndex,
			schema:   "public",
			name:     "idx_orders_created",
			reconcil: false,
		},
		{
			sql:      "ALTER TABLE billing.invoices ADD COLUMN note text;",
			def:      "public",
			action:   "ALTER",
			objType:  TypeTable,
			schema:   "billing",
			name:     "invoices",
			reconcil: false,
		},
		{
			sql:      "DROP FUNCTION IF EXISTS public.fn_old_calc(int);",
			def:      "public",
			action:   "DROP",
			objType:  TypeFunction,
			schema:   "public",
			name:     "fn_old_calc",
			reconcil: false,
		},
		{
			sql:      "RENAME public.old_orders TO new_orders;",
			def:      "public",
			action:   "RENAME",
			objType:  "",
			schema:   "public",
			name:     "new_orders",
			reconcil: true,
		},
		{
			sql:      "RENAME TABLE public.old_orders TO new_orders;",
			def:      "public",
			action:   "RENAME",
			objType:  "",
			schema:   "public",
			name:     "new_orders",
			reconcil: true,
		},
		{
			sql:     "COMMENT ON COLUMN public.orders.status IS 'Order state';",
			def:     "public",
			action:  "COMMENT",
			objType: TypeTable,
			schema:  "public",
			name:    "orders",
		},
	}

	for _, tc := range cases {
		got := ParseDDLStatement(tc.sql, tc.def)
		if tc.wantNil {
			if got != nil {
				t.Fatalf("expected nil for %q, got %+v", tc.sql, got)
			}
			continue
		}
		if got == nil {
			t.Fatalf("expected parsed DDL for %q, got nil", tc.sql)
		}
		if got.Action != tc.action || got.Type != tc.objType || got.Schema != tc.schema || got.Name != tc.name {
			t.Fatalf("for %q got %+v, want action=%s type=%s schema=%s name=%s", tc.sql, got, tc.action, tc.objType, tc.schema, tc.name)
		}
		if got.NeedsSchemaReconcile != tc.reconcil {
			t.Fatalf("for %q got reconcile=%v, want %v", tc.sql, got.NeedsSchemaReconcile, tc.reconcil)
		}
	}
}

func TestNormalizeDDLPostgresAndOracle(t *testing.T) {
	norm := config.NormalizationConfig{
		StripTablespace: true,
		StripStorage:    true,
		StripOwner:      true,
		LineEnding:      "lf",
	}

	pgRaw := "CREATE TABLE public.orders (\r\n    id bigint NOT NULL\r\n) TABLESPACE pg_default;\r\nALTER TABLE public.orders OWNER TO app_admin;\r\n"
	pgOut := NormalizeDDL(pgRaw, config.DialectPostgres, TypeTable, norm)
	if strings.Contains(pgOut, "OWNER TO") || strings.Contains(pgOut, "TABLESPACE") || strings.Contains(pgOut, "\r") {
		t.Fatalf("PG noise not stripped: %q", pgOut)
	}

	oraRaw := `CREATE TABLE "HR"."EMPLOYEES" ("ID" NUMBER) SEGMENT CREATION IMMEDIATE PCTFREE 10 INITRANS 1 STORAGE(INITIAL 65536 NEXT 1048576 BUFFER_POOL DEFAULT) TABLESPACE "USERS" ;`
	oraOut := NormalizeDDL(oraRaw, config.DialectOracle, TypeTable, norm)
	for _, noise := range []string{"SEGMENT CREATION", "PCTFREE", "INITRANS", "STORAGE(", "TABLESPACE"} {
		if strings.Contains(oraOut, noise) {
			t.Fatalf("Oracle noise %q not stripped: %q", noise, oraOut)
		}
	}

	// Procedure indentation must be preserved intact.
	procRaw := "CREATE OR REPLACE EDITIONABLE PROCEDURE sp_test AS\r\nBEGIN\r\n    IF TRUE THEN\r\n        NULL;\r\n    END IF;\r\nEND;\r\n"
	procOut := NormalizeDDL(procRaw, config.DialectOracle, TypeProcedure, norm)
	if !strings.Contains(procOut, "        NULL;\n") {
		t.Fatalf("procedure indentation lost: %q", procOut)
	}
	if strings.Contains(procOut, "EDITIONABLE") {
		t.Fatalf("EDITIONABLE should be normalized: %q", procOut)
	}

	// GitBlobSHA1 must normalize CRLF/LF identically.
	if GitBlobSHA1("SELECT 1;\r\n") != GitBlobSHA1("SELECT 1;\n") {
		t.Fatalf("GitBlobSHA1 should normalize CRLF and LF identically")
	}
	if len(GitBlobSHA1("SELECT 1;\n")) != 40 {
		t.Fatalf("expected 40-char SHA-1 hex OID")
	}
}

func TestRelativePath(t *testing.T) {
	ref := ObjectRef{Database: "app", Schema: "public", Type: TypeFunction, Name: "fn_calc", Signature: "integer, text"}
	if got := RelativePath(ref, "database", false, true, true); got != "database/public/functions/fn_calc__int4_text.sql" {
		t.Fatalf("unexpected overload path: %s", got)
	}
	if got := RelativePath(ref, "", true, false, true); got != "app/public/functions/fn_calc.sql" {
		t.Fatalf("unexpected multi-db path: %s", got)
	}

	// Long overloaded signatures sharing an identical 64-char prefix must produce distinct filenames.
	refA := ObjectRef{
		Database:  "mcgdata",
		Schema:    "mcgdata",
		Type:      TypeProcedure,
		Name:      "excelgen$setbindvariable",
		Signature: `IN p_ctxid "excelgen$ctxhandle", IN p_sheetid "excelgen$sheethandle", IN p_bindname text, IN p_bindvalue double precision`,
	}
	refB := ObjectRef{
		Database:  "mcgdata",
		Schema:    "mcgdata",
		Type:      TypeProcedure,
		Name:      "excelgen$setbindvariable",
		Signature: `IN p_ctxid "excelgen$ctxhandle", IN p_sheetid "excelgen$sheethandle", IN p_bindname text, IN p_bindvalue text`,
	}
	pathA := RelativePath(refA, "", true, true, true)
	pathB := RelativePath(refB, "", true, true, true)
	if pathA == pathB {
		t.Fatalf("expected distinct paths for long overloaded signatures, both got: %s", pathA)
	}
	if got := sanitizeSignature(refA.Signature, true); len(got) > 64 {
		t.Fatalf("expected truncated signature <= 64 chars, got len=%d (%s)", len(got), got)
	}
}
