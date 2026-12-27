package sync

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/state"
)

// FileFailure describes one file that could not be written or removed during a sync.
type FileFailure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

const writeWorkers = 8

// writeTask is one file to write plus the state entries to record once it is on disk.
type writeTask struct {
	absPath   string
	relPath   string
	content   []byte
	overwrite bool
	objs      []state.TrackedObject
	err       error
}

// forEachParallel runs fn(0..n-1) on a bounded worker pool.
func forEachParallel(n int, fn func(i int)) {
	workers := min(writeWorkers, n)
	if workers <= 1 {
		for i := 0; i < n; i++ {
			fn(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// preparedObject holds the per-object work that needs no shared state: normalized DDL, hashes
// and what is on disk right now.
type preparedObject struct {
	allowed  bool
	key      string
	normDDL  string
	hash     string
	blobSHA1 string // only set when the object may be written
	relPath  string
	absPath  string
	onDisk   bool
	diskHash string // only set when needed to protect local edits; "" if unreadable
}

// prepareObjects normalizes objects and inspects their files in parallel. These file reads
// dominate a delta sync, and doing them concurrently pays for the temp + rename in replaceFile.
// It only reads st, and holds no lock.
func prepareObjects(
	ws config.WorkspaceMapping,
	cfg config.TeamConfig,
	objects []ddl.SchemaObject,
	st *state.WorkspaceState,
	origin string,
	clashes map[string]string,
	pathOf func(ddl.ObjectRef) string,
) []preparedObject {
	out := make([]preparedObject, len(objects))
	forEachParallel(len(objects), func(i int) {
		obj, p := &objects[i], &out[i]
		if !cfg.AllowsSchemaInDB(obj.Ref.Database, obj.Ref.Schema) || !cfg.AllowsObjectType(string(obj.Ref.Type)) || !cfg.AllowsObjectName(obj.Ref.Name) {
			return
		}
		p.allowed = true
		p.key = obj.Ref.Key()
		p.normDDL = ddl.NormalizeDDL(obj.DDL, cfg.Dialect, obj.Ref.Type, cfg.Normalization)
		p.hash = ddl.HashDDL(p.normDDL)
		suffix, clash := clashes[p.key]
		p.relPath = ddl.AddPathSuffix(pathOf(obj.Ref), suffix)
		p.absPath = ddl.AbsolutePath(ws.RepoPath, p.relPath)
		p.onDisk = fileExists(p.absPath)
		if prev, ok := st.Objects[p.key]; ok && p.onDisk && prev.ContentHash == p.hash && prev.RelativePath == p.relPath && !clash {
			return // unchanged, nothing to write
		}
		p.blobSHA1 = ddl.GitBlobSHA1(p.normDDL)
		if (origin == OriginExternal || clash) && p.onDisk {
			p.diskHash, _ = readDiskHash(p.absPath)
		}
	})
	return out
}

// writeFiles writes all tasks with a bounded worker pool (much faster on Windows NTFS) and
// stores each result in task.err. It takes no engine or store lock.
func writeFiles(tasks []*writeTask) {
	forEachParallel(len(tasks), func(i int) {
		t := tasks[i]
		if t.overwrite {
			t.err = replaceFile(t.absPath, t.content)
		} else {
			t.err = createFile(t.absPath, t.content)
		}
	})
}

// createFile writes a file that does not exist yet. There is no previous content to protect,
// so it skips the temp file and only cleans up a partial write.
func createFile(path string, content []byte) error {
	err := os.WriteFile(path, content, 0o644)
	if err != nil {
		if info, serr := os.Stat(path); serr == nil && info.Mode().IsRegular() {
			_ = os.Remove(path)
		}
	}
	return err
}

// replaceFile overwrites an existing file through temp + rename, so a failed write (disk full,
// crash) never leaves a truncated SQL file behind.
func replaceFile(path string, content []byte) error {
	tmp := path + ".dbsync-tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// deletedEntry marks a file that Sync Now removed. It keeps the object reference so that a later
// discard can track the restored file again.
func deletedEntry(obj state.TrackedObject, nowMs int64) state.ExternalEntry {
	ref := obj.Ref
	return state.ExternalEntry{
		RelativePath: obj.RelativePath,
		Deleted:      true,
		ObjectKey:    obj.Key,
		Ref:          &ref,
		UpdatedAtMs:  nowMs,
	}
}

// removeMovedFile deletes the file an object used before its path changed. The file is kept when
// it no longer holds what sync wrote there: it is a local edit or now belongs to another object.
// shared means another tracked object uses the same path, so only the exact content of prev counts.
func removeMovedFile(ws config.WorkspaceMapping, cfg config.TeamConfig, attr *state.Attribution, prev state.TrackedObject, shared bool) bool {
	abs := ddl.AbsolutePath(ws.RepoPath, prev.RelativePath)
	diskHash, err := readDiskHash(abs)
	if err != nil || (diskHash != prev.ContentHash && (shared || !matchesExternalHash(attr, prev.RelativePath, diskHash))) {
		return false
	}
	if err := os.Remove(abs); err != nil {
		return false
	}
	cleanEmptyDirs(filepath.Dir(abs), cfg.RootDir(ws.RepoPath))
	return true
}

// deleteTracked removes dropped objects from disk, state and attribution, and reports whether
// attribution changed. Local edits become conflicts; files that cannot be removed are reported
// in report.Failed and stay tracked so the next sync retries them.
func deleteTracked(
	ws config.WorkspaceMapping,
	cfg config.TeamConfig,
	st *state.WorkspaceState,
	attr *state.Attribution,
	keys []string,
	origin string,
	report *SyncReport,
) (attrChanged bool) {
	if len(keys) == 0 {
		return false
	}
	nowMs := time.Now().UnixMilli()
	rootDir := cfg.RootDir(ws.RepoPath)

	// A path may still belong to a live object (names differing only by case, or a key that
	// changed format). Forget the dropped key then, but keep the file.
	doomed := make(map[string]struct{}, len(keys))
	pathInUse := make(map[string]bool, len(keys))
	for _, key := range keys {
		doomed[key] = struct{}{}
		pathInUse[strings.ToLower(st.Objects[key].RelativePath)] = false
	}
	for key, obj := range st.Objects {
		if _, dropped := doomed[key]; dropped {
			continue
		}
		low := strings.ToLower(obj.RelativePath)
		if _, shared := pathInUse[low]; shared {
			pathInUse[low] = true
		}
	}

	for _, key := range keys {
		prev, ok := st.Objects[key]
		if !ok {
			continue
		}
		if pathInUse[strings.ToLower(prev.RelativePath)] {
			delete(st.Objects, key)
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
		if err := os.Remove(absPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			report.Failed = append(report.Failed, FileFailure{Path: prev.RelativePath, Error: err.Error()})
			continue
		}
		cleanEmptyDirs(filepath.Dir(absPath), rootDir)
		report.Deleted = append(report.Deleted, prev.RelativePath)
		delete(st.Objects, key)
		if origin == OriginExternal {
			attr.External[prev.RelativePath] = deletedEntry(prev, nowMs)
			delete(attr.Conflicts, prev.RelativePath)
			attrChanged = true
			continue
		}
		if _, ok := attr.External[prev.RelativePath]; ok {
			delete(attr.External, prev.RelativePath)
			attrChanged = true
		}
		if _, ok := attr.Conflicts[prev.RelativePath]; ok {
			delete(attr.Conflicts, prev.RelativePath)
			attrChanged = true
		}
	}
	return attrChanged
}
