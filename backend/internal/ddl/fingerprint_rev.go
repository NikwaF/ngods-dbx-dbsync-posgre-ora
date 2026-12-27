package ddl

import "strings"

// FingerprintRev marks fingerprints of objects whose generated DDL changed in v0.1.30 (storage
// clause stripping, CHAR lengths). An unmarked fingerprint from an older state file or
// .dbsync.lock no longer matches, so each affected object is fetched exactly once more.
const FingerprintRev = "|r2"

// OracleFingerprint adds FingerprintRev for the Oracle types affected by it. PL/SQL sources,
// which are by far the most expensive to fetch, were never affected.
func OracleFingerprint(t ObjectType, fp string) string {
	switch t {
	case TypeTable, TypeView, TypeMaterializedView, TypeIndex, TypeType:
		return fp + FingerprintRev
	}
	return fp
}

// NewerFingerprint reports whether a carries FingerprintRev and b does not.
func NewerFingerprint(a, b string) bool {
	return strings.HasSuffix(a, FingerprintRev) && !strings.HasSuffix(b, FingerprintRev)
}
