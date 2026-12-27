package deploy

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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
	Signature    string         `json:"signature,omitempty"` // routine arguments, or the table of a PG trigger
	Kind         DriftKind      `json:"kind"`
	ExpectedHash string         `json:"expectedHash,omitempty"`
	LocalHash    string         `json:"localHash,omitempty"`
	SnapshotOID  string         `json:"snapshotOid,omitempty"` // Git blob id of the last synced DB snapshot
	Reason       string         `json:"reason,omitempty"`
	Replaceable  bool           `json:"replaceable,omitempty"`
	DeployOrder  int            `json:"deployOrder,omitempty"`
	Phase        string         `json:"phase,omitempty"`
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
	ScanMode      string      `json:"scanMode,omitempty"`  // "git-fast" | "git-backfill" | "full-disk"
	FilesRead     int         `json:"filesRead,omitempty"` // actual disk reads performed
}

// GitDriftInput supplies a parallel Git index + status snapshot to skip reading unchanged files.
type GitDriftInput struct {
	IndexOIDs      map[string]string
	DirtyPaths     map[string]bool
	UntrackedPaths []string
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
	rep, _, err := DetectDriftWithGit(ws, cfg, st, nil)
	return rep, err
}

// DetectDriftWithGit accelerates drift detection ~100x on large repos using Git index OIDs
// and dirty status: clean files whose GitBlobSHA1 matches the index are verified in O(1) memory
// without touching disk; legacy entries without GitBlobSHA1 are auto-backfilled on the first scan.
func DetectDriftWithGit(
	ws config.WorkspaceMapping,
	cfg config.TeamConfig,
	st *state.WorkspaceState,
	gitIn *GitDriftInput,
) (*DriftReport, bool, error) {
	start := time.Now()
	report := &DriftReport{
		WorkspaceID:  ws.ID,
		TotalTracked: len(st.Objects),
		Items:        []DriftItem{},
		ScanMode:     "full-disk",
	}

	var lowerOIDs map[string]string
	var lowerDirty map[string]bool
	useGit := gitIn != nil
	if useGit {
		report.ScanMode = "git-fast"
		lowerOIDs = make(map[string]string, len(gitIn.IndexOIDs))
		for p, oid := range gitIn.IndexOIDs {
			lowerOIDs[strings.ToLower(filepath.ToSlash(p))] = oid
		}
		lowerDirty = make(map[string]bool, len(gitIn.DirtyPaths))
		for p := range gitIn.DirtyPaths {
			lowerDirty[strings.ToLower(filepath.ToSlash(p))] = true
		}
	}

	type checkJob struct {
		obj       state.TrackedObject
		indexOID  string
		canStamp  bool // true if clean in git status & present in index
	}

	trackedPaths := make(map[string]struct{}, len(st.Objects))
	jobsList := make([]checkJob, 0, 256)
	for _, obj := range st.Objects {
		if obj.RelativePath == "" {
			continue
		}
		normRel := filepath.ToSlash(obj.RelativePath)
		lowerRel := strings.ToLower(normRel)
		trackedPaths[lowerRel] = struct{}{}
		if !cfg.AllowsSchemaInDB(obj.Ref.Database, obj.Ref.Schema) ||
			!cfg.AllowsObjectType(string(obj.Ref.Type)) ||
			!cfg.AllowsObjectName(obj.Ref.Name) {
			continue
		}
		if useGit {
			isDirty := lowerDirty[lowerRel]
			oid, inIndex := lowerOIDs[lowerRel]
			if !isDirty && inIndex && obj.GitBlobSHA1 != "" && obj.GitBlobSHA1 == oid {
				// Exact O(1) match: clean working tree matches index blob matches last synced DB state.
				continue
			}
			jobsList = append(jobsList, checkJob{
				obj:      obj,
				indexOID: oid,
				canStamp: !isDirty && inIndex && oid != "",
			})
		} else {
			jobsList = append(jobsList, checkJob{obj: obj})
		}
	}

	var filesRead int64
	var mu sync.Mutex
	backfillOIDs := map[string]string{}

	// 1. Check only candidate tracked objects in parallel (16 workers on NTFS).
	if len(jobsList) > 0 {
		workers := 16
		if len(jobsList) < workers {
			workers = len(jobsList)
		}
		jobs := make(chan checkJob, workers*2)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for job := range jobs {
					obj := job.obj
					absPath := ddl.AbsolutePath(ws.RepoPath, obj.RelativePath)
					data, err := os.ReadFile(absPath)
					atomic.AddInt64(&filesRead, 1)
					if err != nil {
						if os.IsNotExist(err) {
							mu.Lock()
							report.Items = append(report.Items, enrichItem(DriftItem{
								Key:          obj.Key,
								Path:         filepath.ToSlash(obj.RelativePath),
								Database:     obj.Ref.Database,
								Schema:       obj.Ref.Schema,
								Type:         obj.Ref.Type,
								Name:         obj.Ref.Name,
								Signature:    obj.Ref.Signature,
								Kind:         DriftDeleted,
								ExpectedHash: obj.ContentHash,
								Reason:       "Local file deleted (object still tracked in DB state)",
							}))
							mu.Unlock()
						}
						continue
					}
					rawText := string(data)
					// Fast path: Sync Now already writes normalized DDL, so raw LF SHA-256 matches
					// 99.9% of unchanged files without running NormalizeDDL regex passes.
					localHash := ddl.HashDDL(rawText)
					if localHash != obj.ContentHash {
						norm := ddl.NormalizeDDL(rawText, cfg.Dialect, obj.Ref.Type, cfg.Normalization)
						localHash = ddl.HashDDL(norm)
					}
					if localHash == obj.ContentHash {
						if job.canStamp && obj.GitBlobSHA1 != job.indexOID {
							mu.Lock()
							backfillOIDs[obj.Key] = job.indexOID
							mu.Unlock()
						}
						continue
					}
					mu.Lock()
					report.Items = append(report.Items, enrichItem(DriftItem{
						Key:          obj.Key,
						Path:         filepath.ToSlash(obj.RelativePath),
						Database:     obj.Ref.Database,
						Schema:       obj.Ref.Schema,
						Type:         obj.Ref.Type,
						Name:         obj.Ref.Name,
						Signature:    obj.Ref.Signature,
						Kind:         DriftModified,
						ExpectedHash: obj.ContentHash,
						LocalHash:    localHash,
						SnapshotOID:  obj.GitBlobSHA1,
						Reason:       "Local SQL differs from last synced DB snapshot",
					}))
					mu.Unlock()
				}
			}()
		}
		for _, job := range jobsList {
			jobs <- job
		}
		close(jobs)
		wg.Wait()
	}

	// Apply auto-backfilled GitBlobSHA1 stamps in memory so future scans skip these files in O(1).
	stateBackfilled := false
	if len(backfillOIDs) > 0 {
		for k, oid := range backfillOIDs {
			if obj, ok := st.Objects[k]; ok {
				obj.GitBlobSHA1 = oid
				st.Objects[k] = obj
				stateBackfilled = true
			}
		}
		if useGit && len(backfillOIDs) > 20 {
			report.ScanMode = "git-backfill"
		}
	}

	// 2. Discover new .sql files inside the repo scope not yet tracked in DB state.
	basePrefix := strings.Trim(strings.ReplaceAll(cfg.BaseDir, "\\", "/"), "/")
	multiDB := cfg.MultiDatabase()

	checkCandidateAdded := func(relSlash string) {
		if !strings.HasSuffix(strings.ToLower(relSlash), ".sql") {
			return
		}
		if isIgnoredRepoPath(relSlash) {
			return
		}
		if _, exists := trackedPaths[strings.ToLower(relSlash)]; exists {
			return
		}
		ref, ok := parseObjectRefFromPath(relSlash, basePrefix, multiDB, ws.DefaultDatabase, cfg.Dialect)
		if !ok {
			return
		}
		if cfg.Dialect != config.DialectOracle && ref.Database != "" && !cfg.AllowsDatabase(ref.Database) {
			return
		}
		if !cfg.AllowsSchemaInDB(ref.Database, ref.Schema) ||
			!cfg.AllowsObjectType(string(ref.Type)) ||
			!cfg.AllowsObjectName(ref.Name) {
			return
		}
		absPath := ddl.AbsolutePath(ws.RepoPath, relSlash)
		data, err := os.ReadFile(absPath)
		atomic.AddInt64(&filesRead, 1)
		if err != nil {
			return
		}
		if cfg.Dialect == config.DialectPostgres && ref.Type == ddl.TypeTrigger {
			// The statement is exact; a file name cannot tell a__b + c from a + b__c.
			if name, _, table, ok := ddl.ParsePGTrigger(string(data)); ok {
				ref.Name, ref.Signature = name, table
			}
		}
		norm := ddl.NormalizeDDL(string(data), cfg.Dialect, ref.Type, cfg.Normalization)
		localHash := ddl.HashDDL(norm)
		report.Items = append(report.Items, enrichItem(DriftItem{
			Key:       ref.Key(),
			Path:      relSlash,
			Database:  ref.Database,
			Schema:    ref.Schema,
			Type:      ref.Type,
			Name:      ref.Name,
			Signature: ref.Signature,
			Kind:      DriftAdded,
			LocalHash: localHash,
			Reason:    "New SQL file in repo not yet tracked in DB state",
		}))
	}

	if useGit {
		// In Git repos, index paths + untracked paths cover 100% of working tree files without WalkDir.
		seenCand := make(map[string]struct{}, len(gitIn.UntrackedPaths)+64)
		for p := range gitIn.IndexOIDs {
			norm := filepath.ToSlash(p)
			low := strings.ToLower(norm)
			if _, exists := trackedPaths[low]; exists {
				continue
			}
			seenCand[low] = struct{}{}
			checkCandidateAdded(norm)
		}
		for _, p := range gitIn.UntrackedPaths {
			norm := filepath.ToSlash(p)
			low := strings.ToLower(norm)
			if _, exists := trackedPaths[low]; exists {
				continue
			}
			if _, dup := seenCand[low]; dup {
				continue
			}
			seenCand[low] = struct{}{}
			checkCandidateAdded(norm)
		}
	} else {
		rootDir := cfg.RootDir(ws.RepoPath)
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
				checkCandidateAdded(filepath.ToSlash(relFromRepo))
				return nil
			})
		}
	}

	sort.Slice(report.Items, func(i, j int) bool {
		if report.Items[i].DeployOrder != report.Items[j].DeployOrder {
			return report.Items[i].DeployOrder < report.Items[j].DeployOrder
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
	report.FilesRead = int(atomic.LoadInt64(&filesRead))
	report.DurationMs = time.Since(start).Milliseconds()
	return report, stateBackfilled, nil
}

func isIgnoredRepoPath(relSlash string) bool {
	parts := strings.Split(relSlash, "/")
	for i := 0; i < len(parts)-1; i++ {
		seg := parts[i]
		if seg == ".git" || seg == "migrations" || strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func enrichItem(it DriftItem) DriftItem {
	it.DeployOrder = deployOrder(it)
	it.Replaceable = it.Kind != DriftDeleted && isReplaceableType(it.Type)
	it.Phase = deployPhaseLabel(it)
	return it
}

func deployPhaseLabel(it DriftItem) string {
	if it.Kind == DriftDeleted {
		return "7. Drops"
	}
	switch it.Type {
	case ddl.TypeType, ddl.TypeSequence:
		return "1. Types & Sequences"
	case ddl.TypeTable:
		return "2. Tables"
	case ddl.TypeIndex:
		return "3. Indexes"
	case ddl.TypeView, ddl.TypeMaterializedView:
		return "4. Views"
	case ddl.TypePackage, ddl.TypeFunction, ddl.TypeProcedure, ddl.TypePackageBody:
		return "5. Routines & Packages"
	case ddl.TypeTrigger:
		return "6. Triggers"
	default:
		return "6. Other"
	}
}

func parseObjectRefFromPath(relSlash, basePrefix string, multiDB bool, defaultDB, dialect string) (ddl.ObjectRef, bool) {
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
	signature := ""
	if dialect == config.DialectPostgres {
		baseName = ddl.TrimPathSuffix(baseName)
	}
	if idx := strings.Index(baseName, "__"); idx > 0 {
		if dialect == config.DialectPostgres && objType == ddl.TypeTrigger {
			// <table>__<trigger>
			signature, baseName = baseName[:idx], baseName[idx+2:]
		} else {
			// Strip overload suffix (func__int4_text -> func).
			baseName = baseName[:idx]
		}
	}
	return ddl.ObjectRef{
		Database:  db,
		Schema:    schema,
		Type:      objType,
		Name:      baseName,
		Signature: signature,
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
