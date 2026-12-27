package state

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ngods/dbsync-dbx/internal/ddl"
)

const (
	LockFileName    = ".dbsync.lock"
	LockFileVersion = 1
)

// LockHeader describes portable metadata recorded on line 1 of .dbsync.lock.
// It intentionally excludes local-only fields (connectionId, workspaceId, absolute paths).
type LockHeader struct {
	Version         int    `json:"version"`
	Dialect         string `json:"dialect,omitempty"`
	DefaultDatabase string `json:"defaultDatabase,omitempty"`
}

// LockSummary provides lightweight metadata about a repository's .dbsync.lock.
type LockSummary struct {
	Exists          bool   `json:"exists"`
	ObjectCount     int    `json:"objectCount"`
	Dialect         string `json:"dialect,omitempty"`
	DefaultDatabase string `json:"defaultDatabase,omitempty"`
	FileHash        string `json:"fileHash,omitempty"`
}

// LockFile holds parsed portable entries from <repo>/.dbsync.lock.
type LockFile struct {
	Header      LockHeader
	Objects     map[string]TrackedObject
	FileHash    string
	ObjectCount int
}

// StagedPathChange describes one staged Git path used for commit-synced .dbsync.lock updates.
type StagedPathChange struct {
	Path     string
	OrigPath string
	Status   string // "A", "M", "D", "R", "C"
}

// LockFilePath returns the absolute path to <repoPath>/.dbsync.lock.
func LockFilePath(repoPath string) string {
	return filepath.Join(repoPath, LockFileName)
}

// IsLockFilePath reports whether a Git-relative path refers to .dbsync.lock.
func IsLockFilePath(relPath string) bool {
	return strings.EqualFold(filepath.ToSlash(strings.TrimSpace(relPath)), LockFileName)
}

func escapeTSV(s string) string {
	if !strings.ContainsAny(s, "\\\t\r\n") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func unescapeTSV(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '\\':
				b.WriteByte('\\')
				i++
				continue
			case 't':
				b.WriteByte('\t')
				i++
				continue
			case 'r':
				b.WriteByte('\r')
				i++
				continue
			case 'n':
				b.WriteByte('\n')
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseLockHeaderLine(line string) LockHeader {
	hdr := LockHeader{Version: LockFileVersion}
	parts := strings.Split(line, "\t")
	for _, p := range parts[1:] {
		if strings.HasPrefix(p, "dialect=") {
			hdr.Dialect = unescapeTSV(strings.TrimPrefix(p, "dialect="))
		} else if strings.HasPrefix(p, "defaultDatabase=") {
			hdr.DefaultDatabase = unescapeTSV(strings.TrimPrefix(p, "defaultDatabase="))
		}
	}
	return hdr
}

// ReadLockFile parses <repoPath>/.dbsync.lock into TrackedObjects.
// Returns (nil, false, nil) when the file does not exist.
func ReadLockFile(repoPath string) (*LockFile, bool, error) {
	if strings.TrimSpace(repoPath) == "" {
		return nil, false, nil
	}
	data, err := os.ReadFile(LockFilePath(repoPath))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read %s: %w", LockFileName, err)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	sum := sha256.Sum256(data)
	lf := &LockFile{
		Header:   LockHeader{Version: LockFileVersion},
		Objects:  map[string]TrackedObject{},
		FileHash: hex.EncodeToString(sum[:]),
	}

	nowMs := time.Now().UnixMilli()
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	firstLine := true
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if firstLine && strings.HasPrefix(line, "# dbsync-lock") {
				lf.Header = parseLockHeaderLine(line)
			}
			firstLine = false
			continue
		}
		firstLine = false
		fields := strings.Split(line, "\t")
		if len(fields) < 8 {
			continue
		}
		relPath := filepath.ToSlash(unescapeTSV(fields[0]))
		ref := ddl.ObjectRef{
			Database:  unescapeTSV(fields[1]),
			Schema:    unescapeTSV(fields[2]),
			Type:      ddl.ObjectType(unescapeTSV(fields[3])),
			Name:      unescapeTSV(fields[4]),
			Signature: unescapeTSV(fields[5]),
		}
		fp := unescapeTSV(fields[6])
		contentHash := unescapeTSV(fields[7])
		gitBlob := ""
		if len(fields) >= 9 {
			gitBlob = unescapeTSV(fields[8])
		}
		key := ref.Key()
		lf.Objects[key] = TrackedObject{
			Key:          key,
			Ref:          ref,
			RelativePath: relPath,
			Fingerprint:  fp,
			ContentHash:  contentHash,
			GitBlobSHA1:  gitBlob,
			UpdatedAtMs:  nowMs,
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, true, fmt.Errorf("scan %s: %w", LockFileName, err)
	}
	lf.ObjectCount = len(lf.Objects)
	return lf, true, nil
}

// ReadLockSummary returns cached lightweight metadata for <repoPath>/.dbsync.lock.
func (s *Store) ReadLockSummary(repoPath string) (LockSummary, error) {
	if strings.TrimSpace(repoPath) == "" {
		return LockSummary{}, nil
	}
	p := LockFilePath(repoPath)
	info, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.mu.Lock()
			delete(s.lockCache, repoPath)
			s.mu.Unlock()
			return LockSummary{Exists: false}, nil
		}
		return LockSummary{}, err
	}

	s.mu.RLock()
	cached, ok := s.lockCache[repoPath]
	s.mu.RUnlock()
	if ok && cached.modTimeNano == info.ModTime().UnixNano() && cached.size == info.Size() {
		return cached.summary, nil
	}

	lf, exists, err := ReadLockFile(repoPath)
	if err != nil {
		return LockSummary{}, err
	}
	if !exists || lf == nil {
		return LockSummary{Exists: false}, nil
	}
	sum := LockSummary{
		Exists:          true,
		ObjectCount:     lf.ObjectCount,
		Dialect:         lf.Header.Dialect,
		DefaultDatabase: lf.Header.DefaultDatabase,
		FileHash:        lf.FileHash,
	}
	s.mu.Lock()
	s.lockCache[repoPath] = lockStatCache{
		modTimeNano: info.ModTime().UnixNano(),
		size:        info.Size(),
		summary:     sum,
	}
	s.mu.Unlock()
	return sum, nil
}

// WriteLockFile serializes tracked objects into a sorted, 1-line-per-object TSV at <repoPath>/.dbsync.lock.
// Sorting makes git diffs minimal (1 changed line per changed object) and 3-way merge friendly.
func WriteLockFile(repoPath, dialect, defaultDatabase string, objects map[string]TrackedObject) (LockSummary, error) {
	if strings.TrimSpace(repoPath) == "" {
		return LockSummary{}, errors.New("repoPath is required")
	}
	if err := os.MkdirAll(repoPath, 0o755); err != nil {
		return LockSummary{}, err
	}

	list := make([]TrackedObject, 0, len(objects))
	for _, obj := range objects {
		if obj.RelativePath == "" {
			continue
		}
		list = append(list, obj)
	}
	sort.Slice(list, func(i, j int) bool {
		pi := filepath.ToSlash(list[i].RelativePath)
		pj := filepath.ToSlash(list[j].RelativePath)
		if pi != pj {
			return pi < pj
		}
		return list[i].Key < list[j].Key
	})

	var buf bytes.Buffer
	buf.Grow(len(list)*160 + 128)
	buf.WriteString("# dbsync-lock\tv1")
	if dialect != "" {
		buf.WriteString("\tdialect=")
		buf.WriteString(escapeTSV(dialect))
	}
	if defaultDatabase != "" {
		buf.WriteString("\tdefaultDatabase=")
		buf.WriteString(escapeTSV(defaultDatabase))
	}
	buf.WriteByte('\n')

	for _, obj := range list {
		buf.WriteString(escapeTSV(filepath.ToSlash(obj.RelativePath)))
		buf.WriteByte('\t')
		buf.WriteString(escapeTSV(obj.Ref.Database))
		buf.WriteByte('\t')
		buf.WriteString(escapeTSV(obj.Ref.Schema))
		buf.WriteByte('\t')
		buf.WriteString(escapeTSV(string(obj.Ref.Type)))
		buf.WriteByte('\t')
		buf.WriteString(escapeTSV(obj.Ref.Name))
		buf.WriteByte('\t')
		buf.WriteString(escapeTSV(obj.Ref.Signature))
		buf.WriteByte('\t')
		buf.WriteString(escapeTSV(obj.Fingerprint))
		buf.WriteByte('\t')
		buf.WriteString(escapeTSV(obj.ContentHash))
		buf.WriteByte('\t')
		buf.WriteString(escapeTSV(obj.GitBlobSHA1))
		buf.WriteByte('\n')
	}

	data := buf.Bytes()
	sum := sha256.Sum256(data)
	target := LockFilePath(repoPath)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return LockSummary{}, err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return LockSummary{}, err
	}

	return LockSummary{
		Exists:          true,
		ObjectCount:     len(list),
		Dialect:         dialect,
		DefaultDatabase: defaultDatabase,
		FileHash:        hex.EncodeToString(sum[:]),
	}, nil
}

// SyncLockFileForStaged updates <repoPath>/.dbsync.lock ONLY for the staged SQL paths being committed.
// This ensures partial/selective commits (e.g. My Changeset only) never leak unstaged External DB
// fingerprints into .dbsync.lock.
//
// When .dbsync.lock does not exist yet:
//   - If hasHEAD is false (initial bootstrap commit), creates .dbsync.lock from all staged SQL files.
//   - If hasHEAD is true (existing repo without a lockfile yet), does NOT create a misleading partial
//     1-line lockfile; users can generate the full lockfile via the explicit Sync Lockfile action.
func (s *Store) SyncLockFileForStaged(
	workspaceID, repoPath, dialect, defaultDatabase string,
	hasHEAD bool,
	staged []StagedPathChange,
) (updated bool, summary LockSummary, err error) {
	existing, exists, err := ReadLockFile(repoPath)
	if err != nil {
		return false, LockSummary{}, err
	}
	if !exists && hasHEAD {
		// Existing repo that hasn't generated .dbsync.lock yet — don't write an incomplete partial lockfile.
		return false, LockSummary{Exists: false}, nil
	}

	st, err := s.LoadState(workspaceID)
	if err != nil {
		return false, LockSummary{}, err
	}

	lockObjs := map[string]TrackedObject{}
	hdrDialect := dialect
	hdrDefaultDB := defaultDatabase
	prevHash := ""
	if exists && existing != nil {
		for k, v := range existing.Objects {
			lockObjs[k] = v
		}
		if hdrDialect == "" {
			hdrDialect = existing.Header.Dialect
		}
		if hdrDefaultDB == "" {
			hdrDefaultDB = existing.Header.DefaultDatabase
		}
		prevHash = existing.FileHash
	}

	localByPath := make(map[string]TrackedObject, len(st.Objects))
	for _, obj := range st.Objects {
		if obj.RelativePath != "" {
			localByPath[strings.ToLower(filepath.ToSlash(obj.RelativePath))] = obj
		}
	}

	lockByPath := make(map[string][]string, len(lockObjs))
	for k, obj := range lockObjs {
		low := strings.ToLower(filepath.ToSlash(obj.RelativePath))
		lockByPath[low] = append(lockByPath[low], k)
	}
	deleteByPath := func(rel string) bool {
		low := strings.ToLower(filepath.ToSlash(rel))
		removed := false
		for _, k := range lockByPath[low] {
			if obj, ok := lockObjs[k]; ok && strings.ToLower(filepath.ToSlash(obj.RelativePath)) == low {
				delete(lockObjs, k)
				removed = true
			}
		}
		delete(lockByPath, low)
		return removed
	}

	touched := false
	for _, ch := range staged {
		normPath := filepath.ToSlash(ch.Path)
		if IsLockFilePath(normPath) || !strings.HasSuffix(strings.ToLower(normPath), ".sql") {
			continue
		}
		if ch.OrigPath != "" {
			if deleteByPath(ch.OrigPath) {
				touched = true
			}
		}
		if strings.EqualFold(ch.Status, "D") {
			if deleteByPath(normPath) {
				touched = true
			}
			continue
		}
		if obj, ok := localByPath[strings.ToLower(normPath)]; ok {
			deleteByPath(normPath)
			lockObjs[obj.Key] = obj
			low := strings.ToLower(normPath)
			lockByPath[low] = append(lockByPath[low], obj.Key)
			touched = true
		}
	}

	if !touched {
		if exists && existing != nil {
			return false, LockSummary{
				Exists:          true,
				ObjectCount:     existing.ObjectCount,
				Dialect:         existing.Header.Dialect,
				DefaultDatabase: existing.Header.DefaultDatabase,
				FileHash:        existing.FileHash,
			}, nil
		}
		return false, LockSummary{Exists: false}, nil
	}

	// Upgrade entries that only differ by fingerprint format, so new clones skip the one-time
	// refetch. Content is identical, hence nothing unstaged leaks into the lockfile.
	for k, lockObj := range lockObjs {
		if obj, ok := st.Objects[k]; ok && obj.ContentHash == lockObj.ContentHash && obj.RelativePath == lockObj.RelativePath &&
			ddl.NewerFingerprint(obj.Fingerprint, lockObj.Fingerprint) {
			lockObj.Fingerprint = obj.Fingerprint
			lockObjs[k] = lockObj
		}
	}

	summary, err = WriteLockFile(repoPath, hdrDialect, hdrDefaultDB, lockObjs)
	if err != nil {
		return false, LockSummary{}, err
	}
	// Refresh cached stat and stamp LastLockHash so we don't immediately re-merge our own write.
	_, _ = s.ReadLockSummary(repoPath)
	if summary.FileHash != "" && st.LastLockHash != summary.FileHash {
		st.LastLockHash = summary.FileHash
		_ = s.SaveState(st)
	}
	return summary.FileHash != prevHash || !exists, summary, nil
}

// ExportFullLockFile writes all tracked objects from local workspace state to <repoPath>/.dbsync.lock.
func (s *Store) ExportFullLockFile(workspaceID, repoPath, dialect, defaultDatabase string) (LockSummary, error) {
	st, err := s.LoadState(workspaceID)
	if err != nil {
		return LockSummary{}, err
	}
	summary, err := WriteLockFile(repoPath, dialect, defaultDatabase, st.Objects)
	if err != nil {
		return LockSummary{}, err
	}
	_, _ = s.ReadLockSummary(repoPath)
	if summary.FileHash != "" {
		st.LastLockHash = summary.FileHash
		if err := s.SaveState(st); err != nil {
			return summary, err
		}
	}
	return summary, nil
}

// HydrateOrMergeFromLock keeps local workspace state in sync with <repoPath>/.dbsync.lock
// for shared-DB teams:
//   - When local state is empty (new developer after git clone): hydrates all objects immediately
//     so Fuzzy Finder, Deploy Drift, and incremental delta Sync Now work with 0 initial full sync.
//   - When local state already exists and .dbsync.lock changed (e.g. after git pull / checkout):
//     performs a smart merge that updates clean paths from .dbsync.lock while preserving local state
//     entries for dirty/uncommitted working-tree paths (so uncommitted realtime DDL edits are never
//     reverted into false conflicts).
func (s *Store) HydrateOrMergeFromLock(
	workspaceID, repoPath string,
	dirtyPaths map[string]bool,
) (changed bool, mergedCount int, summary LockSummary, err error) {
	summary, err = s.ReadLockSummary(repoPath)
	if err != nil || !summary.Exists {
		return false, 0, summary, err
	}
	st, err := s.LoadState(workspaceID)
	if err != nil {
		return false, 0, summary, err
	}
	if len(st.Objects) > 0 && st.LastLockHash == summary.FileHash {
		return false, 0, summary, nil
	}

	lf, exists, err := ReadLockFile(repoPath)
	if err != nil || !exists || lf == nil {
		return false, 0, summary, err
	}

	// Empty local state (fresh clone / new workspace): full hydrate.
	if len(st.Objects) == 0 {
		next := make(map[string]TrackedObject, len(lf.Objects))
		for k, v := range lf.Objects {
			next[k] = v
		}
		st.Objects = next
		st.LastLockHash = lf.FileHash
		if err := s.SaveState(st); err != nil {
			return false, 0, summary, err
		}
		return true, len(next), summary, nil
	}

	// Non-empty local state & lockfile changed (pull / checkout): smart merge preserving dirty paths.
	lowerDirty := make(map[string]bool, len(dirtyPaths))
	for p := range dirtyPaths {
		lowerDirty[strings.ToLower(filepath.ToSlash(p))] = true
	}

	next := make(map[string]TrackedObject, len(lf.Objects))
	preservedDirtyPaths := make(map[string]bool)
	renamedTriggers := make(map[string]bool) // old keys of PG triggers whose file was renamed locally
	for k, prev := range st.Objects {
		low := strings.ToLower(filepath.ToSlash(prev.RelativePath))
		if low != "" && lowerDirty[low] {
			next[k] = prev
			preservedDirtyPaths[low] = true
			if prev.Ref.Type == ddl.TypeTrigger && prev.Ref.Signature != "" {
				renamedTriggers[prev.Ref.LegacyTriggerKey()] = true
			}
		}
	}

	merged := 0
	for k, lockObj := range lf.Objects {
		low := strings.ToLower(filepath.ToSlash(lockObj.RelativePath))
		if low != "" && preservedDirtyPaths[low] {
			continue
		}
		prev, ok := st.Objects[k]
		if !ok && renamedTriggers[k] && lowerDirty[low] {
			// A teammate's lockfile still has the old name of a trigger whose rename is not committed
			// here yet. Its old file is gone, so Deploy would offer to drop the trigger.
			continue
		}
		if ok && prev.ContentHash == lockObj.ContentHash && prev.RelativePath == lockObj.RelativePath &&
			ddl.NewerFingerprint(prev.Fingerprint, lockObj.Fingerprint) {
			// Same content, but the lockfile still has the older fingerprint format: taking it
			// would trigger the one-time refetch again after every pull.
			lockObj.Fingerprint = prev.Fingerprint
		}
		if !ok ||
			prev.Fingerprint != lockObj.Fingerprint ||
			prev.ContentHash != lockObj.ContentHash ||
			prev.GitBlobSHA1 != lockObj.GitBlobSHA1 ||
			prev.RelativePath != lockObj.RelativePath {
			merged++
		}
		next[k] = lockObj
	}
	for k := range st.Objects {
		if _, kept := next[k]; !kept {
			merged++
		}
	}

	st.Objects = next
	st.LastLockHash = lf.FileHash
	if err := s.SaveState(st); err != nil {
		return false, 0, summary, err
	}
	return true, merged, summary, nil
}
