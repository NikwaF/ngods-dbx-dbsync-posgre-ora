package sync

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
)

// OraclePlanner builds incremental & bulk read-only Oracle queries (11g–23c compatible):
// 1. Fast ALL_OBJECTS fingerprint query using LAST_DDL_TIME + TIMESTAMP.
// 2. Bulk ALL_SOURCE for procedures/functions/packages/triggers/types (avoids N+1 DBMS_METADATA calls!).
// 3. Direct ALL_* dictionary queries for tables/views/matviews/indexes/sequences (avoids ORA-31603 / SELECT_CATALOG_ROLE issues).
type OraclePlanner struct{}

func (o *OraclePlanner) Dialect() string { return config.DialectOracle }

func (o *OraclePlanner) ListDatabasesQuery() *QueryStep { return nil }

func (o *OraclePlanner) ListSchemasQuery(database string) QueryStep {
	// Omit ORACLE_MAINTAINED (introduced in 12c) so discovery works on Oracle 11g as well;
	// system schemas are filtered via DefaultExcludedSchemas["oracle"].
	return QueryStep{
		ID:       "ora_schemas",
		Purpose:  "schemas",
		Database: database,
		SQL:      `SELECT USERNAME FROM ALL_USERS ORDER BY USERNAME`,
		MaxRows:  1000,
	}
}

const (
	// Selective Oracle catalog batching limits:
	// - ALL_SOURCE is ALWAYS batched by (OWNER, TYPE, NAME IN (...)) when changedRefs are known
	//   so schemas with millions of PL/SQL source lines never hit MAX_PAGES=200 or O(N^2) ROWNUM scans.
	// - Metadata types fall back to a per-type full-schema query only when that specific type
	//   exceeds its threshold (e.g. initial sync), never forcing unrelated types to re-fetch.
	oraSourceBatchSize       = 60
	oraPackageBodyBatchSize  = 15
	oraMetadataBatchSize     = 150
	oraTableFullThreshold    = 1000
	oraMetadataFullThreshold = 500
)

func (o *OraclePlanner) BuildFingerprintQuery(cfg config.TeamConfig, database string, schemas []string) *QueryStep {
	if len(schemas) == 0 {
		return nil
	}
	oraTypes := oracleEnabledTypes(cfg)
	if len(oraTypes) == 0 {
		return nil
	}
	inSchemas := sqlInList(schemas)
	implicitIdx := ""
	if !cfg.Objects.IncludeImplicit {
		implicitIdx = `AND NOT (o.OBJECT_TYPE = 'INDEX' AND o.OBJECT_NAME LIKE 'SYS_C%%')`
	}
	return &QueryStep{
		ID:       "ora_fingerprints",
		Purpose:  "fingerprints",
		Database: database,
		SQL: fmt.Sprintf(`SELECT o.OWNER, o.OBJECT_TYPE, o.OBJECT_NAME,
       TO_CHAR(o.LAST_DDL_TIME, 'YYYY-MM-DD"T"HH24:MI:SS'),
       o.TIMESTAMP,
       o.STATUS,
       CASE WHEN o.OBJECT_TYPE = 'TYPE' THEN
         (SELECT TO_CHAR(tb.LAST_DDL_TIME, 'YYYY-MM-DD"T"HH24:MI:SS') || '|' || tb.TIMESTAMP || '|' || tb.STATUS
          FROM ALL_OBJECTS tb
          WHERE tb.OWNER = o.OWNER AND tb.OBJECT_TYPE = 'TYPE BODY' AND tb.OBJECT_NAME = o.OBJECT_NAME AND ROWNUM = 1)
       ELSE NULL END AS BODY_FP
FROM ALL_OBJECTS o
WHERE o.OWNER IN (%s)
  AND o.OBJECT_TYPE IN (%s)
  AND o.OBJECT_NAME NOT LIKE 'BIN$%%'
  AND o.OBJECT_NAME NOT LIKE 'SYS_IL%%'
  AND o.OBJECT_NAME NOT LIKE 'SYS_LOB%%'
  %s
  AND NOT (o.OBJECT_TYPE = 'TABLE' AND EXISTS (SELECT 1 FROM ALL_MVIEWS mv WHERE mv.OWNER = o.OWNER AND mv.MVIEW_NAME = o.OBJECT_NAME))
ORDER BY o.OWNER, o.OBJECT_TYPE, o.OBJECT_NAME`, inSchemas, sqlInList(oraTypes), implicitIdx),
		MaxRows: 5000,
	}
}

func (o *OraclePlanner) ParseFingerprints(database string, result QueryResult) ([]ddl.ObjectFingerprint, error) {
	if result.Error != "" {
		return nil, fmt.Errorf("oracle fingerprints failed: %s", result.Error)
	}
	out := make([]ddl.ObjectFingerprint, 0, len(result.Rows))
	for _, row := range result.Rows {
		schema := cellString(row, 0)
		oraType := strings.ToUpper(cellString(row, 1))
		name := cellString(row, 2)
		lastDDL := cellString(row, 3)
		ts := cellString(row, 4)
		status := cellString(row, 5)
		bodyFP := cellString(row, 6)
		objType := mapOracleType(oraType)
		if objType == "" {
			continue
		}
		fp := lastDDL + "|" + ts + "|" + status
		if bodyFP != "" {
			fp += "||" + bodyFP
		}
		out = append(out, ddl.ObjectFingerprint{
			Ref: ddl.ObjectRef{
				Database: database,
				Schema:   schema,
				Type:     objType,
				Name:     name,
			},
			Fingerprint: ddl.OracleFingerprint(objType, fp),
		})
	}
	return out, nil
}

func groupOracleRefsByOwner(refs []ddl.ObjectRef) (owners []string, byOwner map[string][]string) {
	byOwnerSet := map[string]map[string]struct{}{}
	for _, ref := range refs {
		if ref.Schema == "" || ref.Name == "" {
			continue
		}
		set := byOwnerSet[ref.Schema]
		if set == nil {
			set = map[string]struct{}{}
			byOwnerSet[ref.Schema] = set
		}
		set[ref.Name] = struct{}{}
	}
	owners = make([]string, 0, len(byOwnerSet))
	for owner := range byOwnerSet {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	byOwner = make(map[string][]string, len(owners))
	for _, owner := range owners {
		names := make([]string, 0, len(byOwnerSet[owner]))
		for n := range byOwnerSet[owner] {
			names = append(names, n)
		}
		sort.Strings(names)
		byOwner[owner] = names
	}
	return owners, byOwner
}

func (o *OraclePlanner) BuildCatalogPlan(cfg config.TeamConfig, database string, schemas []string, changedRefs []ddl.ObjectRef) []QueryStep {
	if len(schemas) == 0 {
		return nil
	}
	var steps []QueryStep
	selective := len(changedRefs) > 0

	// Group source-based objects for ALL_SOURCE extraction (preserves original indentation).
	// Always exclude recycle-bin BIN$% objects so ALL_SOURCE matches ALL_OBJECTS fingerprints.
	if selective {
		// Group changed source refs by canonical ObjectType, then by OWNER, and emit indexed
		// NAME IN (...) batches (15 for PACKAGE BODY, 60 for other source types).
		// Types fetch both 'TYPE' and 'TYPE BODY' in the same batch so they assemble cleanly into one file.
		sourceOrder := []ddl.ObjectType{
			ddl.TypeFunction,
			ddl.TypePackage,
			ddl.TypePackageBody,
			ddl.TypeProcedure,
			ddl.TypeTrigger,
			ddl.TypeType,
		}
		refsByType := map[ddl.ObjectType][]ddl.ObjectRef{}
		for _, ref := range changedRefs {
			if !cfg.AllowsObjectType(string(ref.Type)) {
				continue
			}
			if mapToOracleSourceType(ref.Type) == "" {
				continue
			}
			refsByType[ref.Type] = append(refsByType[ref.Type], ref)
		}
		for _, objType := range sourceOrder {
			refs := refsByType[objType]
			if len(refs) == 0 {
				continue
			}
			typeClause := fmt.Sprintf("TYPE = %s", sqlQuoteLiteral(mapToOracleSourceType(objType)))
			if objType == ddl.TypeType {
				typeClause = "TYPE IN ('TYPE', 'TYPE BODY')"
			}
			batchSize := oraSourceBatchSize
			if objType == ddl.TypePackageBody {
				batchSize = oraPackageBodyBatchSize
			}
			owners, byOwner := groupOracleRefsByOwner(refs)
			for _, owner := range owners {
				names := byOwner[owner]
				totalBatches := (len(names) + batchSize - 1) / batchSize
				for start := 0; start < len(names); start += batchSize {
					end := start + batchSize
					if end > len(names) {
						end = len(names)
					}
					batch := names[start:end]
					purpose := "all_source:" + string(objType)
					if totalBatches > 1 {
						purpose = fmt.Sprintf("all_source:%s (%d/%d)", objType, (start/batchSize)+1, totalBatches)
					}
					steps = append(steps, QueryStep{
						ID:       "ora_all_source",
						Purpose:  purpose,
						Database: database,
						SQL: fmt.Sprintf(`SELECT OWNER, TYPE, NAME, LINE, TEXT
FROM ALL_SOURCE
WHERE OWNER = %s
  AND %s
  AND NAME NOT LIKE 'BIN$%%'
  AND NAME IN (%s)
ORDER BY OWNER, TYPE, NAME, LINE`, sqlQuoteLiteral(owner), typeClause, sqlInList(batch)),
						MaxRows: 5000,
					})
				}
			}
		}
	} else {
		// Full catalog fallback (when called without fingerprints): split per source type
		// so each query stays bounded and avoids mixing all types into one giant ROWNUM scan.
		inSchemas := sqlInList(schemas)
		fullSourceGroups := []struct {
			objType    ddl.ObjectType
			typeClause string
		}{
			{ddl.TypeFunction, "TYPE = 'FUNCTION'"},
			{ddl.TypePackage, "TYPE = 'PACKAGE'"},
			{ddl.TypePackageBody, "TYPE = 'PACKAGE BODY'"},
			{ddl.TypeProcedure, "TYPE = 'PROCEDURE'"},
			{ddl.TypeTrigger, "TYPE = 'TRIGGER'"},
			{ddl.TypeType, "TYPE IN ('TYPE', 'TYPE BODY')"},
		}
		for _, grp := range fullSourceGroups {
			if !cfg.AllowsObjectType(string(grp.objType)) {
				continue
			}
			steps = append(steps, QueryStep{
				ID:       "ora_all_source",
				Purpose:  "all_source:" + string(grp.objType),
				Database: database,
				SQL: fmt.Sprintf(`SELECT OWNER, TYPE, NAME, LINE, TEXT
FROM ALL_SOURCE
WHERE OWNER IN (%s)
  AND %s
  AND NAME NOT LIKE 'BIN$%%'
ORDER BY OWNER, TYPE, NAME, LINE`, inSchemas, grp.typeClause),
				MaxRows: 5000,
			})
		}
	}

	// Metadata-based objects via direct ALL_* views (works without SELECT_CATALOG_ROLE and never throws ORA-31603).
	inSchemas := sqlInList(schemas)
	changedByType := func(objTypes ...ddl.ObjectType) (bool, []ddl.ObjectRef) {
		if !selective {
			return true, nil
		}
		want := map[ddl.ObjectType]bool{}
		for _, t := range objTypes {
			want[t] = true
		}
		var out []ddl.ObjectRef
		for _, ref := range changedRefs {
			if want[ref.Type] {
				out = append(out, ref)
			}
		}
		return len(out) > 0, out
	}

	appendTableTriplet := func(ownerFilter string, nameFilter func(string) string, suffix string) {
		steps = append(steps,
			QueryStep{
				ID:       "ora_columns",
				Purpose:  "columns" + suffix,
				Database: database,
				SQL: fmt.Sprintf(`SELECT c.OWNER, c.TABLE_NAME, c.COLUMN_NAME, c.DATA_TYPE, CASE WHEN c.CHAR_USED = 'C' OR c.DATA_TYPE IN ('NVARCHAR2', 'NCHAR') THEN c.CHAR_LENGTH ELSE c.DATA_LENGTH END AS DATA_LENGTH, c.DATA_PRECISION, c.DATA_SCALE, c.NULLABLE, c.DATA_DEFAULT, c.COLUMN_ID, cc.COMMENTS, c.CHAR_USED
FROM ALL_TAB_COLUMNS c
JOIN ALL_TABLES t ON t.OWNER = c.OWNER AND t.TABLE_NAME = c.TABLE_NAME
LEFT JOIN ALL_COL_COMMENTS cc ON cc.OWNER = c.OWNER AND cc.TABLE_NAME = c.TABLE_NAME AND cc.COLUMN_NAME = c.COLUMN_NAME
WHERE c.OWNER %s
  AND c.TABLE_NAME NOT LIKE 'BIN$%%'
  AND NOT EXISTS (SELECT 1 FROM ALL_MVIEWS mv WHERE mv.OWNER = c.OWNER AND mv.MVIEW_NAME = c.TABLE_NAME)
  %s
ORDER BY c.OWNER, c.TABLE_NAME, c.COLUMN_ID`, ownerFilter, nameFilter("c.TABLE_NAME")),
				MaxRows: 5000,
			},
			QueryStep{
				ID:       "ora_constraints",
				Purpose:  "constraints" + suffix,
				Database: database,
				SQL: fmt.Sprintf(`SELECT con.OWNER, con.TABLE_NAME, con.CONSTRAINT_NAME, con.CONSTRAINT_TYPE,
       cc.COLUMN_NAME, cc.POSITION,
       rcon.OWNER AS R_OWNER, rcon.TABLE_NAME AS R_TABLE, con.DELETE_RULE,
       con.SEARCH_CONDITION
FROM ALL_CONSTRAINTS con
LEFT JOIN ALL_CONS_COLUMNS cc ON cc.OWNER = con.OWNER AND cc.CONSTRAINT_NAME = con.CONSTRAINT_NAME AND cc.TABLE_NAME = con.TABLE_NAME
LEFT JOIN ALL_CONSTRAINTS rcon ON rcon.OWNER = con.R_OWNER AND rcon.CONSTRAINT_NAME = con.R_CONSTRAINT_NAME
WHERE con.OWNER %s
  AND con.CONSTRAINT_TYPE IN ('P', 'U', 'R', 'C')
  AND con.TABLE_NAME NOT LIKE 'BIN$%%'
  AND NOT EXISTS (SELECT 1 FROM ALL_MVIEWS mv WHERE mv.OWNER = con.OWNER AND mv.MVIEW_NAME = con.TABLE_NAME)
  %s
ORDER BY con.OWNER, con.TABLE_NAME,
         CASE con.CONSTRAINT_TYPE WHEN 'P' THEN 1 WHEN 'U' THEN 2 WHEN 'C' THEN 3 WHEN 'R' THEN 4 ELSE 5 END,
         con.CONSTRAINT_NAME, cc.POSITION`, ownerFilter, nameFilter("con.TABLE_NAME")),
				MaxRows: 5000,
			},
			QueryStep{
				ID:       "ora_table_comments",
				Purpose:  "comments" + suffix,
				Database: database,
				SQL: fmt.Sprintf(`SELECT tc.OWNER, tc.TABLE_NAME, tc.COMMENTS
FROM ALL_TAB_COMMENTS tc
WHERE tc.OWNER %s
  AND tc.TABLE_TYPE = 'TABLE'
  AND tc.COMMENTS IS NOT NULL
  AND tc.TABLE_NAME NOT LIKE 'BIN$%%'
  %s
ORDER BY tc.OWNER, tc.TABLE_NAME`, ownerFilter, nameFilter("tc.TABLE_NAME")),
				MaxRows: 5000,
			},
		)
	}

	if cfg.AllowsObjectType(string(ddl.TypeTable)) {
		if ok, refs := changedByType(ddl.TypeTable); ok {
			if !selective || len(refs) > oraTableFullThreshold {
				appendTableTriplet("IN ("+inSchemas+")", func(string) string { return "" }, "")
			} else {
				owners, byOwner := groupOracleRefsByOwner(refs)
				for _, owner := range owners {
					names := byOwner[owner]
					totalBatches := (len(names) + oraMetadataBatchSize - 1) / oraMetadataBatchSize
					for start := 0; start < len(names); start += oraMetadataBatchSize {
						end := start + oraMetadataBatchSize
						if end > len(names) {
							end = len(names)
						}
						inNames := sqlInList(names[start:end])
						suffix := ""
						if totalBatches > 1 {
							suffix = fmt.Sprintf(" (%d/%d)", (start/oraMetadataBatchSize)+1, totalBatches)
						}
						appendTableTriplet("= "+sqlQuoteLiteral(owner), func(col string) string {
							return fmt.Sprintf("AND %s IN (%s)", col, inNames)
						}, suffix)
					}
				}
			}
		}
	}

	if cfg.AllowsObjectType(string(ddl.TypeView)) {
		if ok, refs := changedByType(ddl.TypeView); ok {
			if !selective || len(refs) > oraMetadataFullThreshold {
				steps = append(steps, QueryStep{
					ID:       "ora_views",
					Purpose:  "views",
					Database: database,
					SQL: fmt.Sprintf(`SELECT OWNER, VIEW_NAME, TEXT
FROM ALL_VIEWS
WHERE OWNER IN (%s)
ORDER BY OWNER, VIEW_NAME`, inSchemas),
					MaxRows: 5000,
				})
			} else {
				owners, byOwner := groupOracleRefsByOwner(refs)
				for _, owner := range owners {
					names := byOwner[owner]
					for start := 0; start < len(names); start += oraMetadataBatchSize {
						end := start + oraMetadataBatchSize
						if end > len(names) {
							end = len(names)
						}
						steps = append(steps, QueryStep{
							ID:       "ora_views",
							Purpose:  "views",
							Database: database,
							SQL: fmt.Sprintf(`SELECT OWNER, VIEW_NAME, TEXT
FROM ALL_VIEWS
WHERE OWNER = %s
  AND VIEW_NAME IN (%s)
ORDER BY OWNER, VIEW_NAME`, sqlQuoteLiteral(owner), sqlInList(names[start:end])),
							MaxRows: 5000,
						})
					}
				}
			}
		}
	}

	if cfg.AllowsObjectType(string(ddl.TypeMaterializedView)) {
		if ok, refs := changedByType(ddl.TypeMaterializedView); ok {
			if !selective || len(refs) > oraMetadataFullThreshold {
				steps = append(steps, QueryStep{
					ID:       "ora_matviews",
					Purpose:  "matviews",
					Database: database,
					SQL: fmt.Sprintf(`SELECT OWNER, MVIEW_NAME, QUERY
FROM ALL_MVIEWS
WHERE OWNER IN (%s)
ORDER BY OWNER, MVIEW_NAME`, inSchemas),
					MaxRows: 5000,
				})
			} else {
				owners, byOwner := groupOracleRefsByOwner(refs)
				for _, owner := range owners {
					names := byOwner[owner]
					for start := 0; start < len(names); start += oraMetadataBatchSize {
						end := start + oraMetadataBatchSize
						if end > len(names) {
							end = len(names)
						}
						steps = append(steps, QueryStep{
							ID:       "ora_matviews",
							Purpose:  "matviews",
							Database: database,
							SQL: fmt.Sprintf(`SELECT OWNER, MVIEW_NAME, QUERY
FROM ALL_MVIEWS
WHERE OWNER = %s
  AND MVIEW_NAME IN (%s)
ORDER BY OWNER, MVIEW_NAME`, sqlQuoteLiteral(owner), sqlInList(names[start:end])),
							MaxRows: 5000,
						})
					}
				}
			}
		}
	}

	if cfg.AllowsObjectType(string(ddl.TypeIndex)) {
		if ok, refs := changedByType(ddl.TypeIndex); ok {
			implicitIdx := ""
			if !cfg.Objects.IncludeImplicit {
				implicitIdx = `AND i.INDEX_NAME NOT LIKE 'SYS_C%'`
			}
			if !selective || len(refs) > oraMetadataFullThreshold {
				steps = append(steps, QueryStep{
					ID:       "ora_indexes",
					Purpose:  "indexes",
					Database: database,
					SQL: fmt.Sprintf(`SELECT i.OWNER, i.INDEX_NAME, i.TABLE_OWNER, i.TABLE_NAME, i.INDEX_TYPE, i.UNIQUENESS,
       ic.COLUMN_NAME, ic.COLUMN_POSITION, ic.DESCEND
FROM ALL_INDEXES i
JOIN ALL_IND_COLUMNS ic ON ic.INDEX_OWNER = i.OWNER AND ic.INDEX_NAME = i.INDEX_NAME
WHERE i.OWNER IN (%s)
  AND i.INDEX_TYPE != 'LOB'
  AND i.INDEX_NAME NOT LIKE 'BIN$%%'
  AND i.INDEX_NAME NOT LIKE 'SYS_IL%%'
  %s
ORDER BY i.OWNER, i.INDEX_NAME, ic.COLUMN_POSITION`, inSchemas, implicitIdx),
					MaxRows: 5000,
				})
			} else {
				owners, byOwner := groupOracleRefsByOwner(refs)
				for _, owner := range owners {
					names := byOwner[owner]
					for start := 0; start < len(names); start += oraMetadataBatchSize {
						end := start + oraMetadataBatchSize
						if end > len(names) {
							end = len(names)
						}
						steps = append(steps, QueryStep{
							ID:       "ora_indexes",
							Purpose:  "indexes",
							Database: database,
							SQL: fmt.Sprintf(`SELECT i.OWNER, i.INDEX_NAME, i.TABLE_OWNER, i.TABLE_NAME, i.INDEX_TYPE, i.UNIQUENESS,
       ic.COLUMN_NAME, ic.COLUMN_POSITION, ic.DESCEND
FROM ALL_INDEXES i
JOIN ALL_IND_COLUMNS ic ON ic.INDEX_OWNER = i.OWNER AND ic.INDEX_NAME = i.INDEX_NAME
WHERE i.OWNER = %s
  AND i.INDEX_TYPE != 'LOB'
  AND i.INDEX_NAME NOT LIKE 'BIN$%%'
  AND i.INDEX_NAME NOT LIKE 'SYS_IL%%'
  %s
  AND i.INDEX_NAME IN (%s)
ORDER BY i.OWNER, i.INDEX_NAME, ic.COLUMN_POSITION`, sqlQuoteLiteral(owner), implicitIdx, sqlInList(names[start:end])),
							MaxRows: 5000,
						})
					}
				}
			}
		}
	}

	if cfg.AllowsObjectType(string(ddl.TypeSequence)) {
		if ok, refs := changedByType(ddl.TypeSequence); ok {
			if !selective || len(refs) > oraMetadataFullThreshold {
				steps = append(steps, QueryStep{
					ID:       "ora_sequences",
					Purpose:  "sequences",
					Database: database,
					SQL: fmt.Sprintf(`SELECT SEQUENCE_OWNER, SEQUENCE_NAME, MIN_VALUE, MAX_VALUE, INCREMENT_BY, CYCLE_FLAG, ORDER_FLAG, CACHE_SIZE, LAST_NUMBER
FROM ALL_SEQUENCES
WHERE SEQUENCE_OWNER IN (%s)
ORDER BY SEQUENCE_OWNER, SEQUENCE_NAME`, inSchemas),
					MaxRows: 5000,
				})
			} else {
				owners, byOwner := groupOracleRefsByOwner(refs)
				for _, owner := range owners {
					names := byOwner[owner]
					for start := 0; start < len(names); start += oraMetadataBatchSize {
						end := start + oraMetadataBatchSize
						if end > len(names) {
							end = len(names)
						}
						steps = append(steps, QueryStep{
							ID:       "ora_sequences",
							Purpose:  "sequences",
							Database: database,
							SQL: fmt.Sprintf(`SELECT SEQUENCE_OWNER, SEQUENCE_NAME, MIN_VALUE, MAX_VALUE, INCREMENT_BY, CYCLE_FLAG, ORDER_FLAG, CACHE_SIZE, LAST_NUMBER
FROM ALL_SEQUENCES
WHERE SEQUENCE_OWNER = %s
  AND SEQUENCE_NAME IN (%s)
ORDER BY SEQUENCE_OWNER, SEQUENCE_NAME`, sqlQuoteLiteral(owner), sqlInList(names[start:end])),
							MaxRows: 5000,
						})
					}
				}
			}
		}
	}

	return steps
}

func (o *OraclePlanner) BuildTargetedPlan(cfg config.TeamConfig, database string, parsed ddl.ParsedDDL) []QueryStep {
	if parsed.Schema == "" || parsed.Name == "" || parsed.Action == "DROP" {
		return nil
	}
	ref := ddl.ObjectRef{
		Database: database,
		Schema:   strings.ToUpper(parsed.Schema),
		Type:     parsed.Type,
		Name:     strings.ToUpper(parsed.Name),
	}
	return o.BuildCatalogPlan(cfg, database, []string{ref.Schema}, []ddl.ObjectRef{ref})
}

// BuildVerifyExistsQuery builds a fast single-object existence query (Oracle 11g+ compatible).
func (o *OraclePlanner) BuildVerifyExistsQuery(database string, ref ddl.ObjectRef) *QueryStep {
	if ref.Schema == "" || ref.Name == "" {
		return nil
	}
	oraType := mapToOracleSourceType(ref.Type)
	if oraType == "" {
		oraType = mapToOracleMetadataType(ref.Type)
	}
	if oraType == "" {
		return nil
	}
	return &QueryStep{
		ID:       "ora_verify_exists",
		Purpose:  "verify_exists",
		Database: database,
		Schema:   strings.ToUpper(ref.Schema),
		SQL: fmt.Sprintf(`SELECT 1 FROM ALL_OBJECTS WHERE OWNER = %s AND OBJECT_TYPE = %s AND OBJECT_NAME = %s AND ROWNUM <= 1`,
			sqlQuoteLiteral(strings.ToUpper(ref.Schema)),
			sqlQuoteLiteral(oraType),
			sqlQuoteLiteral(strings.ToUpper(ref.Name))),
		MaxRows: 1,
	}
}

func (o *OraclePlanner) ParseObjects(cfg config.TeamConfig, database string, results []QueryResult) ([]ddl.SchemaObject, bool, error) {
	complete := true
	type srcKey struct {
		schema, oraType, name string
	}
	type srcLine struct {
		line int
		text string
	}
	type tblKey struct{ schema, name string }
	type oraCol struct {
		name, dataType, dataDefault, comment string
		nullable                             bool
	}
	type conKey struct{ schema, table, name, conType, rOwner, rTable, deleteRule, searchCond string }
	type idxKey struct{ schema, name, tableOwner, table, idxType, uniqueness string }
	type idxCol struct {
		name, descend string
	}

	sources := map[srcKey][]srcLine{}
	tableCols := map[tblKey][]oraCol{}
	tableComments := map[tblKey]string{}
	conOrder := []conKey{}
	conCols := map[conKey][]string{}
	seenCon := map[conKey]bool{}
	idxOrder := []idxKey{}
	idxCols := map[idxKey][]idxCol{}
	seenIdx := map[idxKey]bool{}

	var objects []ddl.SchemaObject

	for _, res := range results {
		if res.Error != "" {
			return nil, false, fmt.Errorf("step %s failed: %s", res.StepID, res.Error)
		}
		if res.Truncated {
			complete = false
		}
		switch res.StepID {
		case "ora_all_source":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				oraType := strings.ToUpper(cellString(row, 1))
				name := cellString(row, 2)
				if !cfg.AllowsObjectName(name) {
					continue
				}
				k := srcKey{schema, oraType, name}
				sources[k] = append(sources[k], srcLine{
					line: cellInt(row, 3),
					text: cellString(row, 4),
				})
			}
		case "ora_columns":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				if !cfg.AllowsObjectName(name) {
					continue
				}
				dataType := formatOracleDataType(
					cellString(row, 3),
					cellString(row, 4),
					cellString(row, 5),
					cellString(row, 6),
					cellString(row, 11),
				)
				k := tblKey{schema, name}
				tableCols[k] = append(tableCols[k], oraCol{
					name:        cellString(row, 2),
					dataType:    dataType,
					nullable:    !strings.EqualFold(strings.TrimSpace(cellString(row, 7)), "N"),
					dataDefault: strings.TrimSpace(cellString(row, 8)),
					comment:     cellString(row, 10),
				})
			}
		case "ora_constraints":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				table := cellString(row, 1)
				conName := cellString(row, 2)
				conType := strings.ToUpper(strings.TrimSpace(cellString(row, 3)))
				colName := cellString(row, 4)
				rOwner := cellString(row, 6)
				rTable := cellString(row, 7)
				delRule := strings.ToUpper(strings.TrimSpace(cellString(row, 8)))
				searchCond := strings.TrimSpace(cellString(row, 9))
				if !cfg.AllowsObjectName(table) {
					continue
				}
				// Skip auto-generated NOT NULL check constraints (already rendered on column line).
				if conType == "C" && strings.HasPrefix(strings.ToUpper(conName), "SYS_C") &&
					strings.HasSuffix(strings.ToUpper(searchCond), "IS NOT NULL") {
					continue
				}
				ck := conKey{schema, table, conName, conType, rOwner, rTable, delRule, searchCond}
				if !seenCon[ck] {
					seenCon[ck] = true
					conOrder = append(conOrder, ck)
				}
				if colName != "" {
					conCols[ck] = append(conCols[ck], colName)
				}
			}
		case "ora_table_comments":
			for _, row := range res.Rows {
				k := tblKey{cellString(row, 0), cellString(row, 1)}
				tableComments[k] = cellString(row, 2)
			}
		case "ora_views":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				text := strings.TrimSpace(cellString(row, 2))
				if !cfg.AllowsObjectName(name) || text == "" {
					continue
				}
				if !strings.HasSuffix(text, ";") {
					text += ";"
				}
				raw := fmt.Sprintf("CREATE OR REPLACE VIEW %s.%s AS\n%s\n", schema, name, text)
				objects = append(objects, buildSchemaObject(database, schema, ddl.TypeView, name, "", raw, ""))
			}
		case "ora_matviews":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				query := strings.TrimSpace(cellString(row, 2))
				if !cfg.AllowsObjectName(name) || query == "" {
					continue
				}
				if !strings.HasSuffix(query, ";") {
					query += ";"
				}
				raw := fmt.Sprintf("CREATE MATERIALIZED VIEW %s.%s AS\n%s\n", schema, name, query)
				objects = append(objects, buildSchemaObject(database, schema, ddl.TypeMaterializedView, name, "", raw, ""))
			}
		case "ora_indexes":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				if !cfg.AllowsObjectName(name) {
					continue
				}
				ik := idxKey{
					schema:     schema,
					name:       name,
					tableOwner: cellString(row, 2),
					table:      cellString(row, 3),
					idxType:    strings.ToUpper(strings.TrimSpace(cellString(row, 4))),
					uniqueness: strings.ToUpper(strings.TrimSpace(cellString(row, 5))),
				}
				if !seenIdx[ik] {
					seenIdx[ik] = true
					idxOrder = append(idxOrder, ik)
				}
				col := cellString(row, 6)
				desc := strings.ToUpper(strings.TrimSpace(cellString(row, 8)))
				if col != "" {
					idxCols[ik] = append(idxCols[ik], idxCol{name: col, descend: desc})
				}
			}
		case "ora_sequences":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				name := cellString(row, 1)
				if !cfg.AllowsObjectName(name) {
					continue
				}
				minVal := cellString(row, 2)
				maxVal := cellString(row, 3)
				incBy := cellString(row, 4)
				cycleFlag := strings.ToUpper(strings.TrimSpace(cellString(row, 5)))
				orderFlag := strings.ToUpper(strings.TrimSpace(cellString(row, 6)))
				cacheSize := cellString(row, 7)
				cycleSQL := "NOCYCLE"
				if cycleFlag == "Y" {
					cycleSQL = "CYCLE"
				}
				orderSQL := "NOORDER"
				if orderFlag == "Y" {
					orderSQL = "ORDER"
				}
				cacheSQL := "NOCACHE"
				if cacheSize != "" && cacheSize != "0" {
					cacheSQL = "CACHE " + cacheSize
				}
				raw := fmt.Sprintf("CREATE SEQUENCE %s.%s\n    INCREMENT BY %s\n    MINVALUE %s\n    MAXVALUE %s\n    %s\n    %s\n    %s;\n",
					schema, name, incBy, minVal, maxVal, cacheSQL, cycleSQL, orderSQL)
				objects = append(objects, buildSchemaObject(database, schema, ddl.TypeSequence, name, "", raw, ""))
			}
		case "ora_ddl_metadata":
			for _, row := range res.Rows {
				schema := cellString(row, 0)
				oraType := strings.ToUpper(cellString(row, 1))
				name := cellString(row, 2)
				fp := cellString(row, 3)
				raw := cellString(row, 4)
				if !cfg.AllowsObjectName(name) {
					continue
				}
				objType := mapOracleType(oraType)
				if objType == "" {
					continue
				}
				objects = append(objects, buildSchemaObject(database, schema, objType, name, "", raw, fp))
			}
		}
	}

	// Group constraints per table.
	tableCons := map[tblKey][]string{}
	for _, ck := range conOrder {
		tk := tblKey{ck.schema, ck.table}
		cols := strings.Join(conCols[ck], ", ")
		var clause string
		switch ck.conType {
		case "P":
			clause = fmt.Sprintf("CONSTRAINT %s PRIMARY KEY (%s)", ck.name, cols)
		case "U":
			clause = fmt.Sprintf("CONSTRAINT %s UNIQUE (%s)", ck.name, cols)
		case "C":
			if ck.searchCond != "" {
				clause = fmt.Sprintf("CONSTRAINT %s CHECK (%s)", ck.name, ck.searchCond)
			}
		case "R":
			target := ck.rTable
			if ck.rOwner != "" && ck.rOwner != ck.schema {
				target = ck.rOwner + "." + ck.rTable
			}
			clause = fmt.Sprintf("CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s", ck.name, cols, target)
			if ck.deleteRule == "CASCADE" || ck.deleteRule == "SET NULL" {
				clause += " ON DELETE " + ck.deleteRule
			}
		}
		if clause != "" {
			tableCons[tk] = append(tableCons[tk], clause)
		}
	}

	// Assemble Oracle CREATE TABLE DDL deterministically.
	tblKeys := make([]tblKey, 0, len(tableCols))
	for k := range tableCols {
		tblKeys = append(tblKeys, k)
	}
	sort.Slice(tblKeys, func(i, j int) bool {
		if tblKeys[i].schema != tblKeys[j].schema {
			return tblKeys[i].schema < tblKeys[j].schema
		}
		return tblKeys[i].name < tblKeys[j].name
	})
	for _, k := range tblKeys {
		cols := tableCols[k]
		cons := tableCons[k]
		var b strings.Builder
		b.WriteString(fmt.Sprintf("CREATE TABLE %s.%s (\n", k.schema, k.name))
		lines := make([]string, 0, len(cols)+len(cons))
		var colComments []string
		for _, c := range cols {
			line := "    " + c.name + " " + c.dataType
			if c.dataDefault != "" {
				line += " DEFAULT " + c.dataDefault
			}
			if !c.nullable {
				line += " NOT NULL"
			}
			lines = append(lines, line)
			if c.comment != "" {
				colComments = append(colComments, fmt.Sprintf("COMMENT ON COLUMN %s.%s.%s IS %s;\n",
					k.schema, k.name, c.name, sqlQuoteLiteral(c.comment)))
			}
		}
		for _, con := range cons {
			lines = append(lines, "    "+con)
		}
		b.WriteString(strings.Join(lines, ",\n"))
		b.WriteString("\n);\n")
		if tc := tableComments[k]; tc != "" {
			b.WriteString(fmt.Sprintf("\nCOMMENT ON TABLE %s.%s IS %s;\n", k.schema, k.name, sqlQuoteLiteral(tc)))
		}
		for _, cc := range colComments {
			b.WriteString(cc)
		}
		objects = append(objects, buildSchemaObject(database, k.schema, ddl.TypeTable, k.name, "", b.String(), ""))
	}

	// Assemble Oracle CREATE INDEX DDL deterministically.
	for _, ik := range idxOrder {
		cols := idxCols[ik]
		if len(cols) == 0 {
			continue
		}
		colParts := make([]string, len(cols))
		for i, c := range cols {
			if c.descend == "DESC" {
				colParts[i] = c.name + " DESC"
			} else {
				colParts[i] = c.name
			}
		}
		prefix := "CREATE INDEX"
		if ik.uniqueness == "UNIQUE" {
			prefix = "CREATE UNIQUE INDEX"
		} else if strings.Contains(ik.idxType, "BITMAP") {
			prefix = "CREATE BITMAP INDEX"
		}
		raw := fmt.Sprintf("%s %s.%s ON %s.%s (%s);\n",
			prefix, ik.schema, ik.name, ik.tableOwner, ik.table, strings.Join(colParts, ", "))
		objects = append(objects, buildSchemaObject(database, ik.schema, ddl.TypeIndex, ik.name, "", raw, ""))
	}

	// Reassemble ALL_SOURCE lines deterministically.
	// Combine TYPE + TYPE BODY of the same (schema, name) into one types/<NAME>.sql object
	// so they never collide on the same filename or overwrite each other's fingerprints.
	assembleSource := func(lines []srcLine) string {
		sort.Slice(lines, func(i, j int) bool { return lines[i].line < lines[j].line })
		var b strings.Builder
		b.WriteString("CREATE OR REPLACE ")
		for _, l := range lines {
			b.WriteString(l.text)
		}
		raw := b.String()
		if !strings.HasSuffix(raw, "\n") {
			raw += "\n"
		}
		if !strings.HasSuffix(strings.TrimSpace(raw), "/") {
			raw += "/\n"
		}
		return raw
	}

	keys := make([]srcKey, 0, len(sources))
	for k := range sources {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].schema != keys[j].schema {
			return keys[i].schema < keys[j].schema
		}
		if keys[i].oraType != keys[j].oraType {
			return keys[i].oraType < keys[j].oraType
		}
		return keys[i].name < keys[j].name
	})

	consumedTypeBody := map[srcKey]bool{}
	for _, k := range keys {
		if k.oraType == "TYPE BODY" && consumedTypeBody[k] {
			continue
		}
		raw := assembleSource(sources[k])
		if k.oraType == "TYPE" {
			bodyKey := srcKey{schema: k.schema, oraType: "TYPE BODY", name: k.name}
			if bodyLines, hasBody := sources[bodyKey]; hasBody {
				raw += "\n" + assembleSource(bodyLines)
				consumedTypeBody[bodyKey] = true
			}
		}
		objType := mapOracleType(k.oraType)
		if objType == "" {
			continue
		}
		objects = append(objects, buildSchemaObject(database, k.schema, objType, k.name, "", raw, ""))
	}

	return objects, complete, nil
}

func formatOracleDataType(dataType, dataLen, precision, scale, charUsed string) string {
	dt := strings.ToUpper(strings.TrimSpace(dataType))
	switch dt {
	case "VARCHAR2", "NVARCHAR2", "CHAR", "NCHAR":
		if dataLen == "" {
			return dt
		}
		if strings.EqualFold(strings.TrimSpace(charUsed), "C") && (dt == "VARCHAR2" || dt == "CHAR") {
			return fmt.Sprintf("%s(%s CHAR)", dt, dataLen)
		}
		return fmt.Sprintf("%s(%s)", dt, dataLen)
	case "NUMBER":
		if precision == "" && scale == "" {
			return "NUMBER"
		}
		if precision != "" && (scale == "" || scale == "0") {
			return fmt.Sprintf("NUMBER(%s)", precision)
		}
		if precision != "" && scale != "" {
			return fmt.Sprintf("NUMBER(%s,%s)", precision, scale)
		}
		return "NUMBER"
	case "RAW":
		if dataLen != "" {
			return fmt.Sprintf("RAW(%s)", dataLen)
		}
		return dt
	default:
		return dataType
	}
}

func oracleEnabledTypes(cfg config.TeamConfig) []string {
	var out []string
	pairs := [][2]string{
		{string(ddl.TypeTable), "TABLE"},
		{string(ddl.TypeView), "VIEW"},
		{string(ddl.TypeMaterializedView), "MATERIALIZED VIEW"},
		{string(ddl.TypeIndex), "INDEX"},
		{string(ddl.TypeTrigger), "TRIGGER"},
		{string(ddl.TypeProcedure), "PROCEDURE"},
		{string(ddl.TypeFunction), "FUNCTION"},
		{string(ddl.TypePackage), "PACKAGE"},
		{string(ddl.TypePackageBody), "PACKAGE BODY"},
		{string(ddl.TypeSequence), "SEQUENCE"},
		// TYPE BODY fingerprint is folded into the parent TYPE row via BODY_FP so they never collide.
		{string(ddl.TypeType), "TYPE"},
	}
	for _, pair := range pairs {
		if cfg.AllowsObjectType(pair[0]) {
			out = append(out, pair[1])
		}
	}
	return out
}

func enabledSourceTypes(cfg config.TeamConfig) []string {
	var out []string
	pairs := [][2]string{
		{string(ddl.TypeProcedure), "PROCEDURE"},
		{string(ddl.TypeFunction), "FUNCTION"},
		{string(ddl.TypePackage), "PACKAGE"},
		{string(ddl.TypePackageBody), "PACKAGE BODY"},
		{string(ddl.TypeTrigger), "TRIGGER"},
		{string(ddl.TypeType), "TYPE"},
		{string(ddl.TypeType), "TYPE BODY"},
	}
	for _, pair := range pairs {
		if cfg.AllowsObjectType(pair[0]) {
			out = append(out, pair[1])
		}
	}
	return out
}

func enabledMetadataTypes(cfg config.TeamConfig) []string {
	var out []string
	pairs := [][2]string{
		{string(ddl.TypeTable), "TABLE"},
		{string(ddl.TypeView), "VIEW"},
		{string(ddl.TypeMaterializedView), "MATERIALIZED VIEW"},
		{string(ddl.TypeIndex), "INDEX"},
		{string(ddl.TypeSequence), "SEQUENCE"},
	}
	for _, pair := range pairs {
		if cfg.AllowsObjectType(pair[0]) {
			out = append(out, pair[1])
		}
	}
	return out
}

func mapOracleType(oraType string) ddl.ObjectType {
	switch strings.ToUpper(strings.TrimSpace(oraType)) {
	case "TABLE":
		return ddl.TypeTable
	case "VIEW":
		return ddl.TypeView
	case "MATERIALIZED VIEW":
		return ddl.TypeMaterializedView
	case "INDEX":
		return ddl.TypeIndex
	case "TRIGGER":
		return ddl.TypeTrigger
	case "PROCEDURE":
		return ddl.TypeProcedure
	case "FUNCTION":
		return ddl.TypeFunction
	case "PACKAGE":
		return ddl.TypePackage
	case "PACKAGE BODY":
		return ddl.TypePackageBody
	case "SEQUENCE":
		return ddl.TypeSequence
	case "TYPE", "TYPE BODY":
		return ddl.TypeType
	default:
		return ""
	}
}

func mapToOracleSourceType(t ddl.ObjectType) string {
	switch t {
	case ddl.TypeProcedure:
		return "PROCEDURE"
	case ddl.TypeFunction:
		return "FUNCTION"
	case ddl.TypePackage:
		return "PACKAGE"
	case ddl.TypePackageBody:
		return "PACKAGE BODY"
	case ddl.TypeTrigger:
		return "TRIGGER"
	case ddl.TypeType:
		return "TYPE"
	default:
		return ""
	}
}

func mapToOracleMetadataType(t ddl.ObjectType) string {
	switch t {
	case ddl.TypeTable:
		return "TABLE"
	case ddl.TypeView:
		return "VIEW"
	case ddl.TypeMaterializedView:
		return "MATERIALIZED VIEW"
	case ddl.TypeIndex:
		return "INDEX"
	case ddl.TypeSequence:
		return "SEQUENCE"
	default:
		return ""
	}
}
