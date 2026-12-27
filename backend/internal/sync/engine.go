package sync

import (
	"errors"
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
	Renamed       int      `json:"renamed,omitempty"` // PG trigger files moved to <table>__<trigger>.sql
	SkippedDelete bool     `json:"skippedDelete,omitempty"`
	// Failed lists files that could not be written or removed. Their state is left stale on
	// purpose so the next sync fetches and retries them.
	Failed        []FileFailure  `json:"failed,omitempty"`
	PendingDelete *PendingDelete `json:"pendingDelete,omitempty"`
	DurationMs    int64          `json:"durationMs"`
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
	clashes   map[string]map[string]string                // key: workspaceID + "\x00" + database -> result of ddl.PathClashes for this session
	dirtyMu   sync.Mutex
	dirty     map[string]bool // workspaces with unsaved in-memory state mutations
	attrDirty map[string]bool // workspaces with unsaved in-memory attribution mutations
	debouncer *Debouncer

	pendingDeletes map[string]pendingDeleteSet // guarded by seenMu; key: workspaceID + "\x00" + database
}

func NewEngine(store *state.Store, onFlush func(workspaceID string, pending []PendingEvent)) *Engine {
	e := &Engine{
		store:     store,
		indexes:   map[string]*fuzzy.Index{},
		seenBuf:   map[string]map[string]struct{}{},
		tableBuf:  map[string]*tableBuffer{},
		streamBuf: map[string]*tableBuffer{},
		fpBuf:     map[string]map[string]ddl.ObjectFingerprint{},
		clashes:   map[string]map[string]string{},
		dirty:     map[string]bool{},
		attrDirty: map[string]bool{},

		pendingDeletes: map[string]pendingDeleteSet{},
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
	delete(e.pendingDeletes, seenBufKey(workspaceID, database))
	delete(e.clashes, seenBufKey(workspaceID, database))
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

// scopeFilter is cfg.AllowsSchemaInDB and cfg.AllowsObjectType with the answers remembered, for
// loops over all objects: those share a few schemas, and matching the patterns each time is slow.
func scopeFilter(cfg config.TeamConfig) func(ddl.ObjectRef) bool {
	type scope struct {
		database, schema string
		objType          ddl.ObjectType
	}
	known := map[scope]bool{}
	return func(r ddl.ObjectRef) bool {
		s := scope{r.Database, r.Schema, r.Type}
		ok, hit := known[s]
		if !hit {
			ok = cfg.AllowsSchemaInDB(r.Database, r.Schema) && cfg.AllowsObjectType(string(r.Type))
			known[s] = ok
		}
		return ok
	}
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

	var clashes map[string]string
	if cfg.Dialect == config.DialectPostgres {
		clashes = ddl.PathClashes(func(visit func(ddl.ObjectRef)) {
			for _, fp := range snapshot {
				visit(fp.Ref)
			}
		})
		e.seenMu.Lock()
		e.clashes[k] = clashes
		e.seenMu.Unlock()
	}

	inScope := scopeFilter(cfg)
	changed := make([]ddl.ObjectRef, 0)
	for objKey, fp := range snapshot {
		ref := fp.Ref
		if !inScope(ref) || !cfg.AllowsObjectName(ref.Name) {
			continue
		}
		prev, existed := st.Objects[objKey]
		if !existed || prev.Fingerprint == "" || prev.Fingerprint != fp.Fingerprint || misplaced(clashes, st, prev) {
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
	delete(e.clashes, k)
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
	prevInDB := 0
	inScope := scopeFilter(cfg)
	var toDelete []string
	for key, prev := range st.Objects {
		if prev.Ref.Database != database {
			continue
		}
		if !inScope(prev.Ref) {
			continue
		}
		prevInDB++
		if _, stillExists := seen[key]; !stillExists {
			toDelete = append(toDelete, key)
		}
	}
	renamed, toDelete := splitRenamedTriggers(st, seen, toDelete)
	attrChanged := retireRenamedTriggers(ws, cfg, st, attr, renamed, origin, report)
	if !e.holdDeletes(ws.ID, database, cfg.Dialect, st, prevInDB-len(renamed), toDelete, report) {
		if deleteTracked(ws, cfg, st, attr, toDelete, origin, report) {
			attrChanged = true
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

	// State and attribution are only updated after the file is on disk, so a failed write is
	// fetched again on the next sync instead of being recorded as up to date.
	var writes []*writeTask
	writeByPath := map[string]*writeTask{}
	createdDirs := map[string]bool{}
	seenList := make([]string, 0, len(objects))

	clashes := e.sessionClashes(ws, cfg, objects, st)
	prepared := prepareObjects(ws, cfg, objects, st, origin, clashes, func(ref ddl.ObjectRef) string {
		overloaded := len(groupKeys[overloadGroupKey(ref)]) > 1
		return ddl.RelativePath(ref, cfg.BaseDir, multiDB, overloaded, lowercase)
	})
	// Tracked objects by path, only built when a file moves or is not what we expected.
	var byPath map[string][]string
	othersAt := func(relPath, self string) (others []string) {
		if byPath == nil {
			byPath = make(map[string][]string, len(st.Objects))
			for key, obj := range st.Objects {
				low := strings.ToLower(obj.RelativePath)
				byPath[low] = append(byPath[low], key)
			}
		}
		for _, key := range byPath[strings.ToLower(relPath)] {
			if key != self && strings.EqualFold(st.Objects[key].RelativePath, relPath) {
				others = append(others, key)
			}
		}
		return others
	}
	for i, obj := range objects {
		pre := &prepared[i]
		if !pre.allowed {
			continue
		}
		key, normDDL, hash, relPath, absPath, onDisk := pre.key, pre.normDDL, pre.hash, pre.relPath, pre.absPath, pre.onDisk
		if obj.Fingerprint == "" {
			if fp := e.lookupPendingFingerprint(ws.ID, obj.Ref.Database, key); fp != "" {
				obj.Fingerprint = fp
			}
		}
		seenKeys[key] = struct{}{}
		seenList = append(seenList, key)

		prev, existed := st.Objects[key]

		// Skip disk write when content hash matches AND file still exists on disk.
		foreign := holdsClashingObject(clashes, st, key, pre.diskHash)
		if existed && prev.ContentHash == hash && prev.RelativePath == relPath && onDisk && !foreign {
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
		if origin == OriginExternal && onDisk {
			if diskHash := pre.diskHash; diskHash != "" {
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
				if isLocalModified && !foreign {
					for _, other := range othersAt(relPath, key) {
						foreign = foreign || st.Objects[other].ContentHash == diskHash
					}
				}
				if isLocalModified && !foreign {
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

		dir := filepath.Dir(absPath)
		if !createdDirs[dir] {
			// A failure here surfaces as a write failure for each file in this directory.
			if err := os.MkdirAll(dir, 0o755); err == nil {
				createdDirs[dir] = true
			}
		}
		// Two objects can resolve to one path (e.g. names differing only by case). Keep one task
		// per path, last one wins, so workers never write the same file concurrently.
		pathKey := strings.ToLower(relPath)
		task := writeByPath[pathKey]
		if task == nil {
			task = &writeTask{absPath: absPath, relPath: relPath}
			writeByPath[pathKey] = task
			writes = append(writes, task)
		}
		task.content = []byte(normDDL)
		task.overwrite = onDisk
		task.objs = append(task.objs, state.TrackedObject{
			Key:          key,
			Ref:          obj.Ref,
			RelativePath: relPath,
			Fingerprint:  obj.Fingerprint,
			ContentHash:  hash,
			GitBlobSHA1:  pre.blobSHA1,
			UpdatedAtMs:  nowMs,
		})
	}

	writeFiles(writes)
	for _, task := range writes {
		if task.err != nil {
			report.Failed = append(report.Failed, FileFailure{Path: task.relPath, Error: task.err.Error()})
			for _, obj := range task.objs {
				// The old fingerprint may equal the new one (file missing on disk): clear it to force a refetch.
				if prev, ok := st.Objects[obj.Key]; ok && prev.Fingerprint != "" {
					prev.Fingerprint = ""
					st.Objects[obj.Key] = prev
					stateChanged = true
				}
			}
			continue
		}
		for _, obj := range task.objs {
			prev, existed := st.Objects[obj.Key]
			// Path changed (e.g. function became overloaded): drop the old file now that the new one exists.
			if existed && prev.RelativePath != "" && prev.RelativePath != obj.RelativePath &&
				writeByPath[strings.ToLower(prev.RelativePath)] == nil {
				others := othersAt(prev.RelativePath, obj.Key)
				if removeMovedFile(ws, cfg, attr, prev, len(others) > 0) {
					for _, key := range others { // their file is gone too: fetch them again
						other := st.Objects[key]
						other.Fingerprint = ""
						st.Objects[key] = other
					}
					if origin == OriginExternal {
						attr.External[prev.RelativePath] = deletedEntry(prev, nowMs)
						attrChanged = true
					}
				}
			}
			st.Objects[obj.Key] = obj
			if origin == OriginExternal {
				attr.External[obj.RelativePath] = state.ExternalEntry{
					RelativePath: obj.RelativePath,
					Hash:         obj.ContentHash,
					GitBlobSHA1:  obj.GitBlobSHA1,
					ObjectKey:    obj.Key,
					UpdatedAtMs:  nowMs,
				}
				attrChanged = true
			}
			// For the user's own DDL via DBX keep any existing ExternalEntry so git/status
			// surfaces "mine_on_external" if the user edited on top of an external DB update.
			if _, hadConflict := attr.Conflicts[obj.RelativePath]; hadConflict {
				delete(attr.Conflicts, obj.RelativePath)
				attrChanged = true
			}
			if existed {
				report.Updated = append(report.Updated, obj.RelativePath)
			} else {
				report.Added = append(report.Added, obj.RelativePath)
			}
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
			tracked := 0
			inScope := scopeFilter(cfg)
			var toDelete []string
			for key, prev := range st.Objects {
				// Never delete objects outside current filter scope if schema/type was unchecked;
				// remove only files we verified as dropped within the active sync scope.
				if !inScope(prev.Ref) {
					continue
				}
				tracked++
				if _, stillExists := seenKeys[key]; !stillExists {
					toDelete = append(toDelete, key)
				}
			}
			db := ws.DefaultDatabase
			if len(objects) > 0 {
				db = objects[0].Ref.Database
			}
			renamed, toDelete := splitRenamedTriggers(st, seenKeys, toDelete)
			if retireRenamedTriggers(ws, cfg, st, attr, renamed, origin, report) {
				attrChanged = true
			}
			if !e.holdDeletes(ws.ID, db, cfg.Dialect, st, tracked-len(renamed), toDelete, report) {
				if deleteTracked(ws, cfg, st, attr, toDelete, origin, report) {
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
	var removedObjs []state.TrackedObject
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
			removedObjs = append(removedObjs, prev)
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
				removedObjs = append(removedObjs, prev)
			}
		}
	}
	if len(removed) == 0 {
		return removed, nil
	}
	for i, rel := range removed {
		if origin == OriginExternal {
			attr.External[rel] = deletedEntry(removedObjs[i], nowMs)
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
