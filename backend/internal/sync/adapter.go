package sync

import (
	"fmt"
	"strings"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
)

// QueryStep describes one read-only SQL statement that can be run via DBX Host API
// (window.dbxPlugin.queryData) or via a direct Go driver fallback.
type QueryStep struct {
	ID       string `json:"id"`
	Purpose  string `json:"purpose"` // "databases", "schemas", "fingerprints", "tables", "columns", "constraints", "comments", "views", "matviews", "indexes", "triggers", "routines", "sequences", "types", "all_source", "ddl_metadata"
	SQL      string `json:"sql"`
	Database string `json:"database,omitempty"`
	Schema   string `json:"schema,omitempty"`
	MaxRows  int    `json:"maxRows,omitempty"`
}

// QueryResult is the generic tabular result returned from Host API or a direct driver.
type QueryResult struct {
	StepID    string   `json:"stepId"`
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// DialectPlanner generates batched read-only SQL plans and parses rows into SchemaObjects.
type DialectPlanner interface {
	Dialect() string
	ListDatabasesQuery() *QueryStep
	ListSchemasQuery(database string) QueryStep
	BuildFingerprintQuery(cfg config.TeamConfig, database string, schemas []string) *QueryStep
	BuildCatalogPlan(cfg config.TeamConfig, database string, schemas []string, changedRefs []ddl.ObjectRef) []QueryStep
	BuildTargetedPlan(cfg config.TeamConfig, database string, parsed ddl.ParsedDDL) []QueryStep
	ParseFingerprints(database string, result QueryResult) ([]ddl.ObjectFingerprint, error)
	ParseObjects(cfg config.TeamConfig, database string, results []QueryResult) ([]ddl.SchemaObject, bool, error)
}

// MultiFingerprintPlanner is an optional extension allowing dialects like PostgreSQL
// to emit lightweight per-type MD5 fingerprint queries (avoids re-scanning large UNIONs on pagination).
type MultiFingerprintPlanner interface {
	BuildFingerprintSteps(cfg config.TeamConfig, database string, schemas []string) []QueryStep
}

// VerifyExistsPlanner is an optional extension for verifying a single dropped object
// in <200ms without triggering a full catalog reconcile.
type VerifyExistsPlanner interface {
	BuildVerifyExistsQuery(database string, ref ddl.ObjectRef) *QueryStep
}

// NewPlanner returns the DialectPlanner for postgres or oracle.
func NewPlanner(dialect string) (DialectPlanner, error) {
	switch strings.ToLower(strings.TrimSpace(dialect)) {
	case config.DialectPostgres, "pg", "postgresql":
		return &PostgresPlanner{}, nil
	case config.DialectOracle, "ora":
		return &OraclePlanner{}, nil
	default:
		return nil, fmt.Errorf("unsupported dialect: %s", dialect)
	}
}

func sqlQuoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func sqlInList(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = sqlQuoteLiteral(v)
	}
	return strings.Join(quoted, ", ")
}

func cellString(row []any, idx int) string {
	if idx < 0 || idx >= len(row) || row[idx] == nil {
		return ""
	}
	switch v := row[idx].(type) {
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(v)
	}
}

func cellBool(row []any, idx int) bool {
	s := strings.ToLower(strings.TrimSpace(cellString(row, idx)))
	return s == "true" || s == "t" || s == "1" || s == "yes" || s == "y"
}

func cellInt(row []any, idx int) int {
	if idx < 0 || idx >= len(row) || row[idx] == nil {
		return 0
	}
	switch v := row[idx].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		var n int
		_, _ = fmt.Sscanf(fmt.Sprint(v), "%d", &n)
		return n
	}
}
