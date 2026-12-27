package ddl

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// PostgreSQL file names are lowercase, so "Users" and users would share one file. Members of such
// a group whose name has uppercase letters get a short hash: users~3fa9c1.sql.
var reClashSuffix = regexp.MustCompile(`~[0-9a-f]{6}$`)

// PathClashes finds PostgreSQL objects that would end up in the same file. It returns every
// member of such a group by key, with the suffix for its file name; "" means the member keeps the
// plain name. The result depends only on the objects, not on their order.
//
// each must visit all objects and is called up to twice. Ordinary names cost one scan and no
// allocation, so this is cheap enough to run on every sync.
func PathClashes(each func(visit func(ObjectRef))) map[string]string {
	// A clash always involves an unusual name, so collect those first.
	unusual := map[string]struct{}{}
	each(func(r ObjectRef) {
		if mayClash(r) {
			unusual[sanitizeSegment(r.Name, true)] = struct{}{}
		}
	})
	if len(unusual) == 0 {
		return nil
	}
	groups := map[string]map[string]ObjectRef{}
	each(func(r ObjectRef) {
		if _, hit := unusual[r.Name]; !hit && !mayClash(r) {
			return
		}
		g := clashGroup(r)
		if groups[g] == nil {
			groups[g] = map[string]ObjectRef{}
		}
		groups[g][r.Key()] = r
	})
	var out map[string]string
	for _, members := range groups {
		if len(members) < 2 {
			continue
		}
		plain := ""
		for key, r := range members {
			if !hasUpper(r) && (plain == "" || key < plain) {
				plain = key
			}
		}
		if out == nil {
			out = map[string]string{}
		}
		for key, r := range members {
			if key == plain {
				out[key] = ""
				continue
			}
			sum := sha256.Sum256([]byte(r.Schema + "\x00" + r.Name + "\x00" + r.Signature))
			out[key] = "~" + hex.EncodeToString(sum[:3])
		}
	}
	return out
}

// AddPathSuffix inserts a PathClashes suffix before the .sql extension.
func AddPathSuffix(relPath, suffix string) string {
	if suffix == "" {
		return relPath
	}
	return strings.TrimSuffix(relPath, ".sql") + suffix + ".sql"
}

// TrimPathSuffix removes a PathClashes suffix from a file name without extension.
func TrimPathSuffix(baseName string) string {
	return reClashSuffix.ReplaceAllString(baseName, "")
}

func clashGroup(r ObjectRef) string {
	name := sanitizeSegment(r.Name, true)
	switch r.Type {
	case TypeTrigger:
		name = triggerFileName(r, true)
	case TypeFunction, TypeProcedure:
		name += "__" + sanitizeSignature(r.Signature, true)
	}
	return strings.Join([]string{r.Database, sanitizeSegment(r.Schema, true), string(r.Type), name}, "/")
}

func mayClash(r ObjectRef) bool {
	if unusualSegment(r.Schema) || unusualSegment(r.Name) {
		return true
	}
	switch r.Type {
	case TypeTrigger:
		// a__b + c and a + b__c both read a__b__c.
		return unusualSegment(r.Signature) || strings.Contains(r.Name, "__") || strings.Contains(r.Signature, "__") ||
			strings.HasPrefix(r.Name, "_") || strings.HasSuffix(r.Signature, "_")
	case TypeFunction, TypeProcedure:
		for i := 0; i < len(r.Signature); i++ {
			if c := r.Signature[i]; c >= 'A' && c <= 'Z' || c >= 0x80 {
				return true
			}
		}
	}
	return false
}

// unusualSegment reports whether sanitizeSegment(s, true) could differ from s.
func unusualSegment(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 'A' && c <= 'Z', c >= 0x80, c < 0x20:
			return true
		case c == '<', c == '>', c == ':', c == '"', c == '/', c == '\\', c == '|', c == '?', c == '*':
			return true
		}
	}
	first, last := s[0], s[len(s)-1]
	return first == ' ' || first == '.' || last == ' ' || last == '.'
}

func hasUpper(r ObjectRef) bool {
	return r.Schema != strings.ToLower(r.Schema) || r.Name != strings.ToLower(r.Name) || r.Signature != strings.ToLower(r.Signature)
}
