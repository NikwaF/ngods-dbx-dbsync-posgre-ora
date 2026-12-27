package ddl

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	reInvalidFileChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)
	reMultiUnderscore  = regexp.MustCompile(`_+`)
)

// RelativePath computes the deterministic Git-relative path for a schema object:
// - Single DB: <schema>/<type>/<name>.sql
// - Multi DB:  <database>/<schema>/<type>/<name>.sql
// - Overloaded PG routine: <name>__<sanitized_signature>.sql
// - PG trigger: <table>__<name>.sql
// - Optional baseDir prefix from .dbsync.json
func RelativePath(ref ObjectRef, baseDir string, multiDB bool, overloaded bool, lowercase bool) string {
	schema := sanitizeSegment(ref.Schema, lowercase)
	name := sanitizeSegment(ref.Name, lowercase)
	if ref.Type == TypeTrigger {
		name = triggerFileName(ref, lowercase)
	} else if overloaded && ref.Signature != "" {
		sig := sanitizeSignature(ref.Signature, lowercase)
		if sig != "" {
			name = name + "__" + sig
		}
	}
	parts := make([]string, 0, 5)
	if baseDir != "" {
		parts = append(parts, strings.Trim(strings.ReplaceAll(baseDir, "\\", "/"), "/"))
	}
	if multiDB && ref.Database != "" {
		parts = append(parts, sanitizeSegment(ref.Database, lowercase))
	}
	parts = append(parts, schema, string(ref.Type), name+".sql")
	return strings.Join(parts, "/")
}

func triggerFileName(ref ObjectRef, lowercase bool) string {
	name := sanitizeSegment(ref.Name, lowercase)
	if ref.Signature == "" {
		return name // Oracle trigger names are unique per schema
	}
	return sanitizeSegment(ref.Signature, lowercase) + "__" + name
}

// AbsolutePath converts a forward-slash relative path to an OS absolute path under repoPath.
func AbsolutePath(repoPath string, relPath string) string {
	return filepath.Join(repoPath, filepath.FromSlash(relPath))
}

func sanitizeSegment(s string, lowercase bool) string {
	s = strings.TrimSpace(s)
	if lowercase {
		s = strings.ToLower(s)
	}
	s = reInvalidFileChars.ReplaceAllString(s, "_")
	s = strings.Trim(s, ". ")
	if s == "" {
		return "_unnamed"
	}
	return s
}

func sanitizeSignature(sig string, lowercase bool) string {
	s := strings.TrimSpace(sig)
	if lowercase {
		s = strings.ToLower(s)
	}
	s = strings.ReplaceAll(s, "character varying", "varchar")
	s = strings.ReplaceAll(s, "timestamp without time zone", "timestamp")
	s = strings.ReplaceAll(s, "timestamp with time zone", "timestamptz")
	s = strings.ReplaceAll(s, "double precision", "float8")
	s = strings.ReplaceAll(s, "integer", "int4")
	s = strings.ReplaceAll(s, "bigint", "int8")
	s = strings.ReplaceAll(s, "smallint", "int2")
	s = strings.ReplaceAll(s, "[]", "_arr")
	s = strings.ReplaceAll(s, ",", "_")
	s = strings.ReplaceAll(s, " ", "")
	s = reInvalidFileChars.ReplaceAllString(s, "_")
	s = reMultiUnderscore.ReplaceAllString(s, "_")
	s = strings.Trim(s, "_")
	if len(s) > 64 {
		sum := sha256.Sum256([]byte(s))
		s = strings.TrimRight(s[:55], "_") + "_" + hex.EncodeToString(sum[:4])
	}
	return s
}
