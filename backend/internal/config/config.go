package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	ConfigFileName = ".dbsync.json"
	CurrentVersion = 1

	DialectPostgres = "postgres"
	DialectOracle   = "oracle"
)

// Default object types tracked when objects.types is omitted.
var DefaultObjectTypes = []string{
	"tables",
	"views",
	"materialized_views",
	"indexes",
	"triggers",
	"procedures",
	"functions",
	"packages",
	"package_bodies",
	"sequences",
	"types",
}

// Default system schemas excluded per dialect.
var DefaultExcludedSchemas = map[string][]string{
	DialectPostgres: {
		"pg_catalog",
		"information_schema",
		"pg_toast",
		"pg_temp_*",
		"pg_toast_temp_*",
	},
	DialectOracle: {
		"SYS",
		"SYSTEM",
		"OUTLN",
		"XDB",
		"CTXSYS",
		"MDSYS",
		"ORDSYS",
		"ORDDATA",
		"OLAPSYS",
		"WMSYS",
		"APEX_*",
		"FLOWS_*",
		"ANONYMOUS",
		"DBSNMP",
		"GSMADMIN_INTERNAL",
		"LBACSYS",
		"OJVMSYS",
		"AUDSYS",
		"DVSYS",
		"GGSYS",
		"APPQOSSYS",
		"REMOTE_SCHEDULER_AGENT",
		"SYSBACKUP",
		"SYSDG",
		"SYSKM",
		"SYSRAC",
		"SYS$UMF",
	},
}

// TeamConfig represents .dbsync.json committed to the Git repository.
type TeamConfig struct {
	Version         int                    `json:"version"`
	Dialect         string                 `json:"dialect"`
	BaseDir         string                 `json:"baseDir,omitempty"`
	Databases       []string               `json:"databases,omitempty"`
	DatabaseSchemas map[string][]string    `json:"databaseSchemas,omitempty"`
	Schemas         FilterRule             `json:"schemas"`
	Objects         ObjectFilter           `json:"objects"`
	Normalization   NormalizationConfig    `json:"normalization"`
	BranchGuards    map[string]BranchGuard `json:"branchGuards,omitempty"`
	Lockfile        *bool                  `json:"lockfile,omitempty"`
}

// LockfileEnabled reports whether committed .dbsync.lock sharing is enabled (default: true).
func (c *TeamConfig) LockfileEnabled() bool {
	return c.Lockfile == nil || *c.Lockfile
}

// FilterRule holds include/exclude glob patterns.
type FilterRule struct {
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// ObjectFilter selects object types and object name patterns.
type ObjectFilter struct {
	Types           []string `json:"types,omitempty"`
	IncludePatterns []string `json:"includePatterns,omitempty"`
	ExcludePatterns []string `json:"excludePatterns,omitempty"`
	IncludeImplicit bool     `json:"includeImplicitIndexes,omitempty"`
}

// NormalizationConfig controls portable DDL cleanup.
type NormalizationConfig struct {
	StripTablespace bool   `json:"stripTablespace"`
	StripStorage    bool   `json:"stripStorage"`
	StripOwner      bool   `json:"stripOwner"`
	LineEnding      string `json:"lineEnding"` // "lf" or "crlf"
}

// BranchGuard blocks or warns when pushing/committing from an env to protected branches.
type BranchGuard struct {
	BlockedBranches []string `json:"blockedBranches,omitempty"`
	WarnOnly        bool     `json:"warnOnly,omitempty"`
}

// WorkspaceMapping is local-only config stored in DBX_PLUGIN_DATA_DIR (never committed).
type WorkspaceMapping struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ConnectionID    string `json:"connectionId"`
	Dialect         string `json:"dialect"`
	RepoPath        string `json:"repoPath"`
	Environment     string `json:"environment"` // "dev", "staging", "prod", or custom
	DefaultDatabase string `json:"defaultDatabase,omitempty"`
	PollingEnabled  bool   `json:"pollingEnabled"`
	PollingSeconds  int    `json:"pollingSeconds"`
	UseDirectConn   bool   `json:"useDirectConn"`
}

// DefaultTeamConfig returns a sensible portable default config for a dialect.
func DefaultTeamConfig(dialect string) TeamConfig {
	d := normalizeDialect(dialect)
	excluded := append([]string(nil), DefaultExcludedSchemas[d]...)
	return TeamConfig{
		Version: CurrentVersion,
		Dialect: d,
		Schemas: FilterRule{
			Exclude: excluded,
		},
		Objects: ObjectFilter{
			Types:           append([]string(nil), DefaultObjectTypes...),
			ExcludePatterns: []string{},
		},
		Normalization: NormalizationConfig{
			StripTablespace: true,
			StripStorage:    true,
			StripOwner:      true,
			LineEnding:      "lf",
		},
		BranchGuards: map[string]BranchGuard{
			"dev": {
				BlockedBranches: []string{"main", "master", "prod", "production"},
			},
			"staging": {
				BlockedBranches: []string{"prod", "production"},
			},
		},
	}
}

func normalizeDialect(dialect string) string {
	d := strings.ToLower(strings.TrimSpace(dialect))
	switch d {
	case "pg", "postgresql", "postgres":
		return DialectPostgres
	case "ora", "oracle":
		return DialectOracle
	default:
		return d
	}
}

// CleanRepoPath strips whitespace and accidental surrounding quotes (e.g., Windows "Copy as path").
func CleanRepoPath(p string) string {
	s := strings.TrimSpace(p)
	for len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// LoadTeamConfig reads <repoPath>/.dbsync.json or returns defaults when absent.
func LoadTeamConfig(repoPath string, fallbackDialect string) (TeamConfig, bool, error) {
	p := filepath.Join(CleanRepoPath(repoPath), ConfigFileName)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultTeamConfig(fallbackDialect), false, nil
		}
		return TeamConfig{}, false, fmt.Errorf("read %s: %w", p, err)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	cfg := DefaultTeamConfig(fallbackDialect)
	if err := json.Unmarshal(data, &cfg); err != nil {
		return TeamConfig{}, true, fmt.Errorf("parse %s: %w", p, err)
	}
	cfg.ApplyDefaults(fallbackDialect)
	if err := cfg.Validate(); err != nil {
		return TeamConfig{}, true, fmt.Errorf("invalid %s: %w", p, err)
	}
	return cfg, true, nil
}

// SaveTeamConfig writes <repoPath>/.dbsync.json atomically.
func SaveTeamConfig(repoPath string, cfg TeamConfig) error {
	repoPath = CleanRepoPath(repoPath)
	cfg.ApplyDefaults(cfg.Dialect)
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(repoPath, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	target := filepath.Join(repoPath, ConfigFileName)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func (c *TeamConfig) ApplyDefaults(fallbackDialect string) {
	if c.Version == 0 {
		c.Version = CurrentVersion
	}
	if c.Dialect == "" {
		c.Dialect = normalizeDialect(fallbackDialect)
	} else {
		c.Dialect = normalizeDialect(c.Dialect)
	}
	c.BaseDir = strings.Trim(strings.ReplaceAll(strings.TrimSpace(c.BaseDir), "\\", "/"), "/")
	if len(c.Objects.Types) == 0 {
		c.Objects.Types = append([]string(nil), DefaultObjectTypes...)
	}
	if c.Normalization.LineEnding == "" {
		c.Normalization.LineEnding = "lf"
	} else {
		c.Normalization.LineEnding = strings.ToLower(c.Normalization.LineEnding)
	}
}

func (c *TeamConfig) Validate() error {
	if c.Dialect != DialectPostgres && c.Dialect != DialectOracle {
		return fmt.Errorf("unsupported dialect %q (expected postgres or oracle)", c.Dialect)
	}
	if c.BaseDir != "" && (strings.HasPrefix(c.BaseDir, "/") || strings.Contains(c.BaseDir, "..")) {
		return fmt.Errorf("baseDir %q must be a safe relative path", c.BaseDir)
	}
	if c.Normalization.LineEnding != "lf" && c.Normalization.LineEnding != "crlf" {
		return fmt.Errorf("lineEnding %q must be lf or crlf", c.Normalization.LineEnding)
	}
	return nil
}

// MultiDatabase returns true when more than one database is explicitly configured (PostgreSQL).
func (c *TeamConfig) MultiDatabase() bool {
	return c.Dialect == DialectPostgres && len(c.Databases) > 1
}

// AllowsDatabase checks whether a database name passes the database whitelist.
func (c *TeamConfig) AllowsDatabase(db string) bool {
	if len(c.Databases) == 0 {
		return true
	}
	for _, allowed := range c.Databases {
		if matchPattern(allowed, db, c.Dialect == DialectOracle) {
			return true
		}
	}
	return false
}

// AllowsSchemaInDB checks per-database schema whitelist first (databaseSchemas[db]),
// then falls back to global schemas.include/exclude rules.
func (c *TeamConfig) AllowsSchemaInDB(database, schema string) bool {
	caseInsensitive := c.Dialect == DialectOracle
	if len(c.DatabaseSchemas) > 0 && database != "" {
		var dbInclude []string
		foundKey := false
		for k, v := range c.DatabaseSchemas {
			if matchPattern(k, database, true) {
				dbInclude = v
				foundKey = true
				break
			}
		}
		if foundKey && len(dbInclude) > 0 {
			matched := false
			for _, pat := range dbInclude {
				if matchPattern(pat, schema, caseInsensitive) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
			for _, pat := range c.Schemas.Exclude {
				if matchPattern(pat, schema, caseInsensitive) {
					return false
				}
			}
			return true
		}
	}
	return c.AllowsSchema(schema)
}

// AllowsSchema checks whether a schema passes include/exclude rules and default system exclusions.
func (c *TeamConfig) AllowsSchema(schema string) bool {
	caseInsensitive := c.Dialect == DialectOracle
	if len(c.Schemas.Include) > 0 {
		matched := false
		for _, pat := range c.Schemas.Include {
			if matchPattern(pat, schema, caseInsensitive) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, pat := range c.Schemas.Exclude {
		if matchPattern(pat, schema, caseInsensitive) {
			return false
		}
	}
	return true
}

// AllowsObjectType checks whether a folder object type (e.g. "tables", "procedures") is enabled.
func (c *TeamConfig) AllowsObjectType(objType string) bool {
	t := strings.ToLower(strings.TrimSpace(objType))
	for _, allowed := range c.Objects.Types {
		if strings.ToLower(strings.TrimSpace(allowed)) == t {
			return true
		}
	}
	return false
}

// AllowsObjectName checks include/exclude glob patterns against an object name.
func (c *TeamConfig) AllowsObjectName(name string) bool {
	caseInsensitive := c.Dialect == DialectOracle
	if len(c.Objects.IncludePatterns) > 0 {
		matched := false
		for _, pat := range c.Objects.IncludePatterns {
			if matchPattern(pat, name, caseInsensitive) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, pat := range c.Objects.ExcludePatterns {
		if matchPattern(pat, name, caseInsensitive) {
			return false
		}
	}
	return true
}

// CheckBranchGuard reports whether the current branch is blocked/warned for an environment.
func (c *TeamConfig) CheckBranchGuard(env string, branch string) (blocked bool, warnOnly bool, matchedPattern string) {
	if env == "" || branch == "" || len(c.BranchGuards) == 0 {
		return false, false, ""
	}
	guard, ok := c.BranchGuards[strings.ToLower(strings.TrimSpace(env))]
	if !ok {
		return false, false, ""
	}
	for _, pat := range guard.BlockedBranches {
		if matchPattern(pat, branch, true) {
			return true, guard.WarnOnly, pat
		}
	}
	return false, false, ""
}

// RootDir returns the effective directory containing synced schema folders.
func (c *TeamConfig) RootDir(repoPath string) string {
	if c.BaseDir == "" {
		return repoPath
	}
	return filepath.Join(repoPath, filepath.FromSlash(c.BaseDir))
}

func matchPattern(pattern, value string, caseInsensitive bool) bool {
	p := strings.TrimSpace(pattern)
	v := strings.TrimSpace(value)
	if caseInsensitive {
		p = strings.ToLower(p)
		v = strings.ToLower(v)
	}
	ok, err := path.Match(p, v)
	if err != nil {
		return p == v
	}
	return ok
}
