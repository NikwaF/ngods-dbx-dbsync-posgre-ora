package sync

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/state"
)

// Reasons a sync holds deletions back until the user confirms them.
const (
	DeleteReasonNoMatch    = "no_match"          // none of the tracked objects were seen in the DB
	DeleteReasonMass       = "mass_delete"       // more than massDeletePercent of tracked objects
	DeleteReasonVisibility = "oracle_visibility" // ALL_OBJECTS hides objects after a revoked grant
)

const (
	massDeletePercent  = 10
	massDeleteMinCount = 5
	pendingSampleSize  = 20
)

// PendingDelete describes deletions that were held back and need confirmation.
type PendingDelete struct {
	Token    string   `json:"token"`
	Database string   `json:"database"`
	Reason   string   `json:"reason"`
	Count    int      `json:"count"`
	Tracked  int      `json:"tracked"`
	Sample   []string `json:"sample"`
}

type pendingDeleteSet struct {
	token string
	objs  []state.TrackedObject
}

// ErrPendingDeleteExpired is returned when the confirmed set is no longer the latest one.
var ErrPendingDeleteExpired = errors.New("the list of dropped objects has changed; run Sync Now again")

func deleteHoldReason(dialect string, tracked, deletes int) string {
	switch {
	case deletes == 0:
		return ""
	case deletes >= tracked:
		return DeleteReasonNoMatch
	case deletes >= massDeleteMinCount && deletes*100 > tracked*massDeletePercent:
		return DeleteReasonMass
	case dialect == config.DialectOracle:
		return DeleteReasonVisibility
	}
	return ""
}

// holdDeletes decides whether the deletions need confirmation. If so it remembers exactly which
// objects were listed, fills report.PendingDelete and returns true; nothing is deleted.
func (e *Engine) holdDeletes(workspaceID, database, dialect string, st *state.WorkspaceState, tracked int, keys []string, report *SyncReport) bool {
	reason := deleteHoldReason(dialect, tracked, len(keys))
	if reason == "" {
		return false
	}
	sort.Strings(keys)
	h := sha256.New()
	set := pendingDeleteSet{objs: make([]state.TrackedObject, 0, len(keys))}
	pd := &PendingDelete{Database: database, Reason: reason, Count: len(keys), Tracked: tracked, Sample: []string{}}
	for _, key := range keys {
		obj := st.Objects[key]
		h.Write([]byte(key))
		h.Write([]byte{0})
		set.objs = append(set.objs, obj)
		if len(pd.Sample) < pendingSampleSize {
			pd.Sample = append(pd.Sample, obj.RelativePath)
		}
	}
	set.token = hex.EncodeToString(h.Sum(nil))
	pd.Token = set.token

	e.seenMu.Lock()
	e.pendingDeletes[seenBufKey(workspaceID, database)] = set
	e.seenMu.Unlock()

	report.PendingDelete = pd
	report.SkippedDelete = true
	return true
}

// ConfirmPendingDeletes applies deletions the user approved. Objects synced again since the list
// was shown are left alone.
func (e *Engine) ConfirmPendingDeletes(ws config.WorkspaceMapping, cfg config.TeamConfig, database, token string) (*SyncReport, error) {
	k := seenBufKey(ws.ID, database)
	e.seenMu.Lock()
	set, ok := e.pendingDeletes[k]
	if !ok || token == "" || set.token != token {
		e.seenMu.Unlock()
		return nil, ErrPendingDeleteExpired
	}
	delete(e.pendingDeletes, k)
	e.seenMu.Unlock()

	st, err := e.store.LoadState(ws.ID)
	if err != nil {
		return nil, err
	}
	attr, err := e.store.LoadAttribution(ws.ID)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(set.objs))
	for _, was := range set.objs {
		now, ok := st.Objects[was.Key]
		if ok && now.Fingerprint == was.Fingerprint && now.ContentHash == was.ContentHash && now.RelativePath == was.RelativePath {
			keys = append(keys, was.Key)
		}
	}
	report := &SyncReport{WorkspaceID: ws.ID, Added: []string{}, Updated: []string{}, Deleted: []string{}, Conflicts: []string{}}
	attrChanged := deleteTracked(ws, cfg, st, attr, keys, OriginExternal, report)
	if err := e.store.SaveState(st); err != nil {
		return nil, err
	}
	if attrChanged {
		if err := e.store.SaveAttribution(attr); err != nil {
			return nil, err
		}
	}
	if _, err := e.RebuildIndex(ws.ID); err != nil {
		return nil, err
	}
	return report, nil
}
