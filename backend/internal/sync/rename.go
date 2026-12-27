package sync

import (
	"os"
	"strings"
	"time"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/state"
)

// Before 0.1.30 a PG trigger was tracked without its table and stored as triggers/<trigger>.sql.
// Under its new key every trigger is fetched once and written to <table>__<trigger>.sql; the
// functions below then retire the old entry as a rename, not as a dropped object.

// splitRenamedTriggers takes the tracked keys that were not seen in the DB and separates old
// trigger keys whose trigger still exists (mapped to its new keys) from objects that are gone.
func splitRenamedTriggers(st *state.WorkspaceState, seen map[string]struct{}, missing []string) (renamed map[string][]string, gone []string) {
	legacy := map[string]bool{}
	for _, key := range missing {
		if ref := st.Objects[key].Ref; ref.Type == ddl.TypeTrigger && ref.Signature == "" {
			legacy[key] = true
		}
	}
	if len(legacy) == 0 {
		return nil, missing
	}
	renamed = map[string][]string{}
	for key := range seen {
		if i := strings.LastIndexByte(key, '('); i > 0 && legacy[key[:i]] {
			renamed[key[:i]] = append(renamed[key[:i]], key)
		}
	}
	for _, key := range missing {
		if _, ok := renamed[key]; !ok {
			gone = append(gone, key)
		}
	}
	return renamed, gone
}

// retireRenamedTriggers removes the old files of renamed triggers and reports whether attribution
// changed. A file with a local edit stays, still tracked under its old key, until the edit is
// deployed or discarded.
func retireRenamedTriggers(
	ws config.WorkspaceMapping,
	cfg config.TeamConfig,
	st *state.WorkspaceState,
	attr *state.Attribution,
	renamed map[string][]string,
	origin string,
	report *SyncReport,
) (attrChanged bool) {
	if len(renamed) == 0 {
		return false
	}
	nowMs := time.Now().UnixMilli()
	var keys, paths []string
	inUse := make(map[string]bool, len(renamed))
	for key, newKeys := range renamed {
		written := true
		for _, nk := range newKeys {
			if _, ok := st.Objects[nk]; !ok {
				written = false // its new file could not be written yet; the next sync retries
			}
		}
		if written {
			keys = append(keys, key)
			paths = append(paths, st.Objects[key].RelativePath)
			inUse[strings.ToLower(st.Objects[key].RelativePath)] = false
		}
	}
	for key, obj := range st.Objects {
		if _, old := renamed[key]; old {
			continue
		}
		low := strings.ToLower(obj.RelativePath)
		if _, shared := inUse[low]; shared {
			inUse[low] = true
		}
	}

	hashes := diskHashes(ws, paths)
	for i, key := range keys {
		prev, rel, hash := st.Objects[key], paths[i], hashes[i]
		abs := ddl.AbsolutePath(ws.RepoPath, rel)
		if inUse[strings.ToLower(rel)] || (hash == "" && !fileExists(abs)) {
			delete(st.Objects, key)
			continue
		}
		ours := hash == prev.ContentHash || matchesExternalHash(attr, rel, hash)
		for _, nk := range renamed[key] {
			ours = ours || hash == st.Objects[nk].ContentHash
		}
		if !ours {
			attr.Conflicts[rel] = state.ConflictEntry{
				RelativePath: rel,
				ObjectKey:    key,
				LocalHash:    hash,
				Reason:       "renamed_file",
				UpdatedAtMs:  nowMs,
			}
			attrChanged = true
			report.Conflicts = append(report.Conflicts, rel)
			continue
		}
		if err := os.Remove(abs); err != nil {
			report.Failed = append(report.Failed, FileFailure{Path: rel, Error: err.Error()})
			continue
		}
		delete(st.Objects, key)
		report.Renamed++
		if _, ok := attr.Conflicts[rel]; ok {
			delete(attr.Conflicts, rel)
			attrChanged = true
		}
		if origin == OriginExternal {
			attr.External[rel] = deletedEntry(prev, nowMs)
			attrChanged = true
		}
	}
	return attrChanged
}

// sessionClashes returns the objects that would share a file (see ddl.PathClashes). A sync with
// fingerprints knows every object in the DB; otherwise the tracked objects are the best guess.
func (e *Engine) sessionClashes(ws config.WorkspaceMapping, cfg config.TeamConfig, objects []ddl.SchemaObject, st *state.WorkspaceState) map[string]string {
	if cfg.Dialect != config.DialectPostgres || len(objects) == 0 {
		return nil
	}
	e.seenMu.Lock()
	clashes, known := e.clashes[seenBufKey(ws.ID, objects[0].Ref.Database)]
	e.seenMu.Unlock()
	if known {
		return clashes
	}
	return ddl.PathClashes(func(visit func(ddl.ObjectRef)) {
		for _, prev := range st.Objects {
			visit(prev.Ref)
		}
		for i := range objects {
			visit(objects[i].Ref)
		}
	})
}

// misplaced reports whether a tracked object has to be written again because its file name does
// not fit its clash group, or because its file is shared with another member of the group.
func misplaced(clashes map[string]string, st *state.WorkspaceState, prev state.TrackedObject) bool {
	suffix, member := clashes[prev.Key]
	if !member {
		return false
	}
	if suffix != "" {
		return !strings.HasSuffix(prev.RelativePath, suffix+".sql")
	}
	for key := range clashes {
		if key != prev.Key && strings.EqualFold(st.Objects[key].RelativePath, prev.RelativePath) {
			return true
		}
	}
	return false
}

// holdsClashingObject reports whether a file has the content sync wrote for another member of the
// same clash group, so it is not a local edit.
func holdsClashingObject(clashes map[string]string, st *state.WorkspaceState, self, diskHash string) bool {
	if _, member := clashes[self]; !member || diskHash == "" {
		return false
	}
	for key := range clashes {
		if key != self && st.Objects[key].ContentHash == diskHash {
			return true
		}
	}
	return false
}
