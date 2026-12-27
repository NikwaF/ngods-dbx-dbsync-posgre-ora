package ddl

import "strings"

// stripPhysicalAttributes applies strip only to the parts of a statement where storage and
// tablespace clauses can appear:
//
//   - tables and indexes: after the closing parenthesis of the column list
//   - materialized views: between the name and AS
//
// Everything else (column names such as LOGGING_LEVEL or TABLESPACE, defaults, comments, view
// queries) is user content and is returned untouched. Other object types have no such clauses.
func stripPhysicalAttributes(s string, t ObjectType, strip func(clause string) string) string {
	if t != TypeTable && t != TypeIndex && t != TypeMaterializedView {
		return s
	}
	if !mayHavePhysicalAttributes(s) {
		return s
	}
	var b strings.Builder
	last := 0 // start of text not yet copied to b
	flush := func(from, to int) {
		if from < to {
			b.WriteString(s[last:from])
			b.WriteString(strip(s[from:to]))
			last = to
		}
	}

	depth := 0
	clause := -1      // start of the current clause region, -1 when outside one
	done := false     // the region of this statement is over (AS reached)
	create := false   // statement starts with CREATE
	wantName := false // materialized view: the next word is the object name
	firstWord := true
	prevWord := ""
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\'':
			// A literal ends the region so its text is never rewritten.
			if clause >= 0 && depth == 0 {
				flush(clause, i)
			}
			i = skipQuoted(s, i, '\'')
			if clause >= 0 && depth == 0 {
				clause = i
			}
		case c == '"':
			i = skipQuoted(s, i, '"')
			if wantName && (i >= len(s) || s[i] != '.') {
				wantName = false
				clause = i
			}
		case c == '-' && strings.HasPrefix(s[i:], "--"):
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				end = len(s) - i
			}
			if clause >= 0 && depth == 0 {
				flush(clause, i)
				clause = i + end
			}
			i += end
		case c == '/' && strings.HasPrefix(s[i:], "/*"):
			end := strings.Index(s[i:], "*/")
			if end < 0 {
				end = len(s) - i
			} else {
				end += 2
			}
			if clause >= 0 && depth == 0 {
				flush(clause, i)
				clause = i + end
			}
			i += end
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
			if depth == 0 && create && !done && clause < 0 && t != TypeMaterializedView {
				clause = i
			}
		case c == ';' && depth == 0:
			if clause >= 0 {
				flush(clause, i)
			}
			clause, done, create, wantName, firstWord, prevWord = -1, false, false, false, true, ""
			i++
		case isWordByte(c):
			start := i
			for i < len(s) && isWordByte(s[i]) {
				i++
			}
			if depth > 0 {
				continue
			}
			word := s[start:i]
			if firstWord {
				firstWord = false
				create = strings.EqualFold(word, "CREATE")
			}
			switch {
			case wantName:
				if i >= len(s) || s[i] != '.' {
					wantName = false
					clause = i
				}
			case strings.EqualFold(word, "AS"):
				if clause >= 0 {
					flush(clause, start)
				}
				clause, done = -1, true
			case t == TypeMaterializedView && create && !done && clause < 0 &&
				strings.EqualFold(word, "VIEW") && strings.EqualFold(prevWord, "MATERIALIZED"):
				wantName = true
			}
			prevWord = word
		default:
			i++
		}
	}
	if clause >= 0 {
		flush(clause, len(s))
	}
	b.WriteString(s[last:])
	return b.String()
}

// mayHavePhysicalAttributes is a cheap pre-check: DDL rebuilt from the catalog never contains
// these clauses, so almost every object skips the scan and the regex passes entirely.
func mayHavePhysicalAttributes(s string) bool {
	for i := 0; i < len(s); i++ {
		if i > 0 && isWordByte(s[i-1]) {
			continue
		}
		switch s[i] | 0x20 {
		case 't', 's', 'p', 'i', 'm', 'n', 'c', 'l', 'b', 'f':
			for _, kw := range physicalKeywords {
				if len(s)-i >= len(kw) && s[i]|0x20 == kw[0] && strings.EqualFold(s[i:i+len(kw)], kw) {
					return true
				}
			}
		}
	}
	return false
}

var physicalKeywords = []string{
	"tablespace", "segment", "storage", "pctfree", "pctused", "initrans", "maxtrans",
	"nocompress", "compress", "logging", "nologging", "buffer_pool", "flash_cache", "cell_flash_cache",
}

func isWordByte(c byte) bool {
	return c == '_' || c == '$' || c == '#' || c >= 0x80 ||
		(c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// skipQuoted returns the index after the closing quote; doubled quotes are escapes.
func skipQuoted(s string, i int, q byte) int {
	for i++; i < len(s); i++ {
		if s[i] == q {
			if i+1 < len(s) && s[i+1] == q {
				i++
				continue
			}
			return i + 1
		}
	}
	return len(s)
}
