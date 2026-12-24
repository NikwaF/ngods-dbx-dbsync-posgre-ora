package sync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/fuzzy"
	"github.com/ngods/dbsync-dbx/internal/state"
)

const (
	// OriginExternal marks writes/deletes initiated by full/delta Sync Now or background polling.
	OriginExternal = "external"
	// OriginRealtime marks writes/deletes triggered by the user's own DDL executed inside DBX.
	OriginRealtime = "realtime"
)

// SyncReport summarizes changes written/deleted during a sync run.
type SyncReport struct {
	WorkspaceID   string   `json:"workspaceId"`
	Added         []string `json:"added"`
	Updated       []string `json:"updated"`
	Deleted       []string `json:"deleted"`
	Conflicts     []string `json:"conflicts,omitempty"`
	Unchanged     int      `json:"unchanged"`
	SkippedDelete bool     `json:"skippedDelete,omitempty"`
	DurationMs    int64    `json:"durationMs"`
}

type tableBuffer struct {
	mu       sync.Mutex
	results  []QueryResult
	complete bool
}

// Engine coordinates DDL normalization, SHA-256 incremental disk writes,
// Safe Delete Guard, state persistence, fuzzy index updates, and event debouncing.
type Engine struct {
	store     *state.Store
	fuzzyMu   sync.RWMutex
	indexes   map[string]*fuzzy.Index
	seenMu    sync.Mutex
	seenBuf   map[string]map[string]struct{}              // key: workspaceID + "\x00" + database
	tableBuf  map[string]*tableBuffer                     // key: workspaceID + "\x00" + database
	streamBuf map[string]*tableBuffer                     // key: workspaceID + "\x00" + database (multi-row steps like ora_all_source / ora_indexes)
	fpBuf     map[string]map[string]ddl.ObjectFingerprint // key: workspaceID + "\x00" + database -> objKey:fingerprint (preserves original case)
	dirtyMu   sync.Mutex
	dirty     map[string]bool // workspaces with unsaved in-memory state mutations
	attrDirty map[string]bool // workspaces with unsaved in-memory attribution mutations
	debouncer *Debouncer
}

func NewEngine(store *state.Store, onFlush func(workspaceID string, pending []PendingEvent)) *Engine {
	e := &Engine{
		store:     store,
		indexes:   map[string]*fuzzy.Index{},
		seenBuf:   map[string]map[string]struct{}{},
		tableBuf:  map[string]*tableBuffer{},
		streamBuf: map[string]*tableBuffer{},
		fpBuf:     map[string]map[string]ddl.ObjectFingerprint{},
		dirty:     map[string]bool{},
		attrDirty: map[string]bool{},
	}
	if onFlush != nil {
		e.debouncer = NewDebouncer(400*time.Millisecond, onFlush)
	}
	return e
}

func (e *Engine) markDirty(workspaceID string) {
	e.dirtyMu.Lock()
	e.dirty[workspaceID] = true
	e.dirtyMu.Unlock()
}

func (e *Engine) takeDirty(workspaceID string) bool {
	e.dirtyMu.Lock()
	d := e.dirty[workspaceID]
	delete(e.dirty, workspaceID)
	e.dirtyMu.Unlock()
	return d
}

func (e *Engine) markAttrDirty(workspaceID string) {
	e.dirtyMu.Lock()
	e.attrDirty[workspaceID] = true
	e.dirtyMu.Unlock()
}

func (e *Engine) takeAttrDirty(workspaceID string) bool {
	e.dirtyMu.Lock()
	d := e.attrDirty[workspaceID]
	delete(e.attrDirty, workspaceID)
	e.dirtyMu.Unlock()
	return d
}

func normalizeOrigin(origin string) string {
	if strings.EqualFold(strings.TrimSpace(origin), OriginRealtime) {
		return OriginRealtime
	}
	return OriginExternal
}

// ResetTableBuffer clears buffered table metadata chunks for a (workspaceID, database) sync session.
func (e *Engine) ResetTableBuffer(workspaceID, database string) {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	e.tableBuf[k] = &tableBuffer{complete: true}
	e.seenMu.Unlock()
}

// PushTableChunk appends a small chunk of pg_columns / pg_constraints / pg_table_comments rows.
func (e *Engine) PushTableChunk(workspaceID, database string, res QueryResult) {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	buf := e.tableBuf[k]
	if buf == nil {
		buf = &tableBuffer{complete: true}
		e.tableBuf[k] = buf
	}
	e.seenMu.Unlock()

	buf.mu.Lock()
	if res.Truncated {
		buf.complete = false
	}
	buf.results = append(buf.results, res)
	buf.mu.Unlock()
}

// TakeTableBuffer returns and clears all buffered table metadata chunks.
func (e *Engine) TakeTableBuffer(workspaceID, database string) ([]QueryResult, bool) {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	buf := e.tableBuf[k]
	delete(e.tableBuf, k)
	e.seenMu.Unlock()
	if buf == nil {
		return nil, true
	}
	buf.mu.Lock()
	defer buf.mu.Unlock()
	return buf.results, buf.complete
}

// ResetStreamBuffer clears buffered multi-row step chunks (e.g. ora_all_source, ora_indexes)
// so objects spanning multiple 180 KB RPC chunks are reassembled whole before disk write.
func (e *Engine) ResetStreamBuffer(workspaceID, database string) {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	e.streamBuf[k] = &tableBuffer{complete: true}
	e.seenMu.Unlock()
}

// PushStreamChunk appends a chunk of rows for a multi-row query step (e.g. ora_all_source, ora_indexes).
func (e *Engine) PushStreamChunk(workspaceID, database string, res QueryResult) {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	buf := e.streamBuf[k]
	if buf == nil {
		buf = &tableBuffer{complete: true}
		e.streamBuf[k] = buf
	}
	e.seenMu.Unlock()

	buf.mu.Lock()
	if res.Truncated {
		buf.complete = false
	}
	buf.results = append(buf.results, res)
	buf.mu.Unlock()
}

// TakeStreamBuffer returns and clears all buffered chunks for the current multi-row step.
func (e *Engine) TakeStreamBuffer(workspaceID, database string) ([]QueryResult, bool) {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	buf := e.streamBuf[k]
	delete(e.streamBuf, k)
	e.seenMu.Unlock()
	if buf == nil {
		return nil, true
	}
	buf.mu.Lock()
	defer buf.mu.Unlock()
	return buf.results, buf.complete
}

func seenBufKey(workspaceID, database string) string {
	return workspaceID + "\x00" + database
}

// BeginSession resets the in-memory seen-object buffer for a chunked full reconcile.
func (e *Engine) BeginSession(workspaceID, database string) {
	e.seenMu.Lock()
	e.seenBuf[seenBufKey(workspaceID, database)] = map[string]struct{}{}
	e.seenMu.Unlock()
}

// RecordSeen adds keys observed during a chunked apply session.
func (e *Engine) RecordSeen(workspaceID, database string, keys []string) {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	buf := e.seenBuf[k]
	if buf == nil {
		buf = map[string]struct{}{}
		e.seenBuf[k] = buf
	}
	for _, item := range keys {
		buf[item] = struct{}{}
	}
	e.seenMu.Unlock()
}

// ResetFingerprintBuffer clears streamed server-side fingerprints for a (workspaceID, database) session.
func (e *Engine) ResetFingerprintBuffer(workspaceID, database string) {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	e.fpBuf[k] = map[string]ddl.ObjectFingerprint{}
	e.seenMu.Unlock()
}

// PushFingerprints stores a streamed chunk of object fingerprints for diffing & state stamping.
func (e *Engine) PushFingerprints(workspaceID, database string, fps []ddl.ObjectFingerprint) {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	buf := e.fpBuf[k]
	if buf == nil {
		buf = map[string]ddl.ObjectFingerprint{}
		e.fpBuf[k] = buf
	}
	for _, fp := range fps {
		if fp.Ref.Database == "" {
			fp.Ref.Database = database
		}
		buf[fp.Ref.Key()] = fp
	}
	e.seenMu.Unlock()
}

// LookupPendingFingerprint returns the streamed fingerprint for an object key if present.
func (e *Engine) lookupPendingFingerprint(workspaceID, database, key string) string {
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	defer e.seenMu.Unlock()
	if buf := e.fpBuf[k]; buf != nil {
		return buf[key].Fingerprint
	}
	return ""
}

// ComputeFingerprintDiff compares streamed fingerprints against persisted state, records all
// seen keys into the session buffer (enabling Safe Delete Guard even with 0 updates), and returns
// only new/changed ObjectRefs allowed by cfg (preserving original DB identifier casing).
func (e *Engine) ComputeFingerprintDiff(workspaceID, database string, cfg config.TeamConfig, recordSeen bool) ([]ddl.ObjectRef, int, error) {
	st, err := e.store.LoadState(workspaceID)
	if err != nil {
		return nil, 0, err
	}
	k := seenBufKey(workspaceID, database)
	e.seenMu.Lock()
	buf := e.fpBuf[k]
	snapshot := make(map[string]ddl.ObjectFingerprint, len(buf))
	for objKey, fp := range buf {
		snapshot[objKey] = fp
	}
	if recordSeen {
		seen := e.seenBuf[k]
		if seen == nil {
			seen = map[string]struct{}{}
			e.seenBuf[k] = seen
		}
		for objKey := range snapshot {
			seen[objKey] = struct{}{}
		}
	}
	e.seenMu.Unlock()

	changed := make([]ddl.ObjectRef, 0)
	for objKey, fp := range snapshot {
		ref := fp.Ref
		if !cfg.AllowsSchemaInDB(ref.Database, ref.Schema) || !cfg.AllowsObjectType(string(ref.Type)) || !cfg.AllowsObjectName(ref.Name) {
			continue
		}
		prev, existed := st.Objects[objKey]
		if !existed || prev.Fingerprint == "" || prev.Fingerprint != fp.Fingerprint {
			changed = append(changed, ref)
		}
	}
	return changed, len(snapshot), nil
}

// FinalizeSession executes Safe Delete Guard against all objects recorded since BeginSession
// (only when complete == true), saves state & attribution, and rebuilds the fuzzy index once.
func (e *Engine) FinalizeSession(ws config.WorkspaceMapping, cfg config.TeamConfig, database string, complete bool) (*SyncReport, error) {
	return e.FinalizeSessionWithOrigin(ws, cfg, database, complete, OriginExternal)
}

// FinalizeSessionWithOrigin executes Safe Delete Guard with conflict protection when origin is external.
func (e *Engine) FinalizeSessionWithOrigin(ws config.WorkspaceMapping, cfg config.TeamConfig, database string, complete bool, origin string) (*SyncReport, error) {
	origin = normalizeOrigin(origin)
	start := time.Now()
	k := seenBufKey(ws.ID, database)
	e.seenMu.Lock()
	seen := e.seenBuf[k]
	delete(e.seenBuf, k)
	delete(e.fpBuf, k)
	e.seenMu.Unlock()

	report := &SyncReport{
		WorkspaceID: ws.ID,
		Added:       []string{},
		Updated:     []string{},
		Deleted:     []string{},
		Conflicts:   []string{},
	}
	flushAttr := func() error {
		if !e.takeAttrDirty(ws.ID) {
			return nil
		}
		attr, err := e.store.LoadAttribution(ws.ID)
		if err != nil {
			return err
		}
		return e.store.SaveAttribution(attr)
	}
	if !complete || seen == nil {
		report.SkippedDelete = true
		// Flush any in-memory state/attribution mutations written during chunked steps even when incomplete.
		if e.takeDirty(ws.ID) {
			st, err := e.store.LoadState(ws.ID)
			if err != nil {
				return nil, err
			}
			if err := e.store.SaveState(st); err != nil {
				return nil, err
			}
		}
		if err := flushAttr(); err != nil {
			return nil, err
		}
		_, _ = e.RebuildIndex(ws.ID)
		report.DurationMs = time.Since(start).Milliseconds()
		return report, nil
	}

	st, err := e.store.LoadState(ws.ID)
	if err != nil {
		return nil, err
	}
	attr, err := e.store.LoadAttribution(ws.ID)
	if err != nil {
		return nil, err
	}
	attrChanged := false
	nowMs := time.Now().UnixMilli()
	rootDir := cfg.RootDir(ws.RepoPath)
	prevInDB := 0
	matchedInDB := 0
	var toDelete []string
	for key, prev := range st.Objects {
		if prev.Ref.Database != database {
			continue
		}
		if !cfg.AllowsSchemaInDB(prev.Ref.Database, prev.Ref.Schema) || !cfg.AllowsObjectType(string(prev.Ref.Type)) {
			continue
		}
		prevInDB++
		if _, stillExists := seen[key]; stillExists {
			matchedInDB++
			continue
		}
		toDelete = append(toDelete, key)
	}
	// Sanity guard: refuse mass-deletion if DB previously had >=20 tracked objects,
	// seen keys are non-empty, and ZERO matched (protects against key/type format drift).
	if prevInDB >= 20 && matchedInDB == 0 && len(seen) > 0 {
		report.SkippedDelete = true
		e.takeDirty(ws.ID)
		if err := e.store.SaveState(st); err != nil {
			return nil, err
		}
		if err := flushAttr(); err != nil {
			return nil, err
		}
		_, _ = e.RebuildIndex(ws.ID)
		report.DurationMs = time.Since(start).Milliseconds()
		return report, nil
	}
	for _, key := range toDelete {
		prev := st.Objects[key]
		absPath := ddl.AbsolutePath(ws.RepoPath, prev.RelativePath)
		if origin == OriginExternal && fileExists(absPath) {
			if diskHash, herr := readDiskHash(absPath); herr == nil && diskHash != prev.ContentHash && !matchesExternalHash(attr, prev.RelativePath, diskHash) {
				attr.Conflicts[prev.RelativePath] = state.ConflictEntry{
					RelativePath: prev.RelativePath,
					ObjectKey:    key,
					LocalHash:    diskHash,
					DBHash:       "",
					Reason:       "dropped_in_db",
					UpdatedAtMs:  nowMs,
				}
				attrChanged = true
				report.Conflicts = append(report.Conflicts, prev.RelativePath)
				continue
			}
		}
		if err := os.Remove(absPath); err == nil {
			report.Deleted = append(report.Deleted, prev.RelativePath)
			cleanEmptyDirs(filepath.Dir(absPath), rootDir)
		} else if errors.Is(err, os.ErrNotExist) {
			report.Deleted = append(report.Deleted, prev.RelativePath)
		} else {
			return nil, fmt.Errorf("delete %s: %w", prev.RelativePath, err)
		}
		delete(st.Objects, key)
		if origin == OriginExternal {
			attr.External[prev.RelativePath] = state.ExternalEntry{
				RelativePath: prev.RelativePath,
				Deleted:      true,
				ObjectKey:    key,
				UpdatedAtMs:  nowMs,
			}
			delete(attr.Conflicts, prev.RelativePath)
			attrChanged = true
		} else {
			if _, ok := attr.External[prev.RelativePath]; ok {
				delete(attr.External, prev.RelativePath)
				attrChanged = true
			}
			if _, ok := attr.Conflicts[prev.RelativePath]; ok {
				delete(attr.Conflicts, prev.RelativePath)
				attrChanged = true
			}
		}
	}
	e.takeDirty(ws.ID)
	if err := e.store.SaveState(st); err != nil {
		return nil, err
	}
	if attrChanged || e.takeAttrDirty(ws.ID) {
		e.takeAttrDirty(ws.ID)
		if err := e.store.SaveAttribution(attr); err != nil {
			return nil, err
		}
	}
	if _, err := e.RebuildIndex(ws.ID); err != nil {
		return nil, err
	}
	report.DurationMs = time.Since(start).Milliseconds()
	return report, nil
}

// QueueObservation registers a parsed DDL event into the per-workspace debouncer.
func (e *Engine) QueueObservation(workspaceID, database string, parsed ddl.ParsedDDL) {
	if e.debouncer == nil {
		return
	}
	e.debouncer.Push(workspaceID, PendingEvent{
		Database: database,
		Parsed:   parsed,
	})
}

// IndexFor returns (creating if needed) the in-memory fuzzy index for a workspace.
func (e *Engine) IndexFor(workspaceID string) *fuzzy.Index {
	e.fuzzyMu.RLock()
	idx := e.indexes[workspaceID]
	e.fuzzyMu.RUnlock()
	if idx != nil {
		return idx
	}
	e.fuzzyMu.Lock()
	defer e.fuzzyMu.Unlock()
	if idx = e.indexes[workspaceID]; idx == nil {
		idx = fuzzy.NewIndex()
		e.indexes[workspaceID] = idx
	}
	return idx
}

// RebuildIndex populates the in-memory fuzzy index from persisted workspace state.
func (e *Engine) RebuildIndex(workspaceID string) (int, error) {
	st, err := e.store.LoadState(workspaceID)
	if err != nil {
		return 0, err
	}
	items := make([]fuzzy.Item, 0, len(st.Objects))
	for _, obj := range st.Objects {
		items = append(items, fuzzy.Item{
			Key:      obj.Key,
			Path:     obj.RelativePath,
			Database: obj.Ref.Database,
			Schema:   obj.Ref.Schema,
			Type:     string(obj.Ref.Type),
			Name:     obj.Ref.Name,
		})
	}
	e.IndexFor(workspaceID).Replace(items)
	return len(items), nil
}

// DiffFingerprints compares fetched fingerprints (e.g. Oracle ALL_OBJECTS) against
// local state and returns only objects that are new or changed.
func (e *Engine) DiffFingerprints(workspaceID string, fps []ddl.ObjectFingerprint) ([]ddl.ObjectRef, error) {
	st, err := e.store.LoadState(workspaceID)
	if err != nil {
		return nil, err
	}
	changed := make([]ddl.ObjectRef, 0)
	for _, fp := range fps {
		key := fp.Ref.Key()
		prev, ok := st.Objects[key]
		if !ok || prev.Fingerprint == "" || prev.Fingerprint != fp.Fingerprint {
			changed = append(changed, fp.Ref)
		}
	}
	return changed, nil
}

// ApplySnapshot normalizes objects, writes ONLY changed files, executes Safe Delete Guard
// (only when isFullReconcile && complete == true), saves state (unless skipStateSave),
// and refreshes the fuzzy index (unless skipIndexRebuild).
// Optional booleans: opts[0] = skipIndexRebuild, opts[1] = skipStateSave.
func (e *Engine) ApplySnapshot(
	ws config.WorkspaceMapping,
	cfg config.TeamConfig,
	objects []ddl.SchemaObject,
	isFullReconcile bool,
	complete bool,
	opts ...bool,
) (*SyncReport, error) {
	skipIndexRebuild := len(opts) > 0 && opts[0]
	skipStateSave := len(opts) > 1 && opts[1]
	return e.ApplySnapshotWithOrigin(ws, cfg, objects, isFullReconcile, complete, OriginExternal, skipIndexRebuild, skipStateSave)
}

// ApplySnapshotWithOrigin behaves like ApplySnapshot while tracking attribution ("external" vs "realtime")
// and preventing Sync Now from silently overwriting local My Changeset edits.
func (e *Engine) ApplySnapshotWithOrigin(
	ws config.WorkspaceMapping,
	cfg config.TeamConfig,
	objects []ddl.SchemaObject,
	isFullReconcile bool,
	complete bool,
	origin string,
	skipIndexRebuild bool,
	skipStateSave bool,
) (*SyncReport, error) {
	origin = normalizeOrigin(origin)
	stateChanged := false
	attrChanged := false
	start := time.Now()
	report := &SyncReport{
		WorkspaceID: ws.ID,
		Added:       []string{},
		Updated:     []string{},
		Deleted:     []string{},
		Conflicts:   []string{},
	}

	st, err := e.store.LoadState(ws.ID)
	if err != nil {
		return nil, err
	}
	attr, err := e.store.LoadAttribution(ws.ID)
	if err != nil {
		return nil, err
	}

	// Count DISTINCT routine keys per (db, schema, type, name) across BOTH the incoming chunk
	// and persisted state so overloads split across 180 KB chunks never collide on one filename.
	groupKeys := map[string]map[string]struct{}{}
	addGroupKey := func(ref ddl.ObjectRef) {
		if ref.Type != ddl.TypeFunction && ref.Type != ddl.TypeProcedure {
			return
		}
		nk := overloadGroupKey(ref)
		set := groupKeys[nk]
		if set == nil {
			set = map[string]struct{}{}
			groupKeys[nk] = set
		}
		set[ref.Key()] = struct{}{}
	}
	for _, obj := range objects {
		addGroupKey(obj.Ref)
	}
	for _, prev := range st.Objects {
		if prev.Ref.Type == ddl.TypeFunction || prev.Ref.Type == ddl.TypeProcedure {
			if _, relevant := groupKeys[overloadGroupKey(prev.Ref)]; relevant {
				addGroupKey(prev.Ref)
			}
		}
	}
	// Also inspect pending streamed fingerprints (fpBuf) so even the very first chunk of
	// an initial sync already knows about sibling overloads arriving in later chunks.
	e.seenMu.Lock()
	checkedDBs := map[string]bool{}
	for _, obj := range objects {
		if obj.Ref.Type != ddl.TypeFunction && obj.Ref.Type != ddl.TypeProcedure {
			continue
		}
		if checkedDBs[obj.Ref.Database] {
			continue
		}
		checkedDBs[obj.Ref.Database] = true
		if buf := e.fpBuf[seenBufKey(ws.ID, obj.Ref.Database)]; buf != nil {
			for _, fp := range buf {
				if fp.Ref.Type == ddl.TypeFunction || fp.Ref.Type == ddl.TypeProcedure {
					if _, relevant := groupKeys[overloadGroupKey(fp.Ref)]; relevant {
						addGroupKey(fp.Ref)
					}
				}
			}
		}
	}
	e.seenMu.Unlock()

	multiDB := cfg.MultiDatabase()
	lowercase := cfg.Dialect == config.DialectPostgres
	seenKeys := make(map[string]struct{}, len(objects))
	nowMs := time.Now().UnixMilli()

	type writeTask struct {
		absPath string
		relPath string
		content []byte
	}
	var writes []writeTask
	createdDirs := map[string]bool{}
	seenList := make([]string, 0, len(objects))

	for _, obj := range objects {
		if !cfg.AllowsSchemaInDB(obj.Ref.Database, obj.Ref.Schema) || !cfg.AllowsObjectType(string(obj.Ref.Type)) || !cfg.AllowsObjectName(obj.Ref.Name) {
			continue
		}
		overloaded := len(groupKeys[overloadGroupKey(obj.Ref)]) > 1
		normDDL := ddl.NormalizeDDL(obj.DDL, cfg.Dialect, obj.Ref.Type, cfg.Normalization)
		hash := ddl.HashDDL(normDDL)
		relPath := ddl.RelativePath(obj.Ref, cfg.BaseDir, multiDB, overloaded, lowercase)
		key := obj.Ref.Key()
		if obj.Fingerprint == "" {
			if fp := e.lookupPendingFingerprint(ws.ID, obj.Ref.Database, key); fp != "" {
				obj.Fingerprint = fp
			}
		}
		seenKeys[key] = struct{}{}
		seenList = append(seenList, key)

		prev, existed := st.Objects[key]
		absPath := ddl.AbsolutePath(ws.RepoPath, relPath)

		// Skip disk write when content hash matches AND file still exists on disk.
		if existed && prev.ContentHash == hash && prev.RelativePath == relPath && fileExists(absPath) {
			updatedPrev := false
			if obj.Fingerprint != "" && prev.Fingerprint != obj.Fingerprint {
				prev.Fingerprint = obj.Fingerprint
				updatedPrev = true
			}
			if prev.GitBlobSHA1 == "" {
				prev.GitBlobSHA1 = ddl.GitBlobSHA1(normDDL)
				updatedPrev = true
			}
			if updatedPrev {
				prev.UpdatedAtMs = nowMs
				st.Objects[key] = prev
				stateChanged = true
			}
			if _, hasConflict := attr.Conflicts[relPath]; hasConflict {
				if diskHash, herr := readDiskHash(absPath); herr == nil && diskHash == hash {
					delete(attr.Conflicts, relPath)
					attrChanged = true
				}
			}
			report.Unchanged++
			continue
		}

		// Conflict protection: when Sync Now pulls an external update, NEVER silently overwrite
		// a file that the user modified locally in My Changeset.
		if origin == OriginExternal && fileExists(absPath) {
			if diskHash, herr := readDiskHash(absPath); herr == nil {
				if diskHash == hash {
					// Local file already matches DB content exactly — reconcile state without marking external.
					st.Objects[key] = state.TrackedObject{
						Key:          key,
						Ref:          obj.Ref,
						RelativePath: relPath,
						Fingerprint:  obj.Fingerprint,
						ContentHash:  hash,
						GitBlobSHA1:  ddl.GitBlobSHA1(normDDL),
						UpdatedAtMs:  nowMs,
					}
					stateChanged = true
					if _, hadConflict := attr.Conflicts[relPath]; hadConflict {
						delete(attr.Conflicts, relPath)
						attrChanged = true
					}
					report.Unchanged++
					continue
				}
				isLocalModified := (!existed && !matchesExternalHash(attr, relPath, diskHash)) ||
					(existed && diskHash != prev.ContentHash && !matchesExternalHash(attr, relPath, diskHash))
				if isLocalModified {
					reason := "modified_in_both"
					if !existed {
						reason = "added_in_both"
					}
					attr.Conflicts[relPath] = state.ConflictEntry{
						RelativePath: relPath,
						ObjectKey:    key,
						LocalHash:    diskHash,
						DBHash:       hash,
						Reason:       reason,
						UpdatedAtMs:  nowMs,
					}
					attrChanged = true
					report.Conflicts = append(report.Conflicts, relPath)
					continue
				}
			}
		}

		// If path changed (e.g., function became overloaded or signature hash suffix changed),
		// remove old tracked file safely.
		if existed && prev.RelativePath != "" && prev.RelativePath != relPath {
			oldAbs := ddl.AbsolutePath(ws.RepoPath, prev.RelativePath)
			rmErr := os.Remove(oldAbs)
			cleanEmptyDirs(filepath.Dir(oldAbs), cfg.RootDir(ws.RepoPath))
			if origin == OriginExternal && rmErr == nil {
				attr.External[prev.RelativePath] = state.ExternalEntry{
					RelativePath: prev.RelativePath,
					Deleted:      true,
					ObjectKey:    key,
					UpdatedAtMs:  nowMs,
				}
				attrChanged = true
			}
		}

		dir := filepath.Dir(absPath)
		if !createdDirs[dir] {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("mkdir for %s: %w", relPath, err)
			}
			createdDirs[dir] = true
		}
		writes = append(writes, writeTask{
			absPath: absPath,
			relPath: relPath,
			content: []byte(normDDL),
		})

		blobSHA1 := ddl.GitBlobSHA1(normDDL)
		st.Objects[key] = state.TrackedObject{
			Key:          key,
			Ref:          obj.Ref,
			RelativePath: relPath,
			Fingerprint:  obj.Fingerprint,
			ContentHash:  hash,
			GitBlobSHA1:  blobSHA1,
			UpdatedAtMs:  nowMs,
		}
		if origin == OriginExternal {
			attr.External[relPath] = state.ExternalEntry{
				RelativePath: relPath,
				Hash:         hash,
				GitBlobSHA1:  blobSHA1,
				Deleted:      false,
				ObjectKey:    key,
				UpdatedAtMs:  nowMs,
			}
			if _, hadConflict := attr.Conflicts[relPath]; hadConflict {
				delete(attr.Conflicts, relPath)
			}
			attrChanged = true
		} else {
			// User's own DDL via DBX: keep any existing ExternalEntry so git/status
			// surfaces "mine_on_external" if the user edited on top of an external DB update.
			if _, hadConflict := attr.Conflicts[relPath]; hadConflict {
				delete(attr.Conflicts, relPath)
				attrChanged = true
			}
		}
		if !existed {
			report.Added = append(report.Added, relPath)
		} else {
			report.Updated = append(report.Updated, relPath)
		}
	}

	// Write changed files concurrently with a bounded 8-worker pool (much faster on Windows NTFS).
	if len(writes) > 0 {
		workers := 8
		if len(writes) < workers {
			workers = len(writes)
		}
		jobs := make(chan writeTask, workers*2)
		var wg sync.WaitGroup
		var errMu sync.Mutex
		var firstErr error
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for task := range jobs {
					if err := os.WriteFile(task.absPath, task.content, 0o644); err != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = fmt.Errorf("write %s: %w", task.relPath, err)
						}
						errMu.Unlock()
					}
				}
			}()
		}
		for _, task := range writes {
			jobs <- task
		}
		close(jobs)
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	// Track seen keys in session buffer (used when chunked apply runs FinalizeSession).
	if len(seenList) > 0 {
		db := ""
		if len(objects) > 0 {
			db = objects[0].Ref.Database
		}
		e.RecordSeen(ws.ID, db, seenList)
	}

	// Safe Delete Guard: ONLY delete tracked objects when full reconcile completed cleanly.
	if isFullReconcile {
		if !complete {
			report.SkippedDelete = true
		} else {
			rootDir := cfg.RootDir(ws.RepoPath)
			for key, prev := range st.Objects {
				if _, stillExists := seenKeys[key]; stillExists {
					continue
				}
				// Never delete objects outside current filter scope if schema/type was unchecked;
				// remove only files we verified as dropped within the active sync scope.
				if !cfg.AllowsSchemaInDB(prev.Ref.Database, prev.Ref.Schema) || !cfg.AllowsObjectType(string(prev.Ref.Type)) {
					continue
				}
				absPath := ddl.AbsolutePath(ws.RepoPath, prev.RelativePath)
				if origin == OriginExternal && fileExists(absPath) {
					if diskHash, herr := readDiskHash(absPath); herr == nil && diskHash != prev.ContentHash && !matchesExternalHash(attr, prev.RelativePath, diskHash) {
						attr.Conflicts[prev.RelativePath] = state.ConflictEntry{
							RelativePath: prev.RelativePath,
							ObjectKey:    key,
							LocalHash:    diskHash,
							Reason:       "dropped_in_db",
							UpdatedAtMs:  nowMs,
						}
						attrChanged = true
						report.Conflicts = append(report.Conflicts, prev.RelativePath)
						continue
					}
				}
				if err := os.Remove(absPath); err == nil {
					report.Deleted = append(report.Deleted, prev.RelativePath)
					cleanEmptyDirs(filepath.Dir(absPath), rootDir)
				} else if errors.Is(err, os.ErrNotExist) {
					report.Deleted = append(report.Deleted, prev.RelativePath)
				} else {
					return nil, fmt.Errorf("delete %s: %w", prev.RelativePath, err)
				}
				delete(st.Objects, key)
				if origin == OriginExternal {
					attr.External[prev.RelativePath] = state.ExternalEntry{
						RelativePath: prev.RelativePath,
						Deleted:      true,
						ObjectKey:    key,
						UpdatedAtMs:  nowMs,
					}
					delete(attr.Conflicts, prev.RelativePath)
					attrChanged = true
				}
			}
		}
	}

	if len(report.Added) > 0 || len(report.Updated) > 0 || len(report.Deleted) > 0 {
		stateChanged = true
	}
	if skipStateSave {
		if stateChanged {
			e.markDirty(ws.ID)
		}
		if attrChanged {
			e.markAttrDirty(ws.ID)
		}
	} else {
		e.takeDirty(ws.ID)
		if err := e.store.SaveState(st); err != nil {
			return nil, err
		}
		if attrChanged || e.takeAttrDirty(ws.ID) {
			e.takeAttrDirty(ws.ID)
			if err := e.store.SaveAttribution(attr); err != nil {
				return nil, err
			}
		}
	}
	if !skipIndexRebuild {
		if _, err := e.RebuildIndex(ws.ID); err != nil {
			return nil, err
		}
	}
	report.DurationMs = time.Since(start).Milliseconds()
	return report, nil
}

// RemoveDroppedObject deletes a single verified dropped object from disk and state.
// If ref.Signature is empty, removes all tracked objects matching (database, schema, type, name).
func (e *Engine) RemoveDroppedObject(ws config.WorkspaceMapping, cfg config.TeamConfig, ref ddl.ObjectRef) ([]string, error) {
	return e.RemoveDroppedObjectWithOrigin(ws, cfg, ref, OriginRealtime)
}

// RemoveDroppedObjectWithOrigin deletes a verified dropped object and updates attribution according to origin.
func (e *Engine) RemoveDroppedObjectWithOrigin(ws config.WorkspaceMapping, cfg config.TeamConfig, ref ddl.ObjectRef, origin string) ([]string, error) {
	origin = normalizeOrigin(origin)
	st, err := e.store.LoadState(ws.ID)
	if err != nil {
		return nil, err
	}
	attr, err := e.store.LoadAttribution(ws.ID)
	if err != nil {
		return nil, err
	}
	nowMs := time.Now().UnixMilli()
	attrChanged := false
	var removed []string
	var removedKeys []string
	if ref.Signature != "" {
		key := ref.Key()
		if prev, ok := st.Objects[key]; ok {
			absPath := ddl.AbsolutePath(ws.RepoPath, prev.RelativePath)
			if err := os.Remove(absPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			cleanEmptyDirs(filepath.Dir(absPath), cfg.RootDir(ws.RepoPath))
			delete(st.Objects, key)
			removed = append(removed, prev.RelativePath)
			removedKeys = append(removedKeys, key)
		}
	} else {
		wantDB := strings.ToLower(ref.Database)
		wantSchema := strings.ToLower(ref.Schema)
		wantName := strings.ToLower(ref.Name)
		for key, prev := range st.Objects {
			if (wantDB == "" || strings.ToLower(prev.Ref.Database) == wantDB) &&
				strings.ToLower(prev.Ref.Schema) == wantSchema &&
				prev.Ref.Type == ref.Type &&
				strings.ToLower(prev.Ref.Name) == wantName {
				absPath := ddl.AbsolutePath(ws.RepoPath, prev.RelativePath)
				if err := os.Remove(absPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
				cleanEmptyDirs(filepath.Dir(absPath), cfg.RootDir(ws.RepoPath))
				delete(st.Objects, key)
				removed = append(removed, prev.RelativePath)
				removedKeys = append(removedKeys, key)
			}
		}
	}
	if len(removed) == 0 {
		return removed, nil
	}
	for i, rel := range removed {
		if origin == OriginExternal {
			attr.External[rel] = state.ExternalEntry{
				RelativePath: rel,
				Deleted:      true,
				ObjectKey:    removedKeys[i],
				UpdatedAtMs:  nowMs,
			}
			delete(attr.Conflicts, rel)
			attrChanged = true
		} else {
			if _, ok := attr.External[rel]; ok {
				delete(attr.External, rel)
				attrChanged = true
			}
			if _, ok := attr.Conflicts[rel]; ok {
				delete(attr.Conflicts, rel)
				attrChanged = true
			}
		}
	}
	if err := e.store.SaveState(st); err != nil {
		return nil, err
	}
	if attrChanged {
		if err := e.store.SaveAttribution(attr); err != nil {
			return nil, err
		}
	}
	_, _ = e.RebuildIndex(ws.ID)
	return removed, nil
}

// InvalidateDiscardedExternal clears state fingerprints (or deletes newly-added object keys)
// for external files that were discarded back to HEAD, so the next Sync Now remains accurate.
func (e *Engine) InvalidateDiscardedExternal(workspaceID string, discardedPaths map[string]bool, untrackedPaths map[string]bool) error {
	if len(discardedPaths) == 0 {
		return nil
	}
	st, err := e.store.LoadState(workspaceID)
	if err != nil {
		return err
	}
	attr, err := e.store.LoadAttribution(workspaceID)
	if err != nil {
		return err
	}
	stateChanged := false
	attrChanged := false

	for rel := range discardedPaths {
		ext, hasExt := attr.External[rel]
		if hasExt {
			if untrackedPaths[rel] && ext.ObjectKey != "" {
				delete(st.Objects, ext.ObjectKey)
				stateChanged = true
			} else if ext.ObjectKey != "" {
				if obj, ok := st.Objects[ext.ObjectKey]; ok {
					obj.Fingerprint = ""
					st.Objects[ext.ObjectKey] = obj
					stateChanged = true
				}
			}
			delete(attr.External, rel)
			attrChanged = true
		}
		if _, hadConflict := attr.Conflicts[rel]; hadConflict {
			delete(attr.Conflicts, rel)
			attrChanged = true
		}
	}
	// Also clear fingerprint for tracked objects matching any discarded relativePath when ObjectKey was empty.
	for key, obj := range st.Objects {
		if !discardedPaths[obj.RelativePath] {
			continue
		}
		if untrackedPaths[obj.RelativePath] {
			delete(st.Objects, key)
			stateChanged = true
		} else if obj.Fingerprint != "" {
			obj.Fingerprint = ""
			st.Objects[key] = obj
			stateChanged = true
		}
	}

	if stateChanged {
		if err := e.store.SaveState(st); err != nil {
			return err
		}
		_, _ = e.RebuildIndex(workspaceID)
	}
	if attrChanged {
		if err := e.store.SaveAttribution(attr); err != nil {
			return err
		}
	}
	return nil
}

func readDiskHash(absPath string) (string, error) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return "", err
	}
	return ddl.HashDDL(string(data)), nil
}

func matchesExternalHash(attr *state.Attribution, relPath, hash string) bool {
	if attr == nil {
		return false
	}
	ext, ok := attr.External[relPath]
	return ok && !ext.Deleted && ext.Hash != "" && ext.Hash == hash
}

func overloadGroupKey(ref ddl.ObjectRef) string {
	return strings.ToLower(ref.Database + "|" + ref.Schema + "|" + string(ref.Type) + "|" + ref.Name)
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func cleanEmptyDirs(dir, stopAt string) {
	stopClean := filepath.Clean(stopAt)
	for {
		cur := filepath.Clean(dir)
		if cur == stopClean || len(cur) <= len(stopClean) {
			return
		}
		entries, err := os.ReadDir(cur)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		dir = filepath.Dir(cur)
	}
}

// PendingEvent is a debounced DDL change detected via DBX host/observation.
type PendingEvent struct {
	Database string        `json:"database,omitempty"`
	Parsed   ddl.ParsedDDL `json:"parsed"`
}

// Debouncer coalesces rapid DDL events per workspace so batch scripts trigger 1 sync.
type Debouncer struct {
	delay   time.Duration
	onFlush func(workspaceID string, pending []PendingEvent)

	mu      sync.Mutex
	timers  map[string]*time.Timer
	pending map[string][]PendingEvent
}

func NewDebouncer(delay time.Duration, onFlush func(workspaceID string, pending []PendingEvent)) *Debouncer {
	return &Debouncer{
		delay:   delay,
		onFlush: onFlush,
		timers:  map[string]*time.Timer{},
		pending: map[string][]PendingEvent{},
	}
}

func (d *Debouncer) Push(workspaceID string, ev PendingEvent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pending[workspaceID] = append(d.pending[workspaceID], ev)
	if t, ok := d.timers[workspaceID]; ok {
		t.Stop()
	}
	d.timers[workspaceID] = time.AfterFunc(d.delay, func() {
		d.mu.Lock()
		batch := d.pending[workspaceID]
		delete(d.pending, workspaceID)
		delete(d.timers, workspaceID)
		d.mu.Unlock()
		if len(batch) > 0 && d.onFlush != nil {
			d.onFlush(workspaceID, batch)
		}
	})
}
