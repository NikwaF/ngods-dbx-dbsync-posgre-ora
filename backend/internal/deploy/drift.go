package deploy

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/state"
)

// DriftKind describes how a local Git file diverges from the last synced DB snapshot.
type DriftKind string

const (
	DriftAdded    DriftKind = "added"
	DriftModified DriftKind = "modified"
	DriftDeleted  DriftKind = "deleted"
)

// DriftItem represents one local-vs-DB divergence candidate for 2-Way Deploy.
type DriftItem struct {
	Key          string         `json:"key"`
	Path         string         `json:"path"`
	Database     string         `json:"database,omitempty"`
	Schema       string         `json:"schema"`
	Type         ddl.ObjectType `json:"type"`
	Name         string         `json:"name"`
	Kind         DriftKind      `json:"kind"`
	ExpectedHash string         `json:"expectedHash,omitempty"`
	LocalHash    string         `json:"localHash,omitempty"`
	Reason       string         `json:"reason,omitempty"`
}

// DriftReport summarizes all local Git → DB drift items detected for a workspace.
type DriftReport struct {
	WorkspaceID   string      `json:"workspaceId"`
	TotalTracked  int         `json:"totalTracked"`
	AddedCount    int         `json:"addedCount"`
	ModifiedCount int         `json:"modifiedCount"`
	DeletedCount  int         `json:"deletedCount"`
	Items         []DriftItem `json:"items"`
	DurationMs    int64       `json:"durationMs"`
}

var validObjectTypes = map[ddl.ObjectType]bool{
	ddl.TypeTable:            true,
	ddl.TypeView:             true,
	ddl.TypeMaterializedView: true,
	ddl.TypeIndex:            true,
	ddl.TypeTrigger:          true,
	ddl.TypeProcedure:        true,
	ddl.TypeFunction:         true,
	ddl.TypePackage:          true,
	ddl.TypePackageBody:      true,
	ddl.TypeSequence:         true,
	ddl.TypeType:             true,
}

// DetectDrift scans the local repository working tree and compares normalized SHA-256 hashes
// against the persisted DB sync state to detect added, modified, and deleted objects.
func DetectDrift(ws config.WorkspaceMapping, cfg config.TeamConfig, st *state.WorkspaceState) (*DriftReport, error) {
	start := time.Now()
	report := &DriftReport{
		WorkspaceID:  ws.ID,
		TotalTracked: len(st.Objects),
		Items:        []DriftItem{},
	}

	tracked := make([]state.TrackedObject, 0, len(st.Objects))
	trackedPaths := make(map[string]struct{}, len(st.Objects))
	for _, obj := range st.Objects {
		if obj.RelativePath == "" {
			continue
		}
		normRel := filepath.ToSlash(obj.RelativePath)
		trackedPaths[strings.ToLower(normRel)] = struct{}{}
		if !cfg.AllowsSchemaInDB(obj.Ref.Database, obj.Ref.Schema) ||
			!cfg.AllowsObjectType(string(obj.Ref.Type)) ||
			!cfg.AllowsObjectName(obj.Ref.Name) {
			continue
		}
		tracked = append(tracked, obj)
	}

	// 1. Check tracked objects in parallel for local modifications or deletions.
	var mu sync.Mutex
	if len(tracked) > 0 {
		workers := 8
		if len(tracked) < workers {
			workers = len(tracked)
		}
		jobs := make(chan state.TrackedObject, workers*2)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for obj := range jobs {
					absPath := ddl.AbsolutePath(ws.RepoPath, obj.RelativePath)
					data, err := os.ReadFile(absPath)
					if err != nil {
						if os.IsNotExist(err) {
							mu.Lock()
							report.Items = append(report.Items, DriftItem{
								Key:          obj.Key,
								Path:         filepath.ToSlash(obj.RelativePath),
								Database:     obj.Ref.Database,
								Schema:       obj.Ref.Schema,
								Type:         obj.Ref.Type,
								Name:         obj.Ref.Name,
								Kind:         DriftDeleted,
								ExpectedHash: obj.ContentHash,
								Reason:       "Local file deleted (object still tracked in DB state)",
							})
							mu.Unlock()
						}
						continue
					}
					norm := ddl.NormalizeDDL(string(data), cfg.Dialect, obj.Ref.Type, cfg.Normalization)
					localHash := ddl.HashDDL(norm)
					if localHash != obj.ContentHash {
						mu.Lock()
						report.Items = append(report.Items, DriftItem{
							Key:          obj.Key,
							Path:         filepath.ToSlash(obj.RelativePath),
							Database:     obj.Ref.Database,
							Schema:       obj.Ref.Schema,
							Type:         obj.Ref.Type,
							Name:         obj.Ref.Name,
							Kind:         DriftModified,
							ExpectedHash: obj.ContentHash,
							LocalHash:    localHash,
							Reason:       "Local SQL differs from last synced DB snapshot",
						})
						mu.Unlock()
					}
				}
			}()
		}
		for _, obj := range tracked {
			jobs <- obj
		}
		close(jobs)
		wg.Wait()
	}

	// 2. Discover new .sql files inside the repo scope not yet tracked in DB state.
	rootDir := cfg.RootDir(ws.RepoPath)
	basePrefix := strings.Trim(strings.ReplaceAll(cfg.BaseDir, "\\", "/"), "/")
	multiDB := cfg.MultiDatabase()
	if info, err := os.Stat(rootDir); err == nil && info.IsDir() {
		_ = filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			name := d.Name()
			if d.IsDir() {
				if name == ".git" || name == "migrations" || strings.HasPrefix(name, ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(name), ".sql") {
				return nil
			}
			relFromRepo, rerr := filepath.Rel(ws.RepoPath, p)
			if rerr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(relFromRepo)
			if _, exists := trackedPaths[strings.ToLower(relSlash)]; exists {
				return nil
			}
			ref, ok := parseObjectRefFromPath(relSlash, basePrefix, multiDB, ws.DefaultDatabase)
			if !ok {
				return nil
			}
			if cfg.Dialect != config.DialectOracle && ref.Database != "" && !cfg.AllowsDatabase(ref.Database) {
				return nil
			}
			if !cfg.AllowsSchemaInDB(ref.Database, ref.Schema) ||
				!cfg.AllowsObjectType(string(ref.Type)) ||
				!cfg.AllowsObjectName(ref.Name) {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			norm := ddl.NormalizeDDL(string(data), cfg.Dialect, ref.Type, cfg.Normalization)
			localHash := ddl.HashDDL(norm)
			report.Items = append(report.Items, DriftItem{
				Key:       ref.Key(),
				Path:      relSlash,
				Database:  ref.Database,
				Schema:    ref.Schema,
				Type:      ref.Type,
				Name:      ref.Name,
				Kind:      DriftAdded,
				LocalHash: localHash,
				Reason:    "New SQL file in repo not yet tracked in DB state",
			})
			return nil
		})
	}

	sort.Slice(report.Items, func(i, j int) bool {
		ri, rj := kindRank(report.Items[i].Kind), kindRank(report.Items[j].Kind)
		if ri != rj {
			return ri < rj
		}
		return report.Items[i].Path < report.Items[j].Path
	})

	for _, it := range report.Items {
		switch it.Kind {
		case DriftAdded:
			report.AddedCount++
		case DriftModified:
			report.ModifiedCount++
		case DriftDeleted:
			report.DeletedCount++
		}
	}
	report.DurationMs = time.Since(start).Milliseconds()
	return report, nil
}

func kindRank(k DriftKind) int {
	switch k {
	case DriftModified:
		return 0
	case DriftAdded:
		return 1
	case DriftDeleted:
		return 2
	default:
		return 3
	}
}

func parseObjectRefFromPath(relSlash, basePrefix string, multiDB bool, defaultDB string) (ddl.ObjectRef, bool) {
	trimmed := relSlash
	if basePrefix != "" {
		prefix := basePrefix + "/"
		if !strings.HasPrefix(strings.ToLower(trimmed), strings.ToLower(prefix)) {
			return ddl.ObjectRef{}, false
		}
		trimmed = trimmed[len(prefix):]
	}
	parts := strings.Split(trimmed, "/")
	var db, schema, typeStr, fileName string
	if multiDB {
		if len(parts) != 4 {
			return ddl.ObjectRef{}, false
		}
		db, schema, typeStr, fileName = parts[0], parts[1], parts[2], parts[3]
	} else {
		if len(parts) == 3 {
			db, schema, typeStr, fileName = defaultDB, parts[0], parts[1], parts[2]
		} else if len(parts) == 4 {
			db, schema, typeStr, fileName = parts[0], parts[1], parts[2], parts[3]
		} else {
			return ddl.ObjectRef{}, false
		}
	}
	objType := ddl.ObjectType(strings.ToLower(typeStr))
	if !validObjectTypes[objType] {
		return ddl.ObjectRef{}, false
	}
	baseName := strings.TrimSuffix(fileName, filepath.Ext(fileName))
	if baseName == "" {
		return ddl.ObjectRef{}, false
	}
	// Strip overload suffix if present (func__int4_text -> func).
	if idx := strings.Index(baseName, "__"); idx > 0 {
		baseName = baseName[:idx]
	}
	return ddl.ObjectRef{
		Database: db,
		Schema:   schema,
		Type:     objType,
		Name:     baseName,
	}, true
}

// ExportMigrationFile writes a generated SQL deploy script atomically under <repoPath>/migrations/.
func ExportMigrationFile(repoPath, slug, sqlContent string) (string, string, error) {
	cleanSlug := sanitizeSlug(slug)
	ts := time.Now().Format("20060102_150405")
	fileName := fmt.Sprintf("%s_%s.sql", ts, cleanSlug)
	relPath := "migrations/" + fileName
	absDir := filepath.Join(repoPath, "migrations")
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return "", "", fmt.Errorf("create migrations dir: %w", err)
	}
	absPath := filepath.Join(absDir, fileName)
	tmp := absPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(sqlContent), 0o644); err != nil {
		return "", "", fmt.Errorf("write migration temp file: %w", err)
	}
	if err := os.Rename(tmp, absPath); err != nil {
		return "", "", fmt.Errorf("rename migration file: %w", err)
	}
	return relPath, absPath, nil
}

func sanitizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "deploy"
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else if c == ' ' || c == '/' || c == '.' {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		return "deploy"
	}
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}
