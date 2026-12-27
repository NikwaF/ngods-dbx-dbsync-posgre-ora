package deploy

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
)

// HEADReader reads a file's previous committed content (e.g., git show HEAD:<path>).
type HEADReader interface {
	ShowFileAtHEAD(ctx context.Context, repoPath, relPath string) (string, error)
}

// BatchHEADReader optionally reads multiple HEAD blobs in a single `git cat-file --batch` call.
type BatchHEADReader interface {
	HEADReader
	ReadHEADBlobs(ctx context.Context, repoPath string, relPaths []string, fn func(relPath string, data []byte)) error
}

// SnapshotReader optionally reads blobs by object id. It gives access to the last synced DB
// snapshot even after the local change was committed.
type SnapshotReader interface {
	ReadBlobsByOID(ctx context.Context, repoPath string, oids []string, fn func(oid string, data []byte)) error
}

// tableBaseline is the previous version a modified table is compared with.
type tableBaseline struct {
	sql    string
	fromDB bool // sql is exactly the last synced DB snapshot, not just whatever HEAD holds
}

// PreviewOptions configures SQL migration / deploy script generation.
type PreviewOptions struct {
	Paths           []string `json:"paths,omitempty"`
	IncludeDrops    bool     `json:"includeDrops,omitempty"`
	WrapTransaction bool     `json:"wrapTransaction,omitempty"`
	Branch          string   `json:"branch,omitempty"`
}

// PreviewSection maps a single drift file to its exact 1-based line range & warnings in DeployPreview.SQL.
type PreviewSection struct {
	Path           string   `json:"path"`
	StartLine      int      `json:"startLine"`
	EndLine        int      `json:"endLine"`
	StatementCount int      `json:"statementCount"`
	HasWarning     bool     `json:"hasWarning,omitempty"`
	HasDestructive bool     `json:"hasDestructive,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

// DeployPreview contains the generated migration script and safety metadata.
type DeployPreview struct {
	Dialect        string           `json:"dialect"`
	SQL            string           `json:"sql"`
	StatementCount int              `json:"statementCount"`
	Warnings       []string         `json:"warnings"`
	FilesIncluded  []string         `json:"filesIncluded"`
	Sections       []PreviewSection `json:"sections,omitempty"`
	HasDestructive bool             `json:"hasDestructive"`
	GeneratedAt    string           `json:"generatedAt"`
	DurationMs     int64            `json:"durationMs"`
}

var (
	reCreateStart = regexp.MustCompile(`(?i)^(\s*CREATE\s+)((?:OR\s+REPLACE\s+)?)((?:EDITIONABLE\s+|NONEDITIONABLE\s+|FORCE\s+|NOFORCE\s+)*(?:VIEW|PROCEDURE|FUNCTION|PACKAGE\s+BODY|PACKAGE|TRIGGER|TYPE\s+BODY|TYPE)\b)`)
	reTableBody   = regexp.MustCompile(`(?is)\bCREATE\s+(?:GLOBAL\s+TEMPORARY\s+|UNLOGGED\s+|TEMP\s+|TEMPORARY\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?[^\s(]+\s*\((.*)\)\s*(?:;|$)`)
	reCommentLine = regexp.MustCompile(`(?m)^\s*--.*$`)
)

// BuildDeployPreview produces a reviewable, dependency-ordered SQL deploy script for selected drift items.
func BuildDeployPreview(
	ctx context.Context,
	ws config.WorkspaceMapping,
	cfg config.TeamConfig,
	head HEADReader,
	items []DriftItem,
	opts PreviewOptions,
) *DeployPreview {
	start := time.Now()
	selected := filterSelectedItems(items, opts.Paths)
	ordered := make([]DriftItem, len(selected))
	copy(ordered, selected)
	sort.Slice(ordered, func(i, j int) bool {
		pi, pj := deployOrder(ordered[i]), deployOrder(ordered[j])
		if pi != pj {
			return pi < pj
		}
		return ordered[i].Path < ordered[j].Path
	})

	baselines := loadTableBaselines(ctx, ws.RepoPath, cfg, head, ordered)

	now := time.Now().UTC().Format(time.RFC3339)
	preview := &DeployPreview{
		Dialect:       cfg.Dialect,
		Warnings:      []string{},
		FilesIncluded: make([]string, 0, len(ordered)),
		Sections:      make([]PreviewSection, 0, len(ordered)),
		GeneratedAt:   now,
	}

	var b strings.Builder
	curLine := 1
	writeStr := func(s string) {
		b.WriteString(s)
		curLine += strings.Count(s, "\n")
	}

	writeStr("-- =====================================================================\n")
	writeStr(fmt.Sprintf("-- DB Git Sync — Deploy / Migration Script (%s)\n", strings.ToUpper(cfg.Dialect)))
	writeStr(fmt.Sprintf("-- Workspace : %s (%s)\n", ws.Name, ws.Environment))
	if opts.Branch != "" {
		writeStr(fmt.Sprintf("-- Branch    : %s\n", opts.Branch))
	}
	writeStr(fmt.Sprintf("-- Generated : %s\n", now))
	writeStr(fmt.Sprintf("-- Objects   : %d\n", len(ordered)))
	writeStr("-- NOTE      : DBX Host API (host.data:read) is read-only. Review and\n")
	writeStr("--             execute in a DBX SQL Editor tab; Live sync reconciles.\n")
	writeStr("-- =====================================================================\n\n")

	if len(ordered) == 0 {
		writeStr("-- No drift items selected.\n")
		preview.SQL = b.String()
		preview.DurationMs = time.Since(start).Milliseconds()
		return preview
	}

	useTx := cfg.Dialect == config.DialectPostgres && opts.WrapTransaction
	if useTx {
		writeStr("BEGIN;\n\n")
	} else if cfg.Dialect == config.DialectOracle {
		preview.Warnings = append(preview.Warnings, "Oracle DDL statements auto-commit implicitly and cannot be rolled back inside a transaction.")
	}

	for _, item := range ordered {
		preview.FilesIncluded = append(preview.FilesIncluded, item.Path)
		secStart := curLine
		secStmts := 0
		secDestructive := false
		var secWarns []string

		header := fmt.Sprintf("-- [%s] %s (%s)", strings.ToUpper(string(item.Kind)), item.Path, item.Type)
		writeStr(header + "\n")

		switch item.Kind {
		case DriftDeleted:
			stmt := buildDropStatement(cfg.Dialect, item)
			if opts.IncludeDrops {
				writeStr(stmt + "\n\n")
				secStmts++
				secDestructive = true
			} else {
				writeStr("-- [SAFETY] Destructive DROP is commented out by default.\n")
				writeStr("-- " + stmt + "\n\n")
				secWarns = append(secWarns, fmt.Sprintf("Commented DROP for deleted object %s (enable 'Include destructive DROP' to uncomment).", item.Path))
			}

		case DriftAdded:
			raw, err := os.ReadFile(ddl.AbsolutePath(ws.RepoPath, item.Path))
			if err != nil {
				writeStr(fmt.Sprintf("-- [ERROR] Could not read file: %v\n\n", err))
				secWarns = append(secWarns, fmt.Sprintf("Could not read file %s: %v", item.Path, err))
			} else {
				stmt := formatDeployStatement(string(raw), cfg.Dialect, item.Type, true)
				writeStr(stmt + "\n\n")
				secStmts++
			}

		case DriftModified:
			raw, err := os.ReadFile(ddl.AbsolutePath(ws.RepoPath, item.Path))
			if err != nil {
				writeStr(fmt.Sprintf("-- [ERROR] Could not read file: %v\n\n", err))
				secWarns = append(secWarns, fmt.Sprintf("Could not read file %s: %v", item.Path, err))
			} else {
				curSQL := string(raw)
				if isReplaceableType(item.Type) {
					stmt := formatDeployStatement(curSQL, cfg.Dialect, item.Type, true)
					writeStr(stmt + "\n\n")
					secStmts++
				} else if item.Type == ddl.TypeTable {
					diffSQL, diffStmts, diffWarns, destructive := buildTableMigration(baselines[item.Path], cfg.Dialect, item, curSQL, opts.IncludeDrops)
					writeStr(diffSQL + "\n\n")
					secStmts += diffStmts
					secWarns = append(secWarns, diffWarns...)
					if destructive {
						secDestructive = true
					}
				} else if item.Type == ddl.TypeMaterializedView {
					dropStmt := buildDropStatement(cfg.Dialect, item)
					if opts.IncludeDrops {
						writeStr(dropStmt + "\n")
						secStmts++
						secDestructive = true
					} else {
						writeStr("-- [REVIEW] Materialized view changed; DROP is commented out by default.\n")
						writeStr("-- " + dropStmt + "\n")
					}
					writeStr(formatDeployStatement(curSQL, cfg.Dialect, item.Type, false) + "\n\n")
					secStmts++
					secWarns = append(secWarns, fmt.Sprintf("Materialized view %s requires drop+recreate to apply definition changes.", item.Path))
				} else {
					writeStr("-- [REVIEW] Non-replaceable object modified. Verify ALTER or drop+recreate before running.\n")
					dropStmt := buildDropStatement(cfg.Dialect, item)
					if opts.IncludeDrops {
						writeStr(dropStmt + "\n")
						writeStr(formatDeployStatement(curSQL, cfg.Dialect, item.Type, false) + "\n\n")
						secStmts += 2
						secDestructive = true
					} else {
						writeStr("-- " + dropStmt + "\n")
						writeStr(commentBlock(formatDeployStatement(curSQL, cfg.Dialect, item.Type, false)) + "\n\n")
					}
					secWarns = append(secWarns, fmt.Sprintf("Manual review recommended for modified %s: %s", item.Type, item.Path))
				}
			}
		}

		preview.StatementCount += secStmts
		if secDestructive {
			preview.HasDestructive = true
		}
		if len(secWarns) > 0 {
			preview.Warnings = append(preview.Warnings, secWarns...)
		}
		secEnd := curLine - 2 // exclude trailing blank separator line
		if secEnd < secStart {
			secEnd = secStart
		}
		preview.Sections = append(preview.Sections, PreviewSection{
			Path:           item.Path,
			StartLine:      secStart,
			EndLine:        secEnd,
			StatementCount: secStmts,
			HasWarning:     len(secWarns) > 0,
			HasDestructive: secDestructive,
			Warnings:       secWarns,
		})
	}

	if useTx {
		writeStr("COMMIT;\n")
	}
	preview.SQL = b.String()
	preview.DurationMs = time.Since(start).Milliseconds()
	return preview
}

func filterSelectedItems(items []DriftItem, paths []string) []DriftItem {
	if len(paths) == 0 {
		return items
	}
	want := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		want[strings.ToLower(strings.TrimSpace(p))] = struct{}{}
	}
	out := make([]DriftItem, 0, len(paths))
	for _, it := range items {
		if _, ok := want[strings.ToLower(it.Path)]; ok {
			out = append(out, it)
		}
	}
	return out
}

func deployOrder(it DriftItem) int {
	if it.Kind == DriftDeleted {
		// Drop dependents first.
		switch it.Type {
		case ddl.TypeTrigger:
			return 90
		case ddl.TypeProcedure, ddl.TypeFunction, ddl.TypePackageBody, ddl.TypePackage:
			return 91
		case ddl.TypeView, ddl.TypeMaterializedView:
			return 92
		case ddl.TypeIndex:
			return 93
		case ddl.TypeTable:
			return 94
		case ddl.TypeSequence:
			return 95
		case ddl.TypeType:
			return 96
		default:
			return 99
		}
	}
	switch it.Type {
	case ddl.TypeType:
		return 10
	case ddl.TypeSequence:
		return 15
	case ddl.TypeTable:
		return 20
	case ddl.TypeIndex:
		return 30
	case ddl.TypeView:
		return 40
	case ddl.TypeMaterializedView:
		return 45
	case ddl.TypePackage:
		return 50
	case ddl.TypeFunction:
		return 55
	case ddl.TypeProcedure:
		return 60
	case ddl.TypePackageBody:
		return 65
	case ddl.TypeTrigger:
		return 70
	default:
		return 80
	}
}

func isReplaceableType(t ddl.ObjectType) bool {
	switch t {
	case ddl.TypeView, ddl.TypeFunction, ddl.TypeProcedure, ddl.TypePackage, ddl.TypePackageBody, ddl.TypeTrigger:
		return true
	default:
		return false
	}
}

func isPLSQLBlock(dialect string, t ddl.ObjectType) bool {
	if dialect != config.DialectOracle {
		return false
	}
	switch t {
	case ddl.TypeFunction, ddl.TypeProcedure, ddl.TypePackage, ddl.TypePackageBody, ddl.TypeTrigger, ddl.TypeType:
		return true
	default:
		return false
	}
}

func formatDeployStatement(raw, dialect string, t ddl.ObjectType, ensureReplace bool) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if s == "" {
		return "-- (empty SQL file)"
	}
	if ensureReplace && isReplaceableType(t) {
		s = ensureCreateOrReplace(s)
	}
	if isPLSQLBlock(dialect, t) {
		if !strings.HasSuffix(s, "/") {
			s = strings.TrimRight(s, " \t\n") + "\n/"
		}
		return s
	}
	if !strings.HasSuffix(s, ";") {
		s += ";"
	}
	return s
}

func ensureCreateOrReplace(sqlText string) string {
	// Skip leading comments before checking CREATE prefix.
	idx := 0
	for idx < len(sqlText) {
		rest := sqlText[idx:]
		trimmed := strings.TrimLeft(rest, " \t\n")
		idx += len(rest) - len(trimmed)
		if strings.HasPrefix(trimmed, "--") {
			nl := strings.IndexByte(trimmed, '\n')
			if nl < 0 {
				return sqlText
			}
			idx += nl + 1
			continue
		}
		break
	}
	head := sqlText[:idx]
	tail := sqlText[idx:]
	if m := reCreateStart.FindStringSubmatchIndex(tail); m != nil {
		// m[4]:m[5] is optional "OR REPLACE "
		if m[4] == m[5] {
			return head + tail[:m[3]] + "OR REPLACE " + tail[m[3]:]
		}
	}
	return sqlText
}

func buildDropStatement(dialect string, item DriftItem) string {
	fq := qualifyObject(item.Schema, item.Name)
	var kw string
	switch item.Type {
	case ddl.TypeTable:
		kw = "TABLE"
	case ddl.TypeView:
		kw = "VIEW"
	case ddl.TypeMaterializedView:
		kw = "MATERIALIZED VIEW"
	case ddl.TypeIndex:
		kw = "INDEX"
	case ddl.TypeTrigger:
		kw = "TRIGGER"
	case ddl.TypeProcedure:
		kw = "PROCEDURE"
	case ddl.TypeFunction:
		kw = "FUNCTION"
	case ddl.TypePackage:
		kw = "PACKAGE"
	case ddl.TypePackageBody:
		kw = "PACKAGE BODY"
	case ddl.TypeSequence:
		kw = "SEQUENCE"
	case ddl.TypeType:
		kw = "TYPE"
	default:
		kw = strings.ToUpper(string(item.Type))
	}
	if dialect == config.DialectPostgres {
		if item.Type == ddl.TypeTrigger && item.Signature != "" {
			return fmt.Sprintf("DROP TRIGGER IF EXISTS %s ON %s.%s;",
				ddl.QuotePGIdent(item.Name), ddl.QuotePGIdent(item.Schema), ddl.QuotePGIdent(item.Signature))
		}
		if item.Type == ddl.TypeTrigger {
			return fmt.Sprintf("-- DROP TRIGGER IF EXISTS %s ON <table_name>;", item.Name)
		}
		return fmt.Sprintf("DROP %s IF EXISTS %s;", kw, fq)
	}
	return fmt.Sprintf("DROP %s %s;", kw, fq)
}

func qualifyObject(schema, name string) string {
	if schema == "" {
		return name
	}
	return schema + "." + name
}

func commentBlock(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "-- " + l
	}
	return strings.Join(lines, "\n")
}

// loadTableBaselines finds the version to diff each modified table against. The last synced DB
// snapshot is preferred; HEAD is only a fallback because it may already contain the change that
// still has to be deployed.
func loadTableBaselines(ctx context.Context, repoPath string, cfg config.TeamConfig, head HEADReader, items []DriftItem) map[string]tableBaseline {
	out := map[string]tableBaseline{}
	if head == nil {
		return out
	}
	var tables []DriftItem
	pathsByOID := map[string][]string{}
	var oids []string
	for _, item := range items {
		if item.Kind != DriftModified || item.Type != ddl.TypeTable {
			continue
		}
		tables = append(tables, item)
		if item.SnapshotOID != "" {
			if pathsByOID[item.SnapshotOID] == nil {
				oids = append(oids, item.SnapshotOID)
			}
			pathsByOID[item.SnapshotOID] = append(pathsByOID[item.SnapshotOID], item.Path)
		}
	}
	if sr, ok := head.(SnapshotReader); ok && len(oids) > 0 {
		_ = sr.ReadBlobsByOID(ctx, repoPath, oids, func(oid string, data []byte) {
			for _, p := range pathsByOID[oid] {
				out[p] = tableBaseline{sql: string(data), fromDB: true}
			}
		})
	}

	expected := map[string]string{}
	var missing []string
	for _, item := range tables {
		if _, ok := out[item.Path]; !ok {
			missing = append(missing, item.Path)
			expected[item.Path] = item.ExpectedHash
		}
	}
	if len(missing) == 0 {
		return out
	}
	add := func(relPath, content string) {
		norm := ddl.NormalizeDDL(content, cfg.Dialect, ddl.TypeTable, cfg.Normalization)
		out[relPath] = tableBaseline{sql: content, fromDB: expected[relPath] != "" && ddl.HashDDL(norm) == expected[relPath]}
	}
	if br, ok := head.(BatchHEADReader); ok {
		if br.ReadHEADBlobs(ctx, repoPath, missing, func(relPath string, data []byte) { add(relPath, string(data)) }) == nil {
			return out
		}
	}
	for _, p := range missing {
		if s, err := head.ShowFileAtHEAD(ctx, repoPath, p); err == nil {
			add(p, s)
		}
	}
	return out
}

// buildTableMigration performs a best-effort column-level diff against the baseline.
func buildTableMigration(
	base tableBaseline,
	dialect string,
	item DriftItem,
	curSQL string,
	includeDrops bool,
) (sqlOut string, stmtCount int, warnings []string, hasDestructive bool) {
	fq := qualifyObject(item.Schema, item.Name)
	if !base.fromDB {
		warnings = append(warnings, fmt.Sprintf("Table %s: the last synced DB version is not in Git, so it was compared with git HEAD. Changes that are already committed are NOT in this script; compare with the database before running.", item.Path))
	}
	oldCols, oldOK := parseTableColumns(base.sql)
	newCols, newOK := parseTableColumns(curSQL)
	if !oldOK || !newOK {
		warnings = append(warnings, fmt.Sprintf("Could not auto-diff table %s; manual ALTER TABLE review required.", item.Path))
		return "-- [REVIEW] Could not compute a structural diff. Reference DDL:\n" +
			commentBlock(formatDeployStatement(curSQL, dialect, item.Type, false)), 0, warnings, false
	}

	var b strings.Builder
	var addedNames, droppedNames, changedNames []string
	for _, nc := range newCols.order {
		if _, exists := oldCols.defs[nc]; !exists {
			addedNames = append(addedNames, nc)
		} else if normalizeColDef(oldCols.defs[nc]) != normalizeColDef(newCols.defs[nc]) {
			changedNames = append(changedNames, nc)
		}
	}
	for _, oc := range oldCols.order {
		if _, exists := newCols.defs[oc]; !exists {
			droppedNames = append(droppedNames, oc)
		}
	}

	if len(addedNames) == 0 && len(droppedNames) == 0 && len(changedNames) == 0 {
		if !base.fromDB {
			return "-- [REVIEW] No column difference with git HEAD, but the table differs from the database. Reference DDL:\n" +
				commentBlock(formatDeployStatement(curSQL, dialect, item.Type, false)), 0, warnings, false
		}
		warnings = append(warnings, fmt.Sprintf("Table %s changed outside column definitions (constraints/comments/options). Review manually.", item.Path))
		return "-- [REVIEW] Change detected outside column list (constraints, comments, or table options).\n" +
			commentBlock(formatDeployStatement(curSQL, dialect, item.Type, false)), 0, warnings, false
	}

	for _, name := range addedNames {
		def := newCols.defs[name]
		if dialect == config.DialectOracle {
			b.WriteString(fmt.Sprintf("ALTER TABLE %s ADD (%s);\n", fq, def))
		} else {
			b.WriteString(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s;\n", fq, def))
		}
		stmtCount++
	}
	for _, name := range changedNames {
		b.WriteString(fmt.Sprintf("-- [REVIEW] Column %s changed:\n", newCols.orig[name]))
		b.WriteString(fmt.Sprintf("--   Before: %s\n", oldCols.defs[name]))
		b.WriteString(fmt.Sprintf("--   After : %s\n", newCols.defs[name]))
		if dialect == config.DialectOracle {
			b.WriteString(fmt.Sprintf("-- ALTER TABLE %s MODIFY (%s);\n", fq, newCols.defs[name]))
		} else {
			b.WriteString(fmt.Sprintf("-- ALTER TABLE %s ALTER COLUMN %s TYPE <new_type>;\n", fq, newCols.orig[name]))
		}
		warnings = append(warnings, fmt.Sprintf("Column %s.%s definition changed; verify data compatibility before running.", fq, newCols.orig[name]))
	}
	for _, name := range droppedNames {
		stmt := fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", fq, oldCols.orig[name])
		if includeDrops {
			b.WriteString(stmt + "\n")
			stmtCount++
			hasDestructive = true
		} else {
			b.WriteString("-- [SAFETY] Dropped column commented out by default:\n")
			b.WriteString("-- " + stmt + "\n")
			warnings = append(warnings, fmt.Sprintf("Commented DROP COLUMN %s.%s (enable 'Include destructive DROP' to uncomment).", fq, oldCols.orig[name]))
		}
	}
	return strings.TrimRight(b.String(), "\n"), stmtCount, warnings, hasDestructive
}

type parsedColumns struct {
	order []string
	orig  map[string]string
	defs  map[string]string
}

func parseTableColumns(sqlText string) (parsedColumns, bool) {
	res := parsedColumns{
		orig: map[string]string{},
		defs: map[string]string{},
	}
	if strings.TrimSpace(sqlText) == "" {
		return res, false
	}
	cleaned := reCommentLine.ReplaceAllString(sqlText, "")
	m := reTableBody.FindStringSubmatch(cleaned)
	if len(m) < 2 {
		return res, false
	}
	entries := splitTopLevelComma(m[1])
	if len(entries) == 0 {
		return res, false
	}
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		upper := strings.ToUpper(entry)
		if strings.HasPrefix(upper, "CONSTRAINT ") ||
			strings.HasPrefix(upper, "PRIMARY KEY") ||
			strings.HasPrefix(upper, "FOREIGN KEY") ||
			strings.HasPrefix(upper, "UNIQUE ") ||
			strings.HasPrefix(upper, "UNIQUE(") ||
			strings.HasPrefix(upper, "CHECK ") ||
			strings.HasPrefix(upper, "CHECK(") {
			continue
		}
		fields := strings.Fields(entry)
		if len(fields) < 2 {
			continue
		}
		colName := strings.Trim(fields[0], `"`)
		key := strings.ToLower(colName)
		res.order = append(res.order, key)
		res.orig[key] = fields[0]
		res.defs[key] = strings.Join(fields, " ")
	}
	return res, len(res.order) > 0
}

func splitTopLevelComma(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if !inSingle && !inDouble {
			if c == '(' {
				depth++
			} else if c == ')' && depth > 0 {
				depth--
			} else if c == ',' && depth == 0 {
				out = append(out, cur.String())
				cur.Reset()
				continue
			}
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func normalizeColDef(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}
