package ddl

import "strings"

// ObjectType maps cleanly to local folder names (<schema>/<type>/<name>.sql).
type ObjectType string

const (
	TypeTable            ObjectType = "tables"
	TypeView             ObjectType = "views"
	TypeMaterializedView ObjectType = "materialized_views"
	TypeIndex            ObjectType = "indexes"
	TypeTrigger          ObjectType = "triggers"
	TypeProcedure        ObjectType = "procedures"
	TypeFunction         ObjectType = "functions"
	TypePackage          ObjectType = "packages"
	TypePackageBody      ObjectType = "package_bodies"
	TypeSequence         ObjectType = "sequences"
	TypeType             ObjectType = "types"
)

// ObjectRef uniquely identifies a database object.
type ObjectRef struct {
	Database string     `json:"database,omitempty"`
	Schema   string     `json:"schema"`
	Type     ObjectType `json:"type"`
	Name     string     `json:"name"`
	// Signature tells PG objects of the same name apart: the argument list of a routine, or the
	// table of a trigger (trigger names are only unique per table). Empty for everything else.
	Signature string `json:"signature,omitempty"`
}

// LegacyTriggerKey returns the key under which versions before 0.1.30 tracked a PG trigger,
// without its table.
func (r ObjectRef) LegacyTriggerKey() string {
	r.Signature = ""
	return r.Key()
}

// Key returns a canonical stable key for state tracking and deduplication.
func (r ObjectRef) Key() string {
	var b strings.Builder
	if r.Database != "" {
		b.WriteString(r.Database)
		b.WriteByte('.')
	}
	b.WriteString(r.Schema)
	b.WriteByte('/')
	b.WriteString(string(r.Type))
	b.WriteByte('/')
	b.WriteString(r.Name)
	if r.Signature != "" {
		b.WriteByte('(')
		b.WriteString(r.Signature)
		b.WriteByte(')')
	}
	return b.String()
}

// SchemaObject represents a fetched database object with its normalized DDL and hash.
type SchemaObject struct {
	Ref          ObjectRef `json:"ref"`
	DDL          string    `json:"ddl"`
	Fingerprint  string    `json:"fingerprint,omitempty"` // e.g. Oracle LAST_DDL_TIME or PG metadata digest
	ContentHash  string    `json:"contentHash,omitempty"` // SHA-256 hex of normalized DDL
	RelativePath string    `json:"relativePath,omitempty"`
}

// ObjectFingerprint is used for incremental sync diffing without fetching full DDL.
type ObjectFingerprint struct {
	Ref         ObjectRef `json:"ref"`
	Fingerprint string    `json:"fingerprint"`
}
