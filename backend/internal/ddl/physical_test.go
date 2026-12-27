package ddl

import (
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
)

func TestNormalizeKeepsUserContent(t *testing.T) {
	norm := config.NormalizationConfig{StripTablespace: true, StripStorage: true, StripOwner: true, LineEnding: "lf"}
	keep := []struct {
		dialect string
		typ     ObjectType
		sql     string
	}{
		{config.DialectOracle, TypeTable, "CREATE TABLE HR.T (\n    ID NUMBER,\n    LOGGING_LEVEL VARCHAR2(200),\n    COMPRESS_TYPE VARCHAR2(10),\n    LOGGING VARCHAR2(1),\n    TABLESPACE VARCHAR2(30),\n    STORAGE (10)\n);\n"},
		{config.DialectOracle, TypeTable, "CREATE TABLE LOGGING (\n    A NUMBER DEFAULT 'x TABLESPACE users)',\n    CONSTRAINT C CHECK (A = 1 OR LOGGING = 'Y')\n);\n\nCOMMENT ON TABLE LOGGING IS 'uses TABLESPACE users NOLOGGING; ok';\nCOMMENT ON COLUMN LOGGING.A IS 'it''s in TABLESPACE x';\n"},
		{config.DialectOracle, TypeView, "CREATE OR REPLACE VIEW HR.V AS\nSELECT a.pct PCTFREE_1, b.c TABLESPACE , d LOGGING\nFROM t;\n"},
		{config.DialectOracle, TypeMaterializedView, "CREATE MATERIALIZED VIEW HR.M AS\nSELECT x LOGGING, y TABLESPACE FROM t STORAGE;\n"},
		{config.DialectOracle, TypeType, "CREATE OR REPLACE TYPE T AS OBJECT (A NUMBER, LOGGING NUMBER, TABLESPACE VARCHAR2(3));\n"},
		{config.DialectOracle, TypeIndex, "CREATE INDEX HR.I ON HR.T (ID, LOGGING);\n"},
		{config.DialectPostgres, TypeTable, "CREATE TABLE s.t (\n    id integer,\n    tablespace character varying(30)\n);\n"},
		{config.DialectPostgres, TypeView, "CREATE OR REPLACE VIEW s.v AS\n SELECT x.a tablespace FROM x;\n"},
	}
	for _, tc := range keep {
		if got := NormalizeDDL(tc.sql, tc.dialect, tc.typ, norm); got != tc.sql {
			t.Errorf("%s %s changed:\n--- want\n%s--- got\n%s", tc.dialect, tc.typ, tc.sql, got)
		}
	}

	strip := []struct {
		dialect  string
		typ      ObjectType
		sql, out string
	}{
		{config.DialectOracle, TypeTable,
			`CREATE TABLE "HR"."T" ("LOGGING_LEVEL" NUMBER(10,2)) SEGMENT CREATION DEFERRED PCTFREE 10 INITRANS 1 COMPRESS FOR OLTP LOGGING STORAGE(INITIAL 65536 BUFFER_POOL DEFAULT) TABLESPACE "USERS" ;`,
			"CREATE TABLE \"HR\".\"T\" (\"LOGGING_LEVEL\" NUMBER(10,2)) ;\n"},
		{config.DialectOracle, TypeMaterializedView, "CREATE MATERIALIZED VIEW HR.M NOLOGGING TABLESPACE X BUILD IMMEDIATE AS SELECT a LOGGING FROM t;",
			"CREATE MATERIALIZED VIEW HR.M BUILD IMMEDIATE AS SELECT a LOGGING FROM t;\n"},
		{config.DialectOracle, TypeIndex, "CREATE INDEX I ON T (LOGGING) NOLOGGING TABLESPACE X;", "CREATE INDEX I ON T (LOGGING);\n"},
		{config.DialectPostgres, TypeIndex, "CREATE INDEX i ON t USING btree (a) TABLESPACE fast WHERE (tablespace = 'TABLESPACE x');",
			"CREATE INDEX i ON t USING btree (a) WHERE (tablespace = 'TABLESPACE x');\n"},
	}
	for _, tc := range strip {
		if got := NormalizeDDL(tc.sql, tc.dialect, tc.typ, norm); got != tc.out {
			t.Errorf("%s %s:\n--- want\n%s--- got\n%s", tc.dialect, tc.typ, tc.out, got)
		}
	}
}
