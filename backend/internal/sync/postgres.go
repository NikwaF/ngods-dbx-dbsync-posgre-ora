package sync

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
)

// PostgresPlanner builds batched read-only pg_catalog queries compatible with DBX host.data:read.
type PostgresPlanner struct{}

func (p *PostgresPlanner) Dialect() string { return config.DialectPostgres }

func (p *PostgresPlanner) ListDatabasesQuery() *QueryStep {
	return &QueryStep{
		ID:      "pg_databases",
		Purpose: "databases",
		SQL:     `SELECT datname FROM pg_database WHERE datistemplate = false AND datallowconn = true ORDER BY datname`,
		MaxRows: 500,
	}
}

func (p *PostgresPlanner) ListSchemasQuery(database string) QueryStep {
	return QueryStep{
		ID:       "pg_schemas",
		Purpose:  "schemas",
		Database: database,
		SQL:      `SELECT nspname FROM pg_namespace WHERE nspname NOT LIKE 'pg_temp_%' AND nspname NOT LIKE 'pg_toast_temp_%' ORDER BY nspname`,
		MaxRows:  1000,
	}
}

// PostgreSQL has no universal LAST_DDL_TIME column on pg_class, so we compute fast
// read-only MD5 fingerprints server-side via BuildFingerprintSteps (MultiFingerprintPlanner).
func (p *PostgresPlanner) BuildFingerprintQuery(_ config.TeamConfig, _ string, _ []string) *QueryStep {
	return nil
}

// BuildFingerprintSteps returns lightweight per-type MD5 fingerprint queries so Sync Now
// only fetches full DDL for objects that actually changed or are new.
// The '|r2' suffix is ddl.FingerprintRev: only objects mentioning "tablespace" can have been
// damaged by older versions, so only those are fetched once more.
func (p *PostgresPlanner) BuildFingerprintSteps(cfg config.TeamConfig, database string, schemas []string) []QueryStep {
	if len(schemas) == 0 {
		return nil
	}
	inSchemas := sqlInList(schemas)
	var steps []QueryStep

	if cfg.AllowsObjectType(string(ddl.TypeTable)) {
		steps = append(steps, QueryStep{
			ID:       "pg_fp_tables",
			Purpose:  "fingerprints:tables",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, 'tables'::text AS obj_type, c.relname, ''::text AS obj_sig,
md5(COALESCE(cols.h, '') || '|' || COALESCE(cons.h, '') || '|' || COALESCE(d.description, '')) || CASE WHEN cols.h ILIKE '%%tablespace%%' THEN '|r2' ELSE '' END AS fp
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN (
  SELECT a.attrelid, string_agg(a.attnum || ':' || a.attname || ':' || pg_catalog.format_type(a.atttypid, a.atttypmod) || ':' || a.attnotnull::text || ':' || COALESCE(pg_get_expr(ad.adbin, ad.adrelid), '') || ':' || COALESCE(cd.description, ''), E'\n' ORDER BY a.attnum) AS h
  FROM pg_attribute a
  JOIN pg_class c2 ON c2.oid = a.attrelid
  JOIN pg_namespace n2 ON n2.oid = c2.relnamespace
  LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
  LEFT JOIN pg_description cd ON cd.objoid = a.attrelid AND cd.objsubid = a.attnum
  WHERE c2.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped AND n2.nspname IN (%s)
  GROUP BY a.attrelid
) cols ON cols.attrelid = c.oid
LEFT JOIN (
  SELECT con.conrelid, string_agg(con.conname || ':' || con.contype::text || ':' || pg_get_constraintdef(con.oid, true), E'\n' ORDER BY con.contype, con.conname) AS h
  FROM pg_constraint con
  JOIN pg_class c3 ON c3.oid = con.conrelid
  JOIN pg_namespace n3 ON n3.oid = c3.relnamespace
  WHERE c3.relkind IN ('r', 'p') AND n3.nspname IN (%s)
  GROUP BY con.conrelid
) cons ON cons.conrelid = c.oid
LEFT JOIN pg_description d ON d.objoid = c.oid AND d.objsubid = 0
WHERE c.relkind IN ('r', 'p') AND n.nspname IN (%s)
ORDER BY n.nspname, c.relname`, inSchemas, inSchemas, inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeView)) {
		steps = append(steps, QueryStep{
			ID:       "pg_fp_views",
			Purpose:  "fingerprints:views",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, 'views'::text AS obj_type, c.relname, ''::text AS obj_sig,
md5(COALESCE(v.def, '')) || CASE WHEN v.def ILIKE '%%tablespace%%' THEN '|r2' ELSE '' END AS fp
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
CROSS JOIN LATERAL (SELECT pg_get_viewdef(c.oid, true) AS def OFFSET 0) v
WHERE c.relkind = 'v' AND n.nspname IN (%s)
ORDER BY n.nspname, c.relname`, inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeMaterializedView)) {
		steps = append(steps, QueryStep{
			ID:       "pg_fp_matviews",
			Purpose:  "fingerprints:matviews",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, 'materialized_views'::text AS obj_type, c.relname, ''::text AS obj_sig,
md5(COALESCE(v.def, '')) || CASE WHEN v.def ILIKE '%%tablespace%%' THEN '|r2' ELSE '' END AS fp
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
CROSS JOIN LATERAL (SELECT pg_get_viewdef(c.oid, true) AS def OFFSET 0) v
WHERE c.relkind = 'm' AND n.nspname IN (%s)
ORDER BY n.nspname, c.relname`, inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeIndex)) {
		implicitFilter := "AND con.oid IS NULL"
		if cfg.Objects.IncludeImplicit {
			implicitFilter = ""
		}
		steps = append(steps, QueryStep{
			ID:       "pg_fp_indexes",
			Purpose:  "fingerprints:indexes",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, 'indexes'::text AS obj_type, i.relname, ''::text AS obj_sig,
md5(COALESCE(pg_get_indexdef(i.oid), '')) AS fp
FROM pg_index ix
JOIN pg_class i ON i.oid = ix.indexrelid
JOIN pg_class t ON t.oid = ix.indrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
LEFT JOIN pg_constraint con ON con.conindid = i.oid
WHERE n.nspname IN (%s) %s
ORDER BY n.nspname, i.relname`, inSchemas, implicitFilter),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeTrigger)) {
		steps = append(steps, QueryStep{
			ID:       "pg_fp_triggers",
			Purpose:  "fingerprints:triggers",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, 'triggers'::text AS obj_type, tg.tgname, c.relname AS obj_sig,
md5(COALESCE(pg_get_triggerdef(tg.oid, true), '')) AS fp
FROM pg_trigger tg
JOIN pg_class c ON c.oid = tg.tgrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE NOT tg.tgisinternal AND n.nspname IN (%s)
ORDER BY n.nspname, tg.tgname, c.relname`, inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeProcedure)) || cfg.AllowsObjectType(string(ddl.TypeFunction)) {
		kinds := []string{}
		if cfg.AllowsObjectType(string(ddl.TypeFunction)) {
			kinds = append(kinds, "'f'")
		}
		if cfg.AllowsObjectType(string(ddl.TypeProcedure)) {
			kinds = append(kinds, "'p'")
		}
		steps = append(steps, QueryStep{
			ID:       "pg_fp_routines",
			Purpose:  "fingerprints:routines",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, CASE p.prokind WHEN 'p' THEN 'procedures' ELSE 'functions' END::text AS obj_type, p.proname,
pg_get_function_identity_arguments(p.oid) AS obj_sig,
md5(COALESCE(p.prosrc, '') || '|' || COALESCE(pg_get_function_arguments(p.oid), '') || '|' || COALESCE(pg_get_function_result(p.oid), '') || '|' || COALESCE(p.proconfig::text, '') || '|' || p.provolatile::text || '|' || p.prosecdef::text || '|' || p.prolang::text) AS fp
FROM pg_proc p
JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE p.prokind IN (%s) AND n.nspname IN (%s)
ORDER BY n.nspname, p.proname, obj_sig`, strings.Join(kinds, ", "), inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeSequence)) {
		steps = append(steps, QueryStep{
			ID:       "pg_fp_sequences",
			Purpose:  "fingerprints:sequences",
			Database: database,
			SQL: fmt.Sprintf(`SELECT schemaname, 'sequences'::text AS obj_type, sequencename, ''::text AS obj_sig,
md5(COALESCE(data_type::text, '') || '|' || COALESCE(start_value::text, '') || '|' || COALESCE(min_value::text, '') || '|' || COALESCE(max_value::text, '') || '|' || COALESCE(increment_by::text, '') || '|' || COALESCE(cycle::text, '') || '|' || COALESCE(cache_size::text, '')) AS fp
FROM pg_sequences
WHERE schemaname IN (%s)
ORDER BY schemaname, sequencename`, inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeType)) {
		steps = append(steps, QueryStep{
			ID:       "pg_fp_types",
			Purpose:  "fingerprints:types",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, 'types'::text AS obj_type, t.typname, ''::text AS obj_sig,
md5(t.typtype::text || '|' || COALESCE(enum_def.def, comp_def.def, '')) AS fp
FROM pg_type t
JOIN pg_namespace n ON n.oid = t.typnamespace
LEFT JOIN pg_class c ON c.oid = t.typrelid
LEFT JOIN (
  SELECT e.enumtypid, string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder) AS def
  FROM pg_enum e
  JOIN pg_type t2 ON t2.oid = e.enumtypid
  JOIN pg_namespace n2 ON n2.oid = t2.typnamespace
  WHERE n2.nspname IN (%s)
  GROUP BY e.enumtypid
) enum_def ON enum_def.enumtypid = t.oid
LEFT JOIN (
  SELECT a.attrelid, string_agg(a.attname || ' ' || pg_catalog.format_type(a.atttypid, a.atttypmod), ', ' ORDER BY a.attnum) AS def
  FROM pg_attribute a
  JOIN pg_class c2 ON c2.oid = a.attrelid
  JOIN pg_namespace n2 ON n2.oid = c2.relnamespace
  WHERE c2.relkind = 'c' AND a.attnum > 0 AND NOT a.attisdropped AND n2.nspname IN (%s)
  GROUP BY a.attrelid
) comp_def ON comp_def.attrelid = t.typrelid
WHERE t.typtype IN ('e', 'c') AND (t.typtype = 'e' OR c.relkind = 'c') AND n.nspname IN (%s)
ORDER BY n.nspname, t.typname`, inSchemas, inSchemas, inSchemas),
			MaxRows: 5000,
		})
	}

	return steps
}

const (
	// Selective catalog fetches chunk IN-lists into batches of 200 to keep SQL short & fast,
	// while avoiding full-catalog fallbacks for partial deltas up to 2000 objects.
	selectivePGBatchSize  = 200
	maxSelectivePGTargets = 2000
	pgRoutinesPageSize    = 500
)

func (p *PostgresPlanner) BuildCatalogPlan(cfg config.TeamConfig, database string, schemas []string, changedRefs []ddl.ObjectRef) []QueryStep {
	if len(changedRefs) > 0 && len(changedRefs) <= maxSelectivePGTargets {
		return p.buildSelectiveCatalogPlan(cfg, database, changedRefs)
	}
	if len(schemas) == 0 {
		return nil
	}
	inSchemas := sqlInList(schemas)
	return p.buildFilteredCatalogSteps(cfg, database, inSchemas, "", "", "", "", "", "", "", "")
}

func (p *PostgresPlanner) buildSelectiveCatalogPlan(cfg config.TeamConfig, database string, changedRefs []ddl.ObjectRef) []QueryStep {
	type pair struct{ schema, name, table string } // table is only set for triggers
	byType := map[ddl.ObjectType][]pair{}
	seen := map[string]bool{}
	for _, ref := range changedRefs {
		if ref.Schema == "" || ref.Name == "" {
			continue
		}
		pr := pair{schema: ref.Schema, name: ref.Name}
		if ref.Type == ddl.TypeTrigger {
			pr.table = ref.Signature
		}
		k := string(ref.Type) + "\x00" + pr.schema + "\x00" + pr.name + "\x00" + pr.table
		if seen[k] {
			continue
		}
		seen[k] = true
		byType[ref.Type] = append(byType[ref.Type], pr)
	}
	chunkPairs := func(pairs []pair) [][]pair {
		if len(pairs) == 0 {
			return nil
		}
		var out [][]pair
		for i := 0; i < len(pairs); i += selectivePGBatchSize {
			end := i + selectivePGBatchSize
			if end > len(pairs) {
				end = len(pairs)
			}
			out = append(out, pairs[i:end])
		}
		return out
	}
	tupleExpr := func(colSchema, colName string, pairs []pair) string {
		if len(pairs) == 0 {
			return ""
		}
		items := make([]string, len(pairs))
		for i, pr := range pairs {
			items[i] = "(" + sqlQuoteLiteral(pr.schema) + ", " + sqlQuoteLiteral(pr.name) + ")"
		}
		return fmt.Sprintf("(%s, %s) IN (%s)", colSchema, colName, strings.Join(items, ", "))
	}

	// The same trigger name is often used on many tables; fetch only the ones that changed.
	triggerExpr := func(pairs []pair) string {
		items := make([]string, len(pairs))
		for i, pr := range pairs {
			if pr.table == "" {
				return tupleExpr("n.nspname", "tg.tgname", pairs)
			}
			items[i] = "(" + sqlInList([]string{pr.schema, pr.name, pr.table}) + ")"
		}
		return "(n.nspname, tg.tgname, c.relname) IN (" + strings.Join(items, ", ") + ")"
	}

	var steps []QueryStep
	if cfg.AllowsObjectType(string(ddl.TypeTable)) {
		for _, batch := range chunkPairs(byType[ddl.TypeTable]) {
			where := tupleExpr("n.nspname", "c.relname", batch)
			steps = append(steps,
				QueryStep{
					ID:       "pg_columns",
					Purpose:  "columns",
					Database: database,
					SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod) AS data_type, a.attnotnull, COALESCE(pg_get_expr(ad.adbin, ad.adrelid), '') AS default_expr, a.attnum, COALESCE(d.description, '') AS col_comment
FROM pg_attribute a
JOIN pg_class c ON c.oid = a.attrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
LEFT JOIN pg_description d ON d.objoid = a.attrelid AND d.objsubid = a.attnum
WHERE c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped AND %s
ORDER BY n.nspname, c.relname, a.attnum`, where),
					MaxRows: 5000,
				},
				QueryStep{
					ID:       "pg_constraints",
					Purpose:  "constraints",
					Database: database,
					SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, con.conname, con.contype, pg_get_constraintdef(con.oid, true) AS condef
FROM pg_constraint con
JOIN pg_class c ON c.oid = con.conrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND %s
ORDER BY n.nspname, c.relname, CASE con.contype WHEN 'p' THEN 1 WHEN 'u' THEN 2 WHEN 'c' THEN 3 WHEN 'f' THEN 4 ELSE 5 END, con.conname`, where),
					MaxRows: 5000,
				},
				QueryStep{
					ID:       "pg_table_comments",
					Purpose:  "comments",
					Database: database,
					SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, COALESCE(d.description, '') AS tbl_comment
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_description d ON d.objoid = c.oid AND d.objsubid = 0
WHERE c.relkind IN ('r', 'p') AND %s
ORDER BY n.nspname, c.relname`, where),
					MaxRows: 5000,
				},
			)
		}
	}
	if cfg.AllowsObjectType(string(ddl.TypeView)) {
		for _, batch := range chunkPairs(byType[ddl.TypeView]) {
			steps = append(steps, QueryStep{
				ID:       "pg_views",
				Purpose:  "views",
				Database: database,
				SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, pg_get_viewdef(c.oid, true) AS def
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'v' AND %s
ORDER BY n.nspname, c.relname`, tupleExpr("n.nspname", "c.relname", batch)),
				MaxRows: 5000,
			})
		}
	}
	if cfg.AllowsObjectType(string(ddl.TypeMaterializedView)) {
		for _, batch := range chunkPairs(byType[ddl.TypeMaterializedView]) {
			steps = append(steps, QueryStep{
				ID:       "pg_matviews",
				Purpose:  "matviews",
				Database: database,
				SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, pg_get_viewdef(c.oid, true) AS def
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'm' AND %s
ORDER BY n.nspname, c.relname`, tupleExpr("n.nspname", "c.relname", batch)),
				MaxRows: 5000,
			})
		}
	}
	if cfg.AllowsObjectType(string(ddl.TypeIndex)) {
		implicitFilter := "AND con.oid IS NULL"
		if cfg.Objects.IncludeImplicit {
			implicitFilter = ""
		}
		for _, batch := range chunkPairs(byType[ddl.TypeIndex]) {
			steps = append(steps, QueryStep{
				ID:       "pg_indexes",
				Purpose:  "indexes",
				Database: database,
				SQL: fmt.Sprintf(`SELECT n.nspname, i.relname, pg_get_indexdef(i.oid) AS def
FROM pg_index ix
JOIN pg_class i ON i.oid = ix.indexrelid
JOIN pg_class t ON t.oid = ix.indrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
LEFT JOIN pg_constraint con ON con.conindid = i.oid
WHERE %s %s
ORDER BY n.nspname, i.relname`, tupleExpr("n.nspname", "i.relname", batch), implicitFilter),
				MaxRows: 5000,
			})
		}
	}
	if cfg.AllowsObjectType(string(ddl.TypeTrigger)) {
		for _, batch := range chunkPairs(byType[ddl.TypeTrigger]) {
			steps = append(steps, QueryStep{
				ID:       "pg_triggers",
				Purpose:  "triggers",
				Database: database,
				SQL: fmt.Sprintf(`SELECT n.nspname, tg.tgname, pg_get_triggerdef(tg.oid, true) AS def, c.relname AS tbl
FROM pg_trigger tg
JOIN pg_class c ON c.oid = tg.tgrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE NOT tg.tgisinternal AND %s
ORDER BY n.nspname, tg.tgname, c.relname`, triggerExpr(batch)),
				MaxRows: 5000,
			})
		}
	}
	var routinePairs []pair
	routinePairs = append(routinePairs, byType[ddl.TypeFunction]...)
	routinePairs = append(routinePairs, byType[ddl.TypeProcedure]...)
	if cfg.AllowsObjectType(string(ddl.TypeProcedure)) || cfg.AllowsObjectType(string(ddl.TypeFunction)) {
		for _, batch := range chunkPairs(routinePairs) {
			steps = append(steps, QueryStep{
				ID:       "pg_routines",
				Purpose:  "routines",
				Database: database,
				SQL: fmt.Sprintf(`SELECT s.nspname, s.proname, s.prokind, s.args, pg_get_functiondef(s.oid) AS def
FROM (
  SELECT p.oid, n.nspname, p.proname, p.prokind::text AS prokind, pg_get_function_identity_arguments(p.oid) AS args
  FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
  WHERE p.prokind IN ('f', 'p') AND %s
  ORDER BY n.nspname, p.proname, args, p.oid
) s
ORDER BY s.nspname, s.proname, s.args, s.oid`, tupleExpr("n.nspname", "p.proname", batch)),
				MaxRows: pgRoutinesPageSize,
			})
		}
	}
	if cfg.AllowsObjectType(string(ddl.TypeSequence)) {
		for _, batch := range chunkPairs(byType[ddl.TypeSequence]) {
			steps = append(steps, QueryStep{
				ID:       "pg_sequences",
				Purpose:  "sequences",
				Database: database,
				SQL: fmt.Sprintf(`SELECT schemaname, sequencename, data_type, start_value, min_value, max_value, increment_by, cycle, cache_size
FROM pg_sequences
WHERE %s
ORDER BY schemaname, sequencename`, tupleExpr("schemaname", "sequencename", batch)),
				MaxRows: 5000,
			})
		}
	}
	if cfg.AllowsObjectType(string(ddl.TypeType)) {
		for _, batch := range chunkPairs(byType[ddl.TypeType]) {
			schemaSet := map[string]bool{}
			var schemaList []string
			for _, pr := range batch {
				if !schemaSet[pr.schema] {
					schemaSet[pr.schema] = true
					schemaList = append(schemaList, pr.schema)
				}
			}
			inTypeSchemas := sqlInList(schemaList)
			steps = append(steps, QueryStep{
				ID:       "pg_types",
				Purpose:  "types",
				Database: database,
				SQL: fmt.Sprintf(`SELECT n.nspname, t.typname, t.typtype::text,
COALESCE(enum_def.def, comp_def.def, '') AS def
FROM pg_type t
JOIN pg_namespace n ON n.oid = t.typnamespace
LEFT JOIN pg_class c ON c.oid = t.typrelid
LEFT JOIN (
  SELECT e.enumtypid, string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder) AS def
  FROM pg_enum e
  JOIN pg_type t2 ON t2.oid = e.enumtypid
  JOIN pg_namespace n2 ON n2.oid = t2.typnamespace
  WHERE n2.nspname IN (%s)
  GROUP BY e.enumtypid
) enum_def ON enum_def.enumtypid = t.oid
LEFT JOIN (
  SELECT a.attrelid, string_agg(a.attname || ' ' || pg_catalog.format_type(a.atttypid, a.atttypmod), ', ' ORDER BY a.attnum) AS def
  FROM pg_attribute a
  JOIN pg_class c2 ON c2.oid = a.attrelid
  JOIN pg_namespace n2 ON n2.oid = c2.relnamespace
  WHERE c2.relkind = 'c' AND a.attnum > 0 AND NOT a.attisdropped AND n2.nspname IN (%s)
  GROUP BY a.attrelid
) comp_def ON comp_def.attrelid = t.typrelid
WHERE t.typtype IN ('e', 'c') AND (t.typtype = 'e' OR c.relkind = 'c') AND %s
ORDER BY n.nspname, t.typname`, inTypeSchemas, inTypeSchemas, tupleExpr("n.nspname", "t.typname", batch)),
				MaxRows: 5000,
			})
		}
	}
	return steps
}

func (p *PostgresPlanner) buildFilteredCatalogSteps(cfg config.TeamConfig, database, inSchemas, _, _, _, _, _, _, _, _ string) []QueryStep {
	var steps []QueryStep

	if cfg.AllowsObjectType(string(ddl.TypeTable)) {
		steps = append(steps,
			QueryStep{
				ID:       "pg_columns",
				Purpose:  "columns",
				Database: database,
				SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod) AS data_type, a.attnotnull, COALESCE(pg_get_expr(ad.adbin, ad.adrelid), '') AS default_expr, a.attnum, COALESCE(d.description, '') AS col_comment
FROM pg_attribute a
JOIN pg_class c ON c.oid = a.attrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
LEFT JOIN pg_description d ON d.objoid = a.attrelid AND d.objsubid = a.attnum
WHERE c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped AND n.nspname IN (%s)
ORDER BY n.nspname, c.relname, a.attnum`, inSchemas),
				MaxRows: 5000,
			},
			QueryStep{
				ID:       "pg_constraints",
				Purpose:  "constraints",
				Database: database,
				SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, con.conname, con.contype, pg_get_constraintdef(con.oid, true) AS condef
FROM pg_constraint con
JOIN pg_class c ON c.oid = con.conrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND n.nspname IN (%s)
ORDER BY n.nspname, c.relname, CASE con.contype WHEN 'p' THEN 1 WHEN 'u' THEN 2 WHEN 'c' THEN 3 WHEN 'f' THEN 4 ELSE 5 END, con.conname`, inSchemas),
				MaxRows: 5000,
			},
			QueryStep{
				ID:       "pg_table_comments",
				Purpose:  "comments",
				Database: database,
				SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, COALESCE(d.description, '') AS tbl_comment
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_description d ON d.objoid = c.oid AND d.objsubid = 0
WHERE c.relkind IN ('r', 'p') AND n.nspname IN (%s)
ORDER BY n.nspname, c.relname`, inSchemas),
				MaxRows: 5000,
			},
		)
	}

	if cfg.AllowsObjectType(string(ddl.TypeView)) {
		steps = append(steps, QueryStep{
			ID:       "pg_views",
			Purpose:  "views",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, pg_get_viewdef(c.oid, true) AS def
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'v' AND n.nspname IN (%s)
ORDER BY n.nspname, c.relname`, inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeMaterializedView)) {
		steps = append(steps, QueryStep{
			ID:       "pg_matviews",
			Purpose:  "matviews",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, pg_get_viewdef(c.oid, true) AS def
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'm' AND n.nspname IN (%s)
ORDER BY n.nspname, c.relname`, inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeIndex)) {
		implicitFilter := "AND con.oid IS NULL"
		if cfg.Objects.IncludeImplicit {
			implicitFilter = ""
		}
		steps = append(steps, QueryStep{
			ID:       "pg_indexes",
			Purpose:  "indexes",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, i.relname, pg_get_indexdef(i.oid) AS def
FROM pg_index ix
JOIN pg_class i ON i.oid = ix.indexrelid
JOIN pg_class t ON t.oid = ix.indrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
LEFT JOIN pg_constraint con ON con.conindid = i.oid
WHERE n.nspname IN (%s) %s
ORDER BY n.nspname, i.relname`, inSchemas, implicitFilter),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeTrigger)) {
		steps = append(steps, QueryStep{
			ID:       "pg_triggers",
			Purpose:  "triggers",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, tg.tgname, pg_get_triggerdef(tg.oid, true) AS def, c.relname AS tbl
FROM pg_trigger tg
JOIN pg_class c ON c.oid = tg.tgrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE NOT tg.tgisinternal AND n.nspname IN (%s)
ORDER BY n.nspname, tg.tgname, c.relname`, inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeProcedure)) || cfg.AllowsObjectType(string(ddl.TypeFunction)) {
		steps = append(steps, QueryStep{
			ID:       "pg_routines",
			Purpose:  "routines",
			Database: database,
			SQL: fmt.Sprintf(`SELECT s.nspname, s.proname, s.prokind, s.args, pg_get_functiondef(s.oid) AS def
FROM (
  SELECT p.oid, n.nspname, p.proname, p.prokind::text AS prokind, pg_get_function_identity_arguments(p.oid) AS args
  FROM pg_proc p
  JOIN pg_namespace n ON n.oid = p.pronamespace
  WHERE p.prokind IN ('f', 'p') AND n.nspname IN (%s)
  ORDER BY n.nspname, p.proname, args, p.oid
) s
ORDER BY s.nspname, s.proname, s.args, s.oid`, inSchemas),
			MaxRows: pgRoutinesPageSize,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeSequence)) {
		steps = append(steps, QueryStep{
			ID:       "pg_sequences",
			Purpose:  "sequences",
			Database: database,
			SQL: fmt.Sprintf(`SELECT schemaname, sequencename, data_type, start_value, min_value, max_value, increment_by, cycle, cache_size
FROM pg_sequences
WHERE schemaname IN (%s)
ORDER BY schemaname, sequencename`, inSchemas),
			MaxRows: 5000,
		})
	}

	if cfg.AllowsObjectType(string(ddl.TypeType)) {
		// Scope enum/composite aggregations to target schemas and relkind='c' (avoids full scan of all table columns in pg_attribute).
		steps = append(steps, QueryStep{
			ID:       "pg_types",
			Purpose:  "types",
			Database: database,
			SQL: fmt.Sprintf(`SELECT n.nspname, t.typname, t.typtype::text,
COALESCE(enum_def.def, comp_def.def, '') AS def
FROM pg_type t
JOIN pg_namespace n ON n.oid = t.typnamespace
LEFT JOIN pg_class c ON c.oid = t.typrelid
LEFT JOIN (
  SELECT e.enumtypid, string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder) AS def
  FROM pg_enum e
  JOIN pg_type t2 ON t2.oid = e.enumtypid
  JOIN pg_namespace n2 ON n2.oid = t2.typnamespace
  WHERE n2.nspname IN (%s)
  GROUP BY e.enumtypid
) enum_def ON enum_def.enumtypid = t.oid
LEFT JOIN (
  SELECT a.attrelid, string_agg(a.attname || ' ' || pg_catalog.format_type(a.atttypid, a.atttypmod), ', ' ORDER BY a.attnum) AS def
  FROM pg_attribute a
  JOIN pg_class c2 ON c2.oid = a.attrelid
  JOIN pg_namespace n2 ON n2.oid = c2.relnamespace
  WHERE c2.relkind = 'c' AND a.attnum > 0 AND NOT a.attisdropped AND n2.nspname IN (%s)
  GROUP BY a.attrelid
) comp_def ON comp_def.attrelid = t.typrelid
WHERE t.typtype IN ('e', 'c') AND (t.typtype = 'e' OR c.relkind = 'c') AND n.nspname IN (%s)
ORDER BY n.nspname, t.typname`, inSchemas, inSchemas, inSchemas),
			MaxRows: 5000,
		})
	}

	return steps
}

func (p *PostgresPlanner) BuildTargetedPlan(cfg config.TeamConfig, database string, parsed ddl.ParsedDDL) []QueryStep {
	if parsed.Schema == "" || parsed.Name == "" || parsed.Action == "DROP" {
		return nil
	}
	sc := sqlQuoteLiteral(parsed.Schema)
	nm := sqlQuoteLiteral(parsed.Name)
	switch parsed.Type {
	case ddl.TypeTable:
		return []QueryStep{
			{
				ID:       "pg_columns",
				Purpose:  "columns",
				Database: database,
				Schema:   parsed.Schema,
				SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod) AS data_type, a.attnotnull, COALESCE(pg_get_expr(ad.adbin, ad.adrelid), '') AS default_expr, a.attnum, COALESCE(d.description, '') AS col_comment
FROM pg_attribute a
JOIN pg_class c ON c.oid = a.attrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
LEFT JOIN pg_description d ON d.objoid = a.attrelid AND d.objsubid = a.attnum
WHERE c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped AND n.nspname = %s AND c.relname = %s
ORDER BY n.nspname, c.relname, a.attnum`, sc, nm),
				MaxRows: 2000,
			},
			{
				ID:       "pg_constraints",
				Purpose:  "constraints",
				Database: database,
				Schema:   parsed.Schema,
				SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, con.conname, con.contype, pg_get_constraintdef(con.oid, true) AS condef
FROM pg_constraint con
JOIN pg_class c ON c.oid = con.conrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND n.nspname = %s AND c.relname = %s
ORDER BY n.nspname, c.relname, CASE con.contype WHEN 'p' THEN 1 WHEN 'u' THEN 2 WHEN 'c' THEN 3 WHEN 'f' THEN 4 ELSE 5 END, con.conname`, sc, nm),
				MaxRows: 500,
			},
			{
				ID:       "pg_table_comments",
				Purpose:  "comments",
				Database: database,
				Schema:   parsed.Schema,
				SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, COALESCE(d.description, '') AS tbl_comment
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_description d ON d.objoid = c.oid AND d.objsubid = 0
WHERE c.relkind IN ('r', 'p') AND n.nspname = %s AND c.relname = %s`, sc, nm),
				MaxRows: 10,
			},
		}
	case ddl.TypeIndex:
		implicitFilter := "AND con.oid IS NULL"
		if cfg.Objects.IncludeImplicit {
			implicitFilter = ""
		}
		return []QueryStep{{
			ID:       "pg_indexes",
			Purpose:  "indexes",
			Database: database,
			Schema:   parsed.Schema,
			SQL: fmt.Sprintf(`SELECT n.nspname, i.relname, pg_get_indexdef(i.oid) AS def
FROM pg_index ix
JOIN pg_class i ON i.oid = ix.indexrelid
JOIN pg_class t ON t.oid = ix.indrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
LEFT JOIN pg_constraint con ON con.conindid = i.oid
WHERE n.nspname = %s AND i.relname = %s %s`, sc, nm, implicitFilter),
			MaxRows: 10,
		}}
	case ddl.TypeSequence:
		return []QueryStep{{
			ID:       "pg_sequences",
			Purpose:  "sequences",
			Database: database,
			Schema:   parsed.Schema,
			SQL: fmt.Sprintf(`SELECT schemaname, sequencename, data_type, start_value, min_value, max_value, increment_by, cycle, cache_size
FROM pg_sequences
WHERE schemaname = %s AND sequencename = %s`, sc, nm),
			MaxRows: 10,
		}}
	case ddl.TypeType:
		return []QueryStep{{
			ID:       "pg_types",
			Purpose:  "types",
			Database: database,
			Schema:   parsed.Schema,
			SQL: fmt.Sprintf(`SELECT n.nspname, t.typname, t.typtype::text,
COALESCE(enum_def.def, comp_def.def, '') AS def
FROM pg_type t
JOIN pg_namespace n ON n.oid = t.typnamespace
LEFT JOIN pg_class c ON c.oid = t.typrelid
LEFT JOIN (
  SELECT e.enumtypid, string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder) AS def
  FROM pg_enum e
  JOIN pg_type t2 ON t2.oid = e.enumtypid
  JOIN pg_namespace n2 ON n2.oid = t2.typnamespace
  WHERE n2.nspname = %s AND t2.typname = %s
  GROUP BY e.enumtypid
) enum_def ON enum_def.enumtypid = t.oid
LEFT JOIN (
  SELECT a.attrelid, string_agg(a.attname || ' ' || pg_catalog.format_type(a.atttypid, a.atttypmod), ', ' ORDER BY a.attnum) AS def
  FROM pg_attribute a
  JOIN pg_class c2 ON c2.oid = a.attrelid
  JOIN pg_namespace n2 ON n2.oid = c2.relnamespace
  WHERE c2.relkind = 'c' AND a.attnum > 0 AND NOT a.attisdropped AND n2.nspname = %s
  GROUP BY a.attrelid
) comp_def ON comp_def.attrelid = t.typrelid
WHERE t.typtype IN ('e', 'c') AND (t.typtype = 'e' OR c.relkind = 'c') AND n.nspname = %s AND t.typname = %s`, sc, nm, sc, sc, nm),
			MaxRows: 10,
		}}
	case ddl.TypeFunction, ddl.TypeProcedure:
		return []QueryStep{{
			ID:       "pg_routines",
			Purpose:  "routines",
			Database: database,
			Schema:   parsed.Schema,
			SQL: fmt.Sprintf(`SELECT n.nspname, p.proname, p.prokind::text, pg_get_function_identity_arguments(p.oid) AS args, pg_get_functiondef(p.oid) AS def
FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE p.prokind IN ('f', 'p') AND n.nspname = %s AND p.proname = %s`, sc, nm),
			MaxRows: 100,
		}}
	case ddl.TypeView:
		return []QueryStep{{
			ID:       "pg_views",
			Purpose:  "views",
			Database: database,
			Schema:   parsed.Schema,
			SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, pg_get_viewdef(c.oid, true) AS def
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'v' AND n.nspname = %s AND c.relname = %s`, sc, nm),
			MaxRows: 10,
		}}
	case ddl.TypeMaterializedView:
		return []QueryStep{{
			ID:       "pg_matviews",
			Purpose:  "matviews",
			Database: database,
			Schema:   parsed.Schema,
			SQL: fmt.Sprintf(`SELECT n.nspname, c.relname, pg_get_viewdef(c.oid, true) AS def
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'm' AND n.nspname = %s AND c.relname = %s`, sc, nm),
			MaxRows: 10,
		}}
	case ddl.TypeTrigger:
		onTable := ""
		if parsed.Table != "" {
			onTable = " AND c.relname = " + sqlQuoteLiteral(parsed.Table)
		}
		return []QueryStep{{
			ID:       "pg_triggers",
			Purpose:  "triggers",
			Database: database,
			Schema:   parsed.Schema,
			SQL: fmt.Sprintf(`SELECT n.nspname, tg.tgname, pg_get_triggerdef(tg.oid, true) AS def, c.relname AS tbl
FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE NOT tg.tgisinternal AND n.nspname = %s AND tg.tgname = %s%s
ORDER BY c.relname`, sc, nm, onTable),
			MaxRows: 1000,
		}}
	default:
		return p.BuildCatalogPlan(cfg, database, []string{parsed.Schema}, nil)
	}
}

// BuildVerifyExistsQuery builds a fast single-object existence query to confirm a DROP safely.
func (p *PostgresPlanner) BuildVerifyExistsQuery(database string, ref ddl.ObjectRef) *QueryStep {
	if ref.Schema == "" || ref.Name == "" {
		return nil
	}
	sc := sqlQuoteLiteral(ref.Schema)
	nm := sqlQuoteLiteral(ref.Name)
	var sql string
	switch ref.Type {
	case ddl.TypeTable:
		sql = fmt.Sprintf(`SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p') AND n.nspname = %s AND c.relname = %s LIMIT 1`, sc, nm)
	case ddl.TypeView:
		sql = fmt.Sprintf(`SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'v' AND n.nspname = %s AND c.relname = %s LIMIT 1`, sc, nm)
	case ddl.TypeMaterializedView:
		sql = fmt.Sprintf(`SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'm' AND n.nspname = %s AND c.relname = %s LIMIT 1`, sc, nm)
	case ddl.TypeIndex:
		sql = fmt.Sprintf(`SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'i' AND n.nspname = %s AND c.relname = %s LIMIT 1`, sc, nm)
	case ddl.TypeSequence:
		sql = fmt.Sprintf(`SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'S' AND n.nspname = %s AND c.relname = %s LIMIT 1`, sc, nm)
	case ddl.TypeTrigger:
		onTable := ""
		if ref.Signature != "" {
			onTable = " AND c.relname = " + sqlQuoteLiteral(ref.Signature)
		}
		sql = fmt.Sprintf(`SELECT 1 FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE NOT tg.tgisinternal AND n.nspname = %s AND tg.tgname = %s%s LIMIT 1`, sc, nm, onTable)
	case ddl.TypeFunction, ddl.TypeProcedure:
		kind := "f"
		if ref.Type == ddl.TypeProcedure {
			kind = "p"
		}
		sql = fmt.Sprintf(`SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE p.prokind = '%s' AND n.nspname = %s AND p.proname = %s LIMIT 1`, kind, sc, nm)
	case ddl.TypeType:
		sql = fmt.Sprintf(`SELECT 1 FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE t.typtype IN ('e', 'c') AND n.nspname = %s AND t.typname = %s LIMIT 1`, sc, nm)
	default:
		return nil
	}
	return &QueryStep{
		ID:       "pg_verify_exists",
		Purpose:  "verify_exists",
		Database: database,
		Schema:   ref.Schema,
		SQL:      sql,
		MaxRows:  1,
	}
}

func (p *PostgresPlanner) ParseFingerprints(database string, result QueryResult) ([]ddl.ObjectFingerprint, error) {
	if result.Error != "" {
		return nil, fmt.Errorf("fingerprint query failed: %s", result.Error)
	}
	out := make([]ddl.ObjectFingerprint, 0, len(result.Rows))
	for _, row := range result.Rows {
		schema := cellString(row, 0)
		objType := normalizePGObjectType(cellString(row, 1))
		name := cellString(row, 2)
		sig := strings.TrimSpace(cellString(row, 3))
		fp := strings.TrimSpace(cellString(row, 4))
		if schema == "" || name == "" || objType == "" {
			continue
		}
		out = append(out, ddl.ObjectFingerprint{
			Ref: ddl.ObjectRef{
				Database:  database,
				Schema:    schema,
				Type:      objType,
				Name:      name,
				Signature: sig,
			},
			Fingerprint: fp,
		})
	}
	return out, nil
}

func normalizePGObjectType(raw string) ddl.ObjectType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "table", "tables":
		return ddl.TypeTable
	case "view", "views":
		return ddl.TypeView
	case "materialized_view", "materialized_views":
		return ddl.TypeMaterializedView
	case "index", "indexes":
		return ddl.TypeIndex
	case "trigger", "triggers":
		return ddl.TypeTrigger
	case "procedure", "procedures":
		return ddl.TypeProcedure
	case "function", "functions":
		return ddl.TypeFunction
	case "sequence", "sequences":
		return ddl.TypeSequence
	case "type", "types":
		return ddl.TypeType
	default:
		return ""
	}
}

func (p *PostgresPlanner) ParseObjects(cfg config.TeamConfig, database string, results []QueryResult) ([]ddl.SchemaObject, bool, error) {
	complete := true
	type tblKey struct{ schema, name string }
	type colInfo struct {
		name, dataType, defaultExpr, comment string
		notNull                              bool
	}
	tableCols := map[tblKey][]colInfo{}
	tableCons := map[tblKey][]string{}
	tableComments := map[tblKey]string{}

	var objects []ddl.SchemaObject

	for _, res := range results {
		if res.Error != "" {
			return nil, false, fmt.Errorf("step %s failed: %s", res.StepID, res.Error)
		}
		if res.Truncated {
			complete = false
		}
		switch res.StepID {
		case "pg_columns":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				if !cfg.AllowsObjectName(name) {
					continue
				}
				k := tblKey{schema, name}
				tableCols[k] = append(tableCols[k], colInfo{
					name:        cellString(row, 2),
					dataType:    cellString(row, 3),
					notNull:     cellBool(row, 4),
					defaultExpr: cellString(row, 5),
					comment:     cellString(row, 7),
				})
			}
		case "pg_constraints":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				if !cfg.AllowsObjectName(name) {
					continue
				}
				conName := cellString(row, 2)
				conDef := cellString(row, 4)
				k := tblKey{schema, name}
				tableCons[k] = append(tableCons[k], fmt.Sprintf("CONSTRAINT %s %s", pgQuoteIdent(conName), conDef))
			}
		case "pg_table_comments":
			for _, row := range res.Rows {
				k := tblKey{cellString(row, 0), cellString(row, 1)}
				tableComments[k] = cellString(row, 2)
			}
		case "pg_views":
			for _, row := range res.Rows {
				schema, name, def := cellString(row, 0), cellString(row, 1), strings.TrimSpace(cellString(row, 2))
				if !cfg.AllowsObjectName(name) {
					continue
				}
				if !strings.HasSuffix(def, ";") {
					def += ";"
				}
				raw := fmt.Sprintf("CREATE OR REPLACE VIEW %s.%s AS\n%s\n", pgQuoteIdent(schema), pgQuoteIdent(name), def)
				objects = append(objects, buildSchemaObject(database, schema, ddl.TypeView, name, "", raw, ""))
			}
		case "pg_matviews":
			for _, row := range res.Rows {
				schema, name, def := cellString(row, 0), cellString(row, 1), strings.TrimSpace(cellString(row, 2))
				if !cfg.AllowsObjectName(name) {
					continue
				}
				if !strings.HasSuffix(def, ";") {
					def += ";"
				}
				raw := fmt.Sprintf("CREATE MATERIALIZED VIEW %s.%s AS\n%s\n", pgQuoteIdent(schema), pgQuoteIdent(name), def)
				objects = append(objects, buildSchemaObject(database, schema, ddl.TypeMaterializedView, name, "", raw, ""))
			}
		case "pg_indexes":
			for _, row := range res.Rows {
				schema, name, def := cellString(row, 0), cellString(row, 1), strings.TrimSpace(cellString(row, 2))
				if !cfg.AllowsObjectName(name) {
					continue
				}
				if !strings.HasSuffix(def, ";") {
					def += ";"
				}
				objects = append(objects, buildSchemaObject(database, schema, ddl.TypeIndex, name, "", def+"\n", ""))
			}
		case "pg_triggers":
			for _, row := range res.Rows {
				schema, name, def := cellString(row, 0), cellString(row, 1), strings.TrimSpace(cellString(row, 2))
				if !cfg.AllowsObjectName(name) {
					continue
				}
				if !strings.HasSuffix(def, ";") {
					def += ";"
				}
				objects = append(objects, buildSchemaObject(database, schema, ddl.TypeTrigger, name, strings.TrimSpace(cellString(row, 3)), def+"\n", ""))
			}
		case "pg_routines":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				kind := strings.ToLower(strings.TrimSpace(cellString(row, 2)))
				args := strings.TrimSpace(cellString(row, 3))
				def := strings.TrimSpace(cellString(row, 4))
				if !cfg.AllowsObjectName(name) {
					continue
				}
				objType := ddl.TypeFunction
				if kind == "p" {
					objType = ddl.TypeProcedure
				}
				if !cfg.AllowsObjectType(string(objType)) {
					continue
				}
				if !strings.HasSuffix(def, ";") {
					def += ";"
				}
				objects = append(objects, buildSchemaObject(database, schema, objType, name, args, def+"\n", ""))
			}
		case "pg_sequences":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				if !cfg.AllowsObjectName(name) {
					continue
				}
				dataType := cellString(row, 2)
				startVal := cellString(row, 3)
				minVal := cellString(row, 4)
				maxVal := cellString(row, 5)
				incBy := cellString(row, 6)
				cycle := cellBool(row, 7)
				cache := cellString(row, 8)
				cycleSQL := "NO CYCLE"
				if cycle {
					cycleSQL = "CYCLE"
				}
				raw := fmt.Sprintf("CREATE SEQUENCE %s.%s\n    AS %s\n    INCREMENT BY %s\n    MINVALUE %s\n    MAXVALUE %s\n    START WITH %s\n    CACHE %s\n    %s;\n",
					pgQuoteIdent(schema), pgQuoteIdent(name), dataType, incBy, minVal, maxVal, startVal, cache, cycleSQL)
				objects = append(objects, buildSchemaObject(database, schema, ddl.TypeSequence, name, "", raw, ""))
			}
		case "pg_types":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				typKind := strings.ToLower(cellString(row, 2))
				def := strings.TrimSpace(cellString(row, 3))
				if !cfg.AllowsObjectName(name) {
					continue
				}
				var raw string
				if typKind == "e" {
					raw = fmt.Sprintf("CREATE TYPE %s.%s AS ENUM (%s);\n", pgQuoteIdent(schema), pgQuoteIdent(name), def)
				} else {
					raw = fmt.Sprintf("CREATE TYPE %s.%s AS (%s);\n", pgQuoteIdent(schema), pgQuoteIdent(name), def)
				}
				objects = append(objects, buildSchemaObject(database, schema, ddl.TypeType, name, "", raw, ""))
			}
		}
	}

	// Assemble reconstructed CREATE TABLE DDL deterministically.
	keys := make([]tblKey, 0, len(tableCols))
	for k := range tableCols {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].schema != keys[j].schema {
			return keys[i].schema < keys[j].schema
		}
		return keys[i].name < keys[j].name
	})

	for _, k := range keys {
		cols := tableCols[k]
		cons := tableCons[k]
		var b strings.Builder
		b.WriteString(fmt.Sprintf("CREATE TABLE %s.%s (\n", pgQuoteIdent(k.schema), pgQuoteIdent(k.name)))
		lines := make([]string, 0, len(cols)+len(cons))
		var colComments []string
		for _, c := range cols {
			line := "    " + pgQuoteIdent(c.name) + " " + c.dataType
			if c.defaultExpr != "" {
				line += " DEFAULT " + c.defaultExpr
			}
			if c.notNull {
				line += " NOT NULL"
			}
			lines = append(lines, line)
			if c.comment != "" {
				colComments = append(colComments, fmt.Sprintf("COMMENT ON COLUMN %s.%s.%s IS %s;\n",
					pgQuoteIdent(k.schema), pgQuoteIdent(k.name), pgQuoteIdent(c.name), sqlQuoteLiteral(c.comment)))
			}
		}
		for _, con := range cons {
			lines = append(lines, "    "+con)
		}
		b.WriteString(strings.Join(lines, ",\n"))
		b.WriteString("\n);\n")
		if tc := tableComments[k]; tc != "" {
			b.WriteString(fmt.Sprintf("\nCOMMENT ON TABLE %s.%s IS %s;\n",
				pgQuoteIdent(k.schema), pgQuoteIdent(k.name), sqlQuoteLiteral(tc)))
		}
		for _, cc := range colComments {
			b.WriteString(cc)
		}
		objects = append(objects, buildSchemaObject(database, k.schema, ddl.TypeTable, k.name, "", b.String(), ""))
	}

	return objects, complete, nil
}

func pgQuoteIdent(ident string) string { return ddl.QuotePGIdent(ident) }

func buildSchemaObject(database, schema string, objType ddl.ObjectType, name, sig, rawDDL, fingerprint string) ddl.SchemaObject {
	return ddl.SchemaObject{
		Ref: ddl.ObjectRef{
			Database:  database,
			Schema:    schema,
			Type:      objType,
			Name:      name,
			Signature: sig,
		},
		DDL:         rawDDL,
		Fingerprint: fingerprint,
	}
}
