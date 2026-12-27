package sync

import (
	"os"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/state"
)

// DiscardedObject remembers what the state held for a file before its change was discarded.
type DiscardedObject struct {
	prev    state.TrackedObject
	dropped bool // the object no longer exists in the DB; discarding brought its file back
}

// LocalEditsOnExternal returns the given paths that hold a local edit on top of a version
// written by Sync Now. Call it before discarding.
func (e *Engine) LocalEditsOnExternal(ws config.WorkspaceMapping, paths []string) (map[string]bool, error) {
	attr, err := e.store.LoadAttribution(ws.ID)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for _, rel := range paths {
		if ext, ok := attr.External[rel]; ok && !ext.Deleted {
			candidates = append(candidates, rel)
		}
	}
	hashes := diskHashes(ws, candidates)
	edited := map[string]bool{}
	for i, rel := range candidates {
		if hashes[i] != attr.External[rel].Hash {
			edited[rel] = true
		}
	}
	return edited, nil
}

// InvalidateDiscardedExternal brings the state in line with files that were just discarded, so
// the next Sync Now writes the DB version again.
//
// A file that Sync Now had written goes back to an older DB version. That version becomes the new
// baseline: keeping the discarded one would make sync believe the file is up to date and Deploy
// offer the old version to the DB, and an empty one would turn the file into a false conflict.
// The empty fingerprint forces a refetch.
//
// localVersion lists paths whose discard brought back a local edit (a staged one) instead of a DB
// version. Their baseline stays as it is, otherwise the next sync would overwrite that edit.
func (e *Engine) InvalidateDiscardedExternal(ws config.WorkspaceMapping, discardedPaths, untrackedPaths, localVersion map[string]bool) ([]DiscardedObject, error) {
	if len(discardedPaths) == 0 {
		return nil, nil
	}
	st, err := e.store.LoadState(ws.ID)
	if err != nil {
		return nil, err
	}
	attr, err := e.store.LoadAttribution(ws.ID)
	if err != nil {
		return nil, err
	}

	// Files that hold a DB version again, read in parallel before anything is changed.
	var restored []string
	for rel := range discardedPaths {
		if _, ok := attr.External[rel]; ok && !untrackedPaths[rel] && !localVersion[rel] {
			restored = append(restored, rel)
		}
	}
	type version struct{ hash, blob string }
	found := make([]version, len(restored))
	forEachParallel(len(restored), func(i int) {
		if data, err := os.ReadFile(ddl.AbsolutePath(ws.RepoPath, restored[i])); err == nil {
			found[i] = version{ddl.HashDDL(string(data)), ddl.GitBlobSHA1(string(data))}
		}
	})
	baseline := make(map[string]version, len(restored))
	for i, rel := range restored {
		if found[i].hash != "" {
			baseline[rel] = found[i]
		}
	}

	var done []DiscardedObject
	stateChanged := false
	for key, obj := range st.Objects {
		rel := obj.RelativePath
		if !discardedPaths[rel] {
			continue
		}
		if untrackedPaths[rel] {
			done = append(done, DiscardedObject{prev: obj})
			delete(st.Objects, key)
			stateChanged = true
			continue
		}
		base, ok := baseline[rel]
		if !ok && obj.Fingerprint == "" {
			continue
		}
		if ok {
			done = append(done, DiscardedObject{prev: obj})
			obj.ContentHash, obj.GitBlobSHA1 = base.hash, base.blob
		}
		obj.Fingerprint = ""
		st.Objects[key] = obj
		stateChanged = true
	}
	// The object was dropped in the DB. Track the restored file again, so the next sync removes it
	// once more instead of Deploy offering to recreate the object.
	for rel, base := range baseline {
		ext := attr.External[rel]
		if !ext.Deleted || ext.Ref == nil {
			continue
		}
		key := ext.Ref.Key()
		if _, exists := st.Objects[key]; exists {
			continue // the object lives on under another path
		}
		obj := state.TrackedObject{
			Key:          key,
			Ref:          *ext.Ref,
			RelativePath: rel,
			ContentHash:  base.hash,
			GitBlobSHA1:  base.blob,
			UpdatedAtMs:  ext.UpdatedAtMs,
		}
		st.Objects[key] = obj
		done = append(done, DiscardedObject{prev: obj, dropped: true})
		stateChanged = true
	}

	attrChanged := false
	for rel := range discardedPaths {
		if _, ok := attr.External[rel]; ok {
			delete(attr.External, rel)
			attrChanged = true
		}
		if _, ok := attr.Conflicts[rel]; ok {
			delete(attr.Conflicts, rel)
			attrChanged = true
		}
	}

	if stateChanged {
		if err := e.store.SaveState(st); err != nil {
			return nil, err
		}
		_, _ = e.RebuildIndex(ws.ID)
	}
	if attrChanged {
		if err := e.store.SaveAttribution(attr); err != nil {
			return nil, err
		}
	}
	return done, nil
}

// ReconcilePulled runs after Discard & Pull. When the pull delivers exactly the DB version that
// was discarded, the state from before the discard is right again. Without this, repositories
// that do not use .dbsync.lock would see those files as local changes to deploy.
func (e *Engine) ReconcilePulled(ws config.WorkspaceMapping, discarded []DiscardedObject) error {
	if len(discarded) == 0 {
		return nil
	}
	st, err := e.store.LoadState(ws.ID)
	if err != nil {
		return err
	}
	paths := make([]string, len(discarded))
	for i, d := range discarded {
		paths[i] = d.prev.RelativePath
	}
	hashes := diskHashes(ws, paths)
	changed := false
	for i, d := range discarded {
		switch {
		case d.dropped:
			if hashes[i] == "" && !fileExists(ddl.AbsolutePath(ws.RepoPath, paths[i])) {
				delete(st.Objects, d.prev.Key)
				changed = true
			}
		case hashes[i] == d.prev.ContentHash:
			st.Objects[d.prev.Key] = d.prev
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := e.store.SaveState(st); err != nil {
		return err
	}
	_, err = e.RebuildIndex(ws.ID)
	return err
}

// diskHashes hashes files in parallel; "" means the file is missing or unreadable.
func diskHashes(ws config.WorkspaceMapping, paths []string) []string {
	out := make([]string, len(paths))
	forEachParallel(len(paths), func(i int) {
		out[i], _ = readDiskHash(ddl.AbsolutePath(ws.RepoPath, paths[i]))
	})
	return out
}
