package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
)

// TrackedObject records the last synced snapshot of a managed database object.
type TrackedObject struct {
	Key          string        `json:"key"`
	Ref          ddl.ObjectRef `json:"ref"`
	RelativePath string        `json:"relativePath"`
	Fingerprint  string        `json:"fingerprint,omitempty"`
	ContentHash  string        `json:"contentHash"`
	GitBlobSHA1  string        `json:"gitBlobSha1,omitempty"`
	UpdatedAtMs  int64         `json:"updatedAtMs"`
}

// WorkspaceState holds the tracked object manifest for a single workspace.
type WorkspaceState struct {
	WorkspaceID  string                   `json:"workspaceId"`
	LastSyncedMs int64                    `json:"lastSyncedMs"`
	LastLockHash string                   `json:"lastLockHash,omitempty"`
	Objects      map[string]TrackedObject `json:"objects"`
}

// ExternalEntry tracks a file written or deleted by Sync Now / background polling.
// Stored separately in DBX_PLUGIN_DATA_DIR/attribution/ so large workspace state JSON stays lean.
type ExternalEntry struct {
	RelativePath string `json:"relativePath"`
	Hash         string `json:"hash,omitempty"`        // SHA-256 LF-normalized hash written by Sync Now
	GitBlobSHA1  string `json:"gitBlobSha1,omitempty"` // Git blob SHA-1 OID of LF-normalized content for instant ls-files --stage checks
	Deleted      bool   `json:"deleted,omitempty"`     // true when Sync Now deleted the file
	ObjectKey    string `json:"objectKey,omitempty"`
	// Ref is only set for deleted files, whose object is no longer in the workspace state.
	Ref         *ddl.ObjectRef `json:"ref,omitempty"`
	UpdatedAtMs int64          `json:"updatedAtMs"`
}

// ConflictEntry records a file where local My Changeset edits conflicted with DB changes during Sync Now.
type ConflictEntry struct {
	RelativePath string `json:"relativePath"`
	ObjectKey    string `json:"objectKey,omitempty"`
	LocalHash    string `json:"localHash,omitempty"`
	DBHash       string `json:"dbHash,omitempty"`
	Reason       string `json:"reason"` // "modified_in_both" | "added_in_both" | "dropped_in_db" | "renamed_file"
	UpdatedAtMs  int64  `json:"updatedAtMs"`
}

// Attribution holds per-workspace local changeset attribution (never committed to Git).
type Attribution struct {
	WorkspaceID string                   `json:"workspaceId"`
	External    map[string]ExternalEntry `json:"external"`
	Conflicts   map[string]ConflictEntry `json:"conflicts"`
}

type lockStatCache struct {
	modTimeNano int64
	size        int64
	summary     LockSummary
}

// Store persists workspace mappings and per-workspace sync states in DBX_PLUGIN_DATA_DIR.
// States are cached in memory so large 30k-object repos (10–20 MB state JSON) stay instant.
type Store struct {
	mu        sync.RWMutex
	baseDir   string
	cache     map[string]*WorkspaceState
	attrCache map[string]*Attribution
	lockCache map[string]lockStatCache
}

// NewStore creates a state store rooted at baseDir.
func NewStore(baseDir string) (*Store, error) {
	if baseDir == "" {
		return nil, errors.New("state store baseDir is required")
	}
	if err := os.MkdirAll(filepath.Join(baseDir, "states"), 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(baseDir, "attribution"), 0o700); err != nil {
		return nil, fmt.Errorf("create attribution dir: %w", err)
	}
	return &Store{
		baseDir:   baseDir,
		cache:     map[string]*WorkspaceState{},
		attrCache: map[string]*Attribution{},
		lockCache: map[string]lockStatCache{},
	}, nil
}

func (s *Store) workspacesPath() string {
	return filepath.Join(s.baseDir, "workspaces.json")
}

func (s *Store) statePath(workspaceID string) string {
	safe := sanitizeID(workspaceID)
	return filepath.Join(s.baseDir, "states", safe+".json")
}

func (s *Store) attributionPath(workspaceID string) string {
	safe := sanitizeID(workspaceID)
	return filepath.Join(s.baseDir, "attribution", safe+".json")
}

// ListWorkspaces loads all saved local workspace mappings.
func (s *Store) ListWorkspaces() ([]config.WorkspaceMapping, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	data, err := os.ReadFile(s.workspacesPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []config.WorkspaceMapping{}, nil
		}
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	var list []config.WorkspaceMapping
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	if list == nil {
		list = []config.WorkspaceMapping{}
	}
	return list, nil
}

// SaveWorkspaces persists all local workspace mappings atomically.
func (s *Store) SaveWorkspaces(list []config.WorkspaceMapping) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeJSONAtomic(s.workspacesPath(), list)
}

// UpsertWorkspace inserts or updates a workspace mapping by ID.
func (s *Store) UpsertWorkspace(ws config.WorkspaceMapping) error {
	list, err := s.ListWorkspaces()
	if err != nil {
		return err
	}
	found := false
	for i := range list {
		if list[i].ID == ws.ID {
			list[i] = ws
			found = true
			break
		}
	}
	if !found {
		list = append(list, ws)
	}
	return s.SaveWorkspaces(list)
}

// DeleteWorkspace removes a workspace mapping and its local sync state.
func (s *Store) DeleteWorkspace(workspaceID string) error {
	list, err := s.ListWorkspaces()
	if err != nil {
		return err
	}
	next := make([]config.WorkspaceMapping, 0, len(list))
	for _, ws := range list {
		if ws.ID != workspaceID {
			next = append(next, ws)
		}
	}
	if err := s.SaveWorkspaces(next); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.cache, workspaceID)
	delete(s.attrCache, workspaceID)
	defer s.mu.Unlock()
	if err := os.Remove(s.statePath(workspaceID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(s.attributionPath(workspaceID))
	return nil
}

// LoadState returns the tracked object manifest for a workspace (cached in memory).
func (s *Store) LoadState(workspaceID string) (*WorkspaceState, error) {
	s.mu.RLock()
	if cached, ok := s.cache[workspaceID]; ok {
		s.mu.RUnlock()
		return cached, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if cached, ok := s.cache[workspaceID]; ok {
		return cached, nil
	}
	data, err := os.ReadFile(s.statePath(workspaceID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			st := &WorkspaceState{
				WorkspaceID: workspaceID,
				Objects:     map[string]TrackedObject{},
			}
			s.cache[workspaceID] = st
			return st, nil
		}
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	var st WorkspaceState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	if st.Objects == nil {
		st.Objects = map[string]TrackedObject{}
	}
	st.WorkspaceID = workspaceID
	s.cache[workspaceID] = &st
	return &st, nil
}

// SaveState writes the tracked object manifest atomically (compact JSON for fast 30k-object persistence) and updates the cache.
func (s *Store) SaveState(st *WorkspaceState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st.LastSyncedMs = time.Now().UnixMilli()
	s.cache[st.WorkspaceID] = st
	return writeJSONCompactAtomic(s.statePath(st.WorkspaceID), st)
}

// LoadAttribution loads local changeset attribution metadata for a workspace (cached in memory).
func (s *Store) LoadAttribution(workspaceID string) (*Attribution, error) {
	s.mu.RLock()
	if cached, ok := s.attrCache[workspaceID]; ok {
		s.mu.RUnlock()
		return cached, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if cached, ok := s.attrCache[workspaceID]; ok {
		return cached, nil
	}
	data, err := os.ReadFile(s.attributionPath(workspaceID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			attr := &Attribution{
				WorkspaceID: workspaceID,
				External:    map[string]ExternalEntry{},
				Conflicts:   map[string]ConflictEntry{},
			}
			s.attrCache[workspaceID] = attr
			return attr, nil
		}
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	var attr Attribution
	if err := json.Unmarshal(data, &attr); err != nil {
		return nil, err
	}
	if attr.External == nil {
		attr.External = map[string]ExternalEntry{}
	}
	if attr.Conflicts == nil {
		attr.Conflicts = map[string]ConflictEntry{}
	}
	attr.WorkspaceID = workspaceID
	s.attrCache[workspaceID] = &attr
	return &attr, nil
}

// SaveAttribution persists per-workspace changeset attribution atomically and updates the cache.
func (s *Store) SaveAttribution(attr *Attribution) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if attr.External == nil {
		attr.External = map[string]ExternalEntry{}
	}
	if attr.Conflicts == nil {
		attr.Conflicts = map[string]ConflictEntry{}
	}
	s.attrCache[attr.WorkspaceID] = attr
	return writeJSONCompactAtomic(s.attributionPath(attr.WorkspaceID), attr)
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeJSONCompactAtomic(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func sanitizeID(id string) string {
	out := make([]byte, 0, len(id))
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			out = append(out, c)
		} else {
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "default"
	}
	return string(out)
}
