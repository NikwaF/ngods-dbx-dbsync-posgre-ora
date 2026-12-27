package ddl

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"

	"github.com/ngods/dbsync-dbx/internal/config"
)

var (
	// PostgreSQL noise patterns
	rePGOwner          = regexp.MustCompile(`(?im)^ALTER\s+(?:TABLE|VIEW|MATERIALIZED\s+VIEW|INDEX|SEQUENCE|FUNCTION|PROCEDURE|TYPE|AGGREGATE)\s+[^\n;]+?\s+OWNER\s+TO\s+[^\n;]+;\s*\n?`)
	rePGTablespaceLine = regexp.MustCompile(`(?im)^SET\s+default_tablespace\s*=\s*[^\n;]+;\s*\n?`)
	rePGInlineTS       = regexp.MustCompile(`(?i)\s+TABLESPACE\s+(?:"[^"]+"|[A-Za-z0-9_$.]+)`)

	// Oracle DBMS_METADATA noise patterns
	reOraEditionable = regexp.MustCompile(`(?i)\b(CREATE\s+(?:OR\s+REPLACE\s+)?)(?:NON)?EDITIONABLE\s+`)
	reOraSegment     = regexp.MustCompile(`(?is)\s+SEGMENT\s+CREATION\s+(?:IMMEDIATE|DEFERRED)\b`)
	reOraStorage     = regexp.MustCompile(`(?is)\s+STORAGE\s*\((?:[^()]|\([^()]*\))*\)`)
	reOraTablespace  = regexp.MustCompile(`(?i)\s+TABLESPACE\s+(?:"[^"]+"|[A-Za-z0-9_#$]+)`)
	reOraPhysical    = regexp.MustCompile(`(?i)\s+(?:PCTFREE|PCTUSED|INITRANS|MAXTRANS)\s+\d+`)
	reOraLogging     = regexp.MustCompile(`(?i)\s+(?:NOCOMPRESS|COMPRESS(?:\s+BASIC|\s+FOR\s+(?:ALL\s+OPERATIONS|DIRECT_LOAD\s+OPERATIONS|OLTP|(?:QUERY|ARCHIVE)(?:\s+(?:LOW|HIGH))?))?|LOGGING|NOLOGGING|BUFFER_POOL\s+[A-Z0-9_]+|FLASH_CACHE\s+[A-Z0-9_]+|CELL_FLASH_CACHE\s+[A-Z0-9_]+)\b`)
	reOraCollate     = regexp.MustCompile(`(?i)\s+DEFAULT\s+COLLATION\s+"[^"]+"`)
	reOraTrailingWS  = regexp.MustCompile(`[ \t]+\n`)
	reMultiBlank     = regexp.MustCompile(`\n{3,}`)
)

// NormalizeDDL cleans environment-specific noise while preserving routine body indentation.
func NormalizeDDL(raw string, dialect string, objType ObjectType, norm config.NormalizationConfig) string {
	// Always start with LF internally.
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")

	isRoutineBody := objType == TypeProcedure || objType == TypeFunction ||
		objType == TypePackage || objType == TypePackageBody || objType == TypeTrigger

	switch dialect {
	case config.DialectPostgres:
		if norm.StripOwner {
			s = rePGOwner.ReplaceAllString(s, "")
		}
		if norm.StripTablespace && !isRoutineBody {
			s = rePGTablespaceLine.ReplaceAllString(s, "")
			s = stripPhysicalAttributes(s, objType, func(clause string) string {
				return rePGInlineTS.ReplaceAllString(clause, "")
			})
		}
	case config.DialectOracle:
		s = reOraEditionable.ReplaceAllString(s, "$1")
		if !isRoutineBody {
			s = reOraCollate.ReplaceAllString(s, "")
			if norm.StripStorage || norm.StripTablespace {
				s = stripPhysicalAttributes(s, objType, func(clause string) string {
					if norm.StripStorage {
						clause = reOraSegment.ReplaceAllString(clause, "")
						clause = reOraStorage.ReplaceAllString(clause, "")
						clause = reOraPhysical.ReplaceAllString(clause, "")
						clause = reOraLogging.ReplaceAllString(clause, "")
					}
					if norm.StripTablespace {
						clause = reOraTablespace.ReplaceAllString(clause, "")
					}
					return clause
				})
			}
		}
	}

	// Trim trailing whitespace on lines without touching leading indentation.
	s = reOraTrailingWS.ReplaceAllString(s, "\n")
	s = reMultiBlank.ReplaceAllString(s, "\n\n")
	s = strings.TrimSpace(s)
	if s != "" {
		s += "\n"
	}

	if norm.LineEnding == "crlf" {
		s = strings.ReplaceAll(s, "\n", "\r\n")
	}
	return s
}

// HashDDL computes a canonical SHA-256 hex digest (always over LF-normalized content).
func HashDDL(content string) string {
	lf := strings.ReplaceAll(content, "\r\n", "\n")
	sum := sha256.Sum256([]byte(lf))
	return hex.EncodeToString(sum[:])
}

// GitBlobSHA1 computes the exact Git object blob SHA-1 OID over LF-normalized content
// so staged attribution can compare against `git ls-files --stage -z` in milliseconds.
func GitBlobSHA1(content string) string {
	lf := strings.ReplaceAll(content, "\r\n", "\n")
	h := sha1.New()
	h.Write([]byte("blob "))
	h.Write([]byte(strconv.Itoa(len(lf))))
	h.Write([]byte{0})
	h.Write([]byte(lf))
	return hex.EncodeToString(h.Sum(nil))
}
