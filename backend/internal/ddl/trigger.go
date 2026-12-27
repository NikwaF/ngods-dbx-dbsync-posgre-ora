package ddl

import (
	"regexp"
	"strings"
)

const pgIdentPattern = `("(?:[^"]|"")+"|[^\s"().;,]+)`

// Matches <verb> ... TRIGGER [IF EXISTS] <name> ... ON [<schema>.]<table>
var reTriggerTarget = regexp.MustCompile(`(?is)^\s*(?:CREATE|ALTER|DROP|COMMENT\s+ON)\b[^"]*?\bTRIGGER\s+(?:IF\s+EXISTS\s+)?` +
	pgIdentPattern + `\s.*?\bON\s+(?:ONLY\s+)?` + pgIdentPattern + `(?:\s*\.\s*` + pgIdentPattern + `)?`)

// ParsePGTrigger extracts the trigger name and its table from a PostgreSQL trigger statement.
// schema is empty when the table is not qualified.
func ParsePGTrigger(sqlText string) (name, schema, table string, ok bool) {
	m := reTriggerTarget.FindStringSubmatch(stripSQLComments(sqlText))
	if m == nil {
		return "", "", "", false
	}
	name, table = foldPGIdent(m[1]), foldPGIdent(m[2])
	if m[3] != "" {
		schema, table = table, foldPGIdent(m[3])
	}
	return name, schema, table, true
}

// ResolvePGTrigger completes a parsed PostgreSQL trigger statement. Trigger names are only unique
// per table, and a trigger lives in the schema of its table, not in the default schema.
func (p *ParsedDDL) ResolvePGTrigger(sqlText string) {
	if p.Type != TypeTrigger {
		return
	}
	name, schema, table, ok := ParsePGTrigger(sqlText)
	if !ok {
		return
	}
	p.Name, p.Table = name, table
	if schema != "" {
		p.Schema = schema
	}
	p.NeedsSchemaReconcile = p.Schema == ""
}

// foldPGIdent returns the name PostgreSQL stores for an identifier written in SQL.
func foldPGIdent(raw string) string {
	if len(raw) >= 2 && raw[0] == '"' {
		return strings.ReplaceAll(raw[1:len(raw)-1], `""`, `"`)
	}
	return strings.ToLower(raw)
}

// QuotePGIdent quotes an identifier only when needed, so generated DDL stays readable.
func QuotePGIdent(ident string) string {
	if isSimplePGIdent(ident) {
		return ident
	}
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func isSimplePGIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !(isLower || c == '_') {
			return false
		}
		if !(isLower || isDigit || c == '_') {
			return false
		}
	}
	return true
}
