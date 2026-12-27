package ddl

import (
	"regexp"
	"strings"
)

// ParsedDDL describes a DDL statement detected from host/observation query.finished events.
type ParsedDDL struct {
	Action string     `json:"action"` // CREATE, ALTER, DROP, COMMENT, RENAME, GRANT, UNKNOWN
	Type   ObjectType `json:"type,omitempty"`
	Schema string     `json:"schema,omitempty"`
	Name   string     `json:"name,omitempty"`
	Table  string     `json:"table,omitempty"` // PG triggers only, see ResolvePGTrigger
	// NeedsSchemaReconcile is true when the statement could affect multiple objects
	// (e.g. ALTER TABLE touching implicit indexes/constraints, or anonymous PL/SQL block).
	NeedsSchemaReconcile bool `json:"needsSchemaReconcile"`
}

var (
	reLineComment  = regexp.MustCompile(`(?m)--[^\n]*`)
	reBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	reMultiSpace   = regexp.MustCompile(`\s+`)

	// Matches CREATE [OR REPLACE] [modifiers]* <OBJECT_TYPE> [CONCURRENTLY] [IF NOT EXISTS] <IDENT>
	reCreate = regexp.MustCompile(`(?i)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:(?:EDITIONABLE|NONEDITIONABLE|FORCE|NOFORCE|GLOBAL\s+TEMPORARY|PRIVATE\s+TEMPORARY|TEMPORARY|TEMP|UNLOGGED|UNIQUE|BITMAP|PUBLIC|SHARED|EXTERNAL|AGGREGATE|EVENT)\s+)*(MATERIALIZED\s+VIEW|PACKAGE\s+BODY|PACKAGE|PROCEDURE|FUNCTION|TRIGGER|SEQUENCE|INDEX|TABLE|VIEW|TYPE\s+BODY|TYPE)\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?([^\s(;]+)`)

	// Matches ALTER <OBJECT_TYPE> [IF EXISTS] <IDENT>
	reAlter = regexp.MustCompile(`(?i)^\s*ALTER\s+(?:(?:EDITIONABLE|NONEDITIONABLE|UNIQUE|PUBLIC)\s+)*(MATERIALIZED\s+VIEW|PACKAGE\s+BODY|PACKAGE|PROCEDURE|FUNCTION|TRIGGER|SEQUENCE|INDEX|TABLE|VIEW|TYPE\s+BODY|TYPE)\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?([^\s(;]+)`)

	// Matches DROP <OBJECT_TYPE> [CONCURRENTLY] [IF EXISTS] <IDENT>
	reDrop = regexp.MustCompile(`(?i)^\s*DROP\s+(?:(?:PUBLIC)\s+)*(MATERIALIZED\s+VIEW|PACKAGE\s+BODY|PACKAGE|PROCEDURE|FUNCTION|TRIGGER|SEQUENCE|INDEX|TABLE|VIEW|TYPE\s+BODY|TYPE)\s+(?:CONCURRENTLY\s+)?(?:IF\s+EXISTS\s+)?([^\s(;]+)`)

	// Matches COMMENT ON <OBJECT_TYPE> <IDENT>
	reComment = regexp.MustCompile(`(?i)^\s*COMMENT\s+ON\s+(MATERIALIZED\s+VIEW|PROCEDURE|FUNCTION|TRIGGER|SEQUENCE|INDEX|TABLE|VIEW|COLUMN|TYPE)\s+([^\s(;]+)`)

	// Matches RENAME [TABLE] <OLD> TO <NEW>
	reRename = regexp.MustCompile(`(?i)^\s*RENAME\s+(?:TABLE\s+)?([^\s;]+)\s+TO\s+([^\s;]+)`)
)

// Ref returns the object the statement is about.
func (p ParsedDDL) Ref(database string) ObjectRef {
	return ObjectRef{Database: database, Schema: p.Schema, Type: p.Type, Name: p.Name, Signature: p.Table}
}

// ParseDDLStatement inspects SQL text and returns a ParsedDDL if it looks like DDL.
// Returns nil for SELECT/INSERT/UPDATE/DELETE and other non-DDL statements.
func ParseDDLStatement(sqlText string, defaultSchema string) *ParsedDDL {
	cleaned := stripSQLComments(sqlText)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return nil
	}

	if m := reCreate.FindStringSubmatch(cleaned); len(m) == 3 {
		schema, name := splitQualifiedIdent(m[2], defaultSchema)
		objType := mapKeywordToType(m[1])
		return &ParsedDDL{
			Action:               "CREATE",
			Type:                 objType,
			Schema:               schema,
			Name:                 name,
			NeedsSchemaReconcile: schema == "" || name == "" || objType == "",
		}
	}

	if m := reAlter.FindStringSubmatch(cleaned); len(m) == 3 {
		schema, name := splitQualifiedIdent(m[2], defaultSchema)
		objType := mapKeywordToType(m[1])
		return &ParsedDDL{
			Action:               "ALTER",
			Type:                 objType,
			Schema:               schema,
			Name:                 name,
			NeedsSchemaReconcile: schema == "" || name == "" || objType == "",
		}
	}

	if m := reDrop.FindStringSubmatch(cleaned); len(m) == 3 {
		schema, name := splitQualifiedIdent(m[2], defaultSchema)
		objType := mapKeywordToType(m[1])
		return &ParsedDDL{
			Action:               "DROP",
			Type:                 objType,
			Schema:               schema,
			Name:                 name,
			NeedsSchemaReconcile: schema == "" || name == "" || objType == "",
		}
	}

	if m := reComment.FindStringSubmatch(cleaned); len(m) == 3 {
		kw := strings.ToUpper(reMultiSpace.ReplaceAllString(strings.TrimSpace(m[1]), " "))
		ident := m[2]
		if kw == "COLUMN" {
			// schema.table.column -> table
			parts := splitIdentParts(ident)
			if len(parts) >= 2 {
				parts = parts[:len(parts)-1]
			}
			ident = strings.Join(parts, ".")
			kw = "TABLE"
		}
		schema, name := splitQualifiedIdent(ident, defaultSchema)
		return &ParsedDDL{
			Action: "COMMENT",
			Type:   mapKeywordToType(kw),
			Schema: schema,
			Name:   name,
		}
	}

	if m := reRename.FindStringSubmatch(cleaned); len(m) == 3 {
		schema, name := splitQualifiedIdent(m[2], defaultSchema)
		return &ParsedDDL{
			Action:               "RENAME",
			Schema:               schema,
			Name:                 name,
			NeedsSchemaReconcile: true,
		}
	}

	return nil
}

func stripSQLComments(s string) string {
	// Fast path: skip regex if no comment markers present.
	if !strings.Contains(s, "--") && !strings.Contains(s, "/*") {
		return s
	}
	s = reBlockComment.ReplaceAllString(s, " ")
	s = reLineComment.ReplaceAllString(s, "")
	return s
}

func mapKeywordToType(raw string) ObjectType {
	norm := strings.ToUpper(reMultiSpace.ReplaceAllString(strings.TrimSpace(raw), " "))
	switch norm {
	case "TABLE":
		return TypeTable
	case "VIEW":
		return TypeView
	case "MATERIALIZED VIEW":
		return TypeMaterializedView
	case "INDEX":
		return TypeIndex
	case "TRIGGER":
		return TypeTrigger
	case "PROCEDURE":
		return TypeProcedure
	case "FUNCTION":
		return TypeFunction
	case "PACKAGE":
		return TypePackage
	case "PACKAGE BODY":
		return TypePackageBody
	case "SEQUENCE":
		return TypeSequence
	case "TYPE", "TYPE BODY":
		return TypeType
	default:
		return ""
	}
}

func splitQualifiedIdent(raw string, defaultSchema string) (schema string, name string) {
	parts := splitIdentParts(raw)
	switch len(parts) {
	case 0:
		return defaultSchema, ""
	case 1:
		return defaultSchema, parts[0]
	default:
		// Use last two segments (handles db.schema.name cleanly).
		return parts[len(parts)-2], parts[len(parts)-1]
	}
}

func splitIdentParts(raw string) []string {
	raw = strings.TrimRight(strings.TrimSpace(raw), ";")
	var parts []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if ch == '.' && !inQuote {
			if cur.Len() > 0 {
				parts = append(parts, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		parts = append(parts, cur.String())
	}
	return parts
}
