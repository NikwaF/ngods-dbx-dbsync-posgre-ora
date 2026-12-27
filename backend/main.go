package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/creds"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/deploy"
	"github.com/ngods/dbsync-dbx/internal/fuzzy"
	gitpkg "github.com/ngods/dbsync-dbx/internal/git"
	"github.com/ngods/dbsync-dbx/internal/state"
	dbsync "github.com/ngods/dbsync-dbx/internal/sync"
	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

const (
	pluginID      = "io.ngods.dbsync"
	pluginVersion = "0.1.30"
)

type plugin struct {
	store      *state.Store
	engine     *dbsync.Engine
	git        *gitpkg.Service
	emitterMu  sync.Mutex
	emitter    *dbxpluginsdk.Emitter
	obsMu      sync.Mutex
	seenObs    map[uint64]struct{}
	obsOrder   []uint64
	driftMu    sync.RWMutex
	driftCache map[string]*deploy.DriftReport
}

func newPlugin() (*plugin, error) {
	dataDir, err := dbxpluginsdk.EnsureDataDir()
	if err != nil {
		// Allow running outside DBX host (e.g., dev tests) using a local user config dir.
		home, herr := os.UserConfigDir()
		if herr != nil {
			home = os.TempDir()
		}
		dataDir = filepath.Join(home, "io.ngods.dbsync")
	}
	store, err := state.NewStore(dataDir)
	if err != nil {
		return nil, err
	}
	p := &plugin{
		store:      store,
		git:        gitpkg.NewService(),
		seenObs:    map[uint64]struct{}{},
		driftCache: map[string]*deploy.DriftReport{},
	}
	p.engine = dbsync.NewEngine(store, p.onDebouncedDDL)

	// Warm fuzzy indexes from persisted state asynchronously so sidecar cold-start is instant (<10ms).
	go func() {
		if workspaces, err := store.ListWorkspaces(); err == nil {
			for _, ws := range workspaces {
				if cfg, _, cerr := config.LoadTeamConfig(ws.RepoPath, ws.Dialect); cerr == nil && cfg.LockfileEnabled() {
					if st, serr := store.LoadState(ws.ID); serr == nil && len(st.Objects) == 0 {
						_, _, _, _ = store.HydrateOrMergeFromLock(ws.ID, ws.RepoPath, nil)
					}
				}
				_, _ = p.engine.RebuildIndex(ws.ID)
			}
		}
	}()
	return p, nil
}

func (p *plugin) setEmitter(em *dbxpluginsdk.Emitter) {
	if em == nil {
		return
	}
	p.emitterMu.Lock()
	p.emitter = em
	p.emitterMu.Unlock()
}

func (p *plugin) emit(method string, payload any) {
	p.emitterMu.Lock()
	em := p.emitter
	p.emitterMu.Unlock()
	if em != nil {
		if err := em.Event(method, payload); err != nil {
			fmt.Fprintf(os.Stderr, "[dbsync] emit %s error: %s\n", method, err.Message)
		}
	}
}

func (p *plugin) onDebouncedDDL(workspaceID string, pending []dbsync.PendingEvent) {
	p.emit("dbsync/ddlDetected", map[string]any{
		"workspaceId": workspaceID,
		"events":      pending,
		"tsMs":        time.Now().UnixMilli(),
	})
}

func (p *plugin) Handle(
	_ dbxpluginsdk.RequestContext,
	method string,
	params json.RawMessage,
	emitter *dbxpluginsdk.Emitter,
) (any, *dbxpluginsdk.PluginError) {
	p.setEmitter(emitter)

	switch method {
	case "dbsync/ping":
		workspaces, _ := p.store.ListWorkspaces()
		return map[string]any{
			"ok":             true,
			"plugin":         pluginID,
			"version":        pluginVersion,
			"runtime":        "go",
			"dataDir":        dbxpluginsdk.DataDir(),
			"workspaceCount": len(workspaces),
		}, nil

	// --- Workspace mappings ---
	case "dbsync/workspaces/list":
		list, err := p.store.ListWorkspaces()
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"workspaces": list}, nil

	case "dbsync/workspaces/save":
		var ws config.WorkspaceMapping
		if err := json.Unmarshal(params, &ws); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid workspace mapping")
		}
		ws.RepoPath = config.CleanRepoPath(ws.RepoPath)
		if ws.ID == "" || ws.ConnectionID == "" || ws.RepoPath == "" {
			return nil, dbxpluginsdk.NewError(-32602, "id, connectionId, and repoPath are required")
		}
		if ws.PollingSeconds <= 0 {
			ws.PollingSeconds = 60
		}
		if err := p.store.UpsertWorkspace(ws); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		hydrated := false
		hydratedCount := 0
		if cfg, _, cerr := config.LoadTeamConfig(ws.RepoPath, ws.Dialect); cerr == nil && cfg.LockfileEnabled() {
			if st, serr := p.store.LoadState(ws.ID); serr == nil && len(st.Objects) == 0 {
				hydrated, hydratedCount, _, _ = p.store.HydrateOrMergeFromLock(ws.ID, ws.RepoPath, nil)
			}
		}
		_, _ = p.engine.RebuildIndex(ws.ID)
		return map[string]any{
			"ok":            true,
			"workspace":     ws,
			"hydrated":      hydrated,
			"hydratedCount": hydratedCount,
		}, nil

	case "dbsync/workspaces/delete":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		if err := p.store.DeleteWorkspace(req.WorkspaceID); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		p.driftMu.Lock()
		delete(p.driftCache, req.WorkspaceID)
		p.driftMu.Unlock()
		_ = creds.Delete(req.WorkspaceID)
		return map[string]any{"ok": true}, nil

	case "dbsync/state/summary":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		var lockSum state.LockSummary
		lockEnabled := true
		hydrated := false
		if ws, cfg, _, perr := p.loadContext(req.WorkspaceID); perr == nil {
			lockEnabled = cfg.LockfileEnabled()
			if lockEnabled {
				if st0, serr := p.store.LoadState(req.WorkspaceID); serr == nil && len(st0.Objects) == 0 {
					var merged int
					hydrated, merged, lockSum, _ = p.store.HydrateOrMergeFromLock(ws.ID, ws.RepoPath, nil)
					if hydrated && merged > 0 {
						_, _ = p.engine.RebuildIndex(ws.ID)
					}
				} else {
					lockSum, _ = p.store.ReadLockSummary(ws.RepoPath)
				}
			} else {
				lockSum, _ = p.store.ReadLockSummary(ws.RepoPath)
			}
		}
		st, err := p.store.LoadState(req.WorkspaceID)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{
			"lastSyncedMs":    st.LastSyncedMs,
			"objectCount":     len(st.Objects),
			"lockEnabled":     lockEnabled,
			"lockExists":      lockSum.Exists,
			"lockObjectCount": lockSum.ObjectCount,
			"hydrated":        hydrated,
		}, nil

	case "dbsync/lockfile/export":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		sum, err := p.store.ExportFullLockFile(ws.ID, ws.RepoPath, cfg.Dialect, ws.DefaultDatabase)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true, "summary": sum}, nil

	// --- .dbsync.json team config ---
	case "dbsync/config/get":
		var req struct {
			RepoPath string `json:"repoPath"`
			Dialect  string `json:"dialect"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.RepoPath == "" {
			return nil, dbxpluginsdk.NewError(-32602, "repoPath is required")
		}
		cleaned := config.CleanRepoPath(req.RepoPath)
		cfg, exists, err := config.LoadTeamConfig(cleaned, req.Dialect)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		lockSum, _ := p.store.ReadLockSummary(cleaned)
		return map[string]any{"config": cfg, "exists": exists, "lockSummary": lockSum}, nil

	case "dbsync/config/save":
		var req struct {
			RepoPath string            `json:"repoPath"`
			Config   config.TeamConfig `json:"config"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.RepoPath == "" {
			return nil, dbxpluginsdk.NewError(-32602, "repoPath and config are required")
		}
		if err := config.SaveTeamConfig(req.RepoPath, req.Config); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true, "config": req.Config}, nil

	// --- Sync planning & ingestion (Host API queryData workflow) ---
	case "dbsync/plan/discovery":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Database    string `json:"database"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid params")
		}
		ws, _, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		steps := []dbsync.QueryStep{}
		if dbStep := planner.ListDatabasesQuery(); dbStep != nil {
			steps = append(steps, *dbStep)
		}
		dbName := req.Database
		if dbName == "" {
			dbName = ws.DefaultDatabase
		}
		steps = append(steps, planner.ListSchemasQuery(dbName))
		return map[string]any{"steps": steps}, nil

	case "dbsync/plan/fingerprints":
		var req struct {
			WorkspaceID string   `json:"workspaceId"`
			Database    string   `json:"database"`
			Schemas     []string `json:"schemas"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid params")
		}
		_, cfg, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		schemas := filterAllowedSchemas(cfg, req.Database, req.Schemas)
		var steps []dbsync.QueryStep
		var single *dbsync.QueryStep
		if mp, ok := planner.(dbsync.MultiFingerprintPlanner); ok {
			steps = mp.BuildFingerprintSteps(cfg, req.Database, schemas)
		} else {
			single = planner.BuildFingerprintQuery(cfg, req.Database, schemas)
			if single != nil {
				steps = []dbsync.QueryStep{*single}
			}
		}
		return map[string]any{"step": single, "steps": steps, "schemas": schemas}, nil

	case "dbsync/fp/begin":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Database    string `json:"database"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		if ws, cfg, _, perr := p.loadContext(req.WorkspaceID); perr == nil && cfg.LockfileEnabled() {
			// Ensure local state is hydrated/merged if user pulled .dbsync.lock in terminal before Sync Now.
			if sum, serr := p.store.ReadLockSummary(ws.RepoPath); serr == nil && sum.Exists {
				if st0, stErr := p.store.LoadState(ws.ID); stErr == nil && (len(st0.Objects) == 0 || st0.LastLockHash != sum.FileHash) {
					var dirty map[string]bool
					if gst, gerr := p.git.Status(context.Background(), ws.RepoPath); gerr == nil && gst.IsRepo {
						dirty = make(map[string]bool, len(gst.Staged)+len(gst.Unstaged))
						for _, ch := range gst.Staged {
							dirty[ch.Path] = true
						}
						for _, ch := range gst.Unstaged {
							dirty[ch.Path] = true
						}
					}
					p.syncLockState(ws, cfg, dirty)
				}
			}
		}
		p.engine.ResetFingerprintBuffer(req.WorkspaceID, req.Database)
		return map[string]any{"ok": true}, nil

	case "dbsync/fp/push":
		var req struct {
			WorkspaceID string             `json:"workspaceId"`
			Database    string             `json:"database"`
			Result      dbsync.QueryResult `json:"result"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId and result are required")
		}
		_, _, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		fps, err := planner.ParseFingerprints(req.Database, req.Result)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		p.engine.PushFingerprints(req.WorkspaceID, req.Database, fps)
		return map[string]any{"ok": true, "count": len(fps)}, nil

	case "dbsync/fp/diff":
		var req struct {
			WorkspaceID string   `json:"workspaceId"`
			Database    string   `json:"database"`
			Schemas     []string `json:"schemas"`
			Complete    bool     `json:"complete"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		schemas := filterAllowedSchemas(cfg, req.Database, req.Schemas)
		changedRefs, totalCount, err := p.engine.ComputeFingerprintDiff(ws.ID, req.Database, cfg, req.Complete)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		if len(changedRefs) == 0 {
			return map[string]any{
				"changedCount":   0,
				"totalCount":     totalCount,
				"useFullCatalog": false,
				"steps":          []dbsync.QueryStep{},
			}, nil
		}
		// For PostgreSQL, small/medium deltas (<=2000) use chunked selective IN-lists,
		// while larger deltas (>2000, e.g. initial sync) fall back to batched full catalog queries.
		// For Oracle, OraclePlanner.BuildCatalogPlan decides per object type (and ALWAYS batches
		// ALL_SOURCE by (OWNER, TYPE, NAME IN (...)) so huge schemas with >1M source lines never
		// hit MAX_PAGES=200 or trigger full table re-fetches when only routines/triggers changed).
		useFull := cfg.Dialect != config.DialectOracle && len(changedRefs) > 2000
		var steps []dbsync.QueryStep
		if !useFull {
			steps = planner.BuildCatalogPlan(cfg, req.Database, schemas, changedRefs)
		}
		return map[string]any{
			"changedCount":   len(changedRefs),
			"totalCount":     totalCount,
			"useFullCatalog": useFull,
			"steps":          steps,
		}, nil

	case "dbsync/plan/verifyDrop":
		var req struct {
			WorkspaceID string        `json:"workspaceId"`
			Database    string        `json:"database"`
			Parsed      ddl.ParsedDDL `json:"parsed"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId and parsed are required")
		}
		ws, _, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		dbName := req.Database
		if dbName == "" {
			dbName = ws.DefaultDatabase
		}
		vp, ok := planner.(dbsync.VerifyExistsPlanner)
		if !ok {
			return map[string]any{"step": nil}, nil
		}
		ref := req.Parsed.Ref(dbName)
		return map[string]any{"step": vp.BuildVerifyExistsQuery(dbName, ref)}, nil

	case "dbsync/apply/dropIfMissing":
		var req struct {
			WorkspaceID string        `json:"workspaceId"`
			Database    string        `json:"database"`
			Parsed      ddl.ParsedDDL `json:"parsed"`
			Origin      string        `json:"origin"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId and parsed are required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		dbName := req.Database
		if dbName == "" {
			dbName = ws.DefaultDatabase
		}
		ref := req.Parsed.Ref(dbName)
		origin := req.Origin
		if strings.TrimSpace(origin) == "" {
			origin = dbsync.OriginRealtime
		}
		removed, err := p.engine.RemoveDroppedObjectWithOrigin(ws, cfg, ref, origin)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		if removed == nil {
			removed = []string{}
		}
		return &dbsync.SyncReport{
			WorkspaceID: ws.ID,
			Added:       []string{},
			Updated:     []string{},
			Deleted:     removed,
		}, nil

	case "dbsync/observation/parse":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			ID          uint64 `json:"id"`
			Database    string `json:"database"`
			Schema      string `json:"schema"`
			SQL         string `json:"sql"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" || req.SQL == "" {
			return map[string]any{"matched": false}, nil
		}
		if req.ID != 0 && !p.markObservationSeen(req.ID) {
			return map[string]any{"matched": false, "duplicate": true}, nil
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return map[string]any{"matched": false}, nil
		}
		obsDB := req.Database
		// Oracle observations may report the SID/service name (e.g. "mcgpri") instead of workspace defaultDatabase.
		if cfg.Dialect == config.DialectOracle && ws.DefaultDatabase != "" {
			obsDB = ws.DefaultDatabase
		}
		defSchema := resolveDefaultSchema(cfg, obsDB, req.Schema)
		parsed := parseDDL(cfg, req.SQL, defSchema)
		if parsed == nil {
			return map[string]any{"matched": false}, nil
		}
		if cfg.Dialect != config.DialectOracle && obsDB != "" && !cfg.AllowsDatabase(obsDB) {
			return map[string]any{"matched": false}, nil
		}
		if parsed.Schema != "" && !cfg.AllowsSchemaInDB(obsDB, parsed.Schema) {
			return map[string]any{"matched": false}, nil
		}
		return map[string]any{
			"matched": true,
			"event": map[string]any{
				"database": obsDB,
				"parsed":   parsed,
			},
		}, nil

	case "dbsync/plan/catalog":
		var req struct {
			WorkspaceID       string             `json:"workspaceId"`
			Database          string             `json:"database"`
			Schemas           []string           `json:"schemas"`
			FingerprintResult *dbsync.QueryResult `json:"fingerprintResult,omitempty"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid params")
		}
		ws, cfg, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		schemas := filterAllowedSchemas(cfg, req.Database, req.Schemas)
		var changedRefs []ddl.ObjectRef
		if req.FingerprintResult != nil {
			fps, err := planner.ParseFingerprints(req.Database, *req.FingerprintResult)
			if err != nil {
				return nil, dbxpluginsdk.NewError(-32000, err.Error())
			}
			changedRefs, err = p.engine.DiffFingerprints(ws.ID, fps)
			if err != nil {
				return nil, dbxpluginsdk.NewError(-32000, err.Error())
			}
			if len(changedRefs) == 0 {
				return map[string]any{"steps": []dbsync.QueryStep{}, "changedCount": 0}, nil
			}
		}
		steps := planner.BuildCatalogPlan(cfg, req.Database, schemas, changedRefs)
		return map[string]any{"steps": steps, "schemas": schemas, "changedCount": len(changedRefs)}, nil

	case "dbsync/plan/targeted":
		var req struct {
			WorkspaceID string        `json:"workspaceId"`
			Database    string        `json:"database"`
			Parsed      ddl.ParsedDDL `json:"parsed"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid params")
		}
		ws, cfg, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		dbName := req.Database
		if dbName == "" {
			dbName = ws.DefaultDatabase
		}
		steps := planner.BuildTargetedPlan(cfg, dbName, req.Parsed)
		return map[string]any{"steps": steps}, nil

	case "dbsync/apply/begin":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Database    string `json:"database"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		p.engine.BeginSession(req.WorkspaceID, req.Database)
		p.engine.ResetTableBuffer(req.WorkspaceID, req.Database)
		p.engine.ResetStreamBuffer(req.WorkspaceID, req.Database)
		return map[string]any{"ok": true}, nil

	case "dbsync/stream/begin":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Database    string `json:"database"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		p.engine.ResetStreamBuffer(req.WorkspaceID, req.Database)
		return map[string]any{"ok": true}, nil

	case "dbsync/stream/push":
		var req struct {
			WorkspaceID string             `json:"workspaceId"`
			Database    string             `json:"database"`
			Result      dbsync.QueryResult `json:"result"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId and result are required")
		}
		p.engine.PushStreamChunk(req.WorkspaceID, req.Database, req.Result)
		return map[string]any{"ok": true, "rows": len(req.Result.Rows)}, nil

	case "dbsync/stream/flush":
		var req struct {
			WorkspaceID      string `json:"workspaceId"`
			Database         string `json:"database"`
			Origin           string `json:"origin"`
			SkipIndexRebuild bool   `json:"skipIndexRebuild"`
			SkipStateSave    bool   `json:"skipStateSave"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		results, _ := p.engine.TakeStreamBuffer(req.WorkspaceID, req.Database)
		if len(results) == 0 {
			return &dbsync.SyncReport{
				WorkspaceID: req.WorkspaceID,
				Added:       []string{},
				Updated:     []string{},
				Deleted:     []string{},
			}, nil
		}
		objs, complete, err := planner.ParseObjects(cfg, req.Database, results)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		report, err := p.engine.ApplySnapshotWithOrigin(ws, cfg, objs, false, complete, req.Origin, req.SkipIndexRebuild, req.SkipStateSave)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return report, nil

	case "dbsync/tables/begin":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Database    string `json:"database"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		p.engine.ResetTableBuffer(req.WorkspaceID, req.Database)
		return map[string]any{"ok": true}, nil

	case "dbsync/tables/push":
		var req struct {
			WorkspaceID string             `json:"workspaceId"`
			Database    string             `json:"database"`
			Result      dbsync.QueryResult `json:"result"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId and result are required")
		}
		p.engine.PushTableChunk(req.WorkspaceID, req.Database, req.Result)
		return map[string]any{"ok": true, "rows": len(req.Result.Rows)}, nil

	case "dbsync/tables/flush":
		var req struct {
			WorkspaceID   string `json:"workspaceId"`
			Database      string `json:"database"`
			Origin        string `json:"origin"`
			SkipStateSave bool   `json:"skipStateSave"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		results, _ := p.engine.TakeTableBuffer(req.WorkspaceID, req.Database)
		if len(results) == 0 {
			return &dbsync.SyncReport{
				WorkspaceID: req.WorkspaceID,
				Added:       []string{},
				Updated:     []string{},
				Deleted:     []string{},
			}, nil
		}
		objs, complete, err := planner.ParseObjects(cfg, req.Database, results)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		report, err := p.engine.ApplySnapshotWithOrigin(ws, cfg, objs, false, complete, req.Origin, true, req.SkipStateSave)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return report, nil

	case "dbsync/apply/finalize":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Database    string `json:"database"`
			Origin      string `json:"origin"`
			Complete    bool   `json:"complete"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		report, err := p.engine.FinalizeSessionWithOrigin(ws, cfg, req.Database, req.Complete, req.Origin)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return report, nil

	case "dbsync/apply/confirmDeletes":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Database    string `json:"database"`
			Token       string `json:"token"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" || req.Token == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId and token are required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		report, err := p.engine.ConfirmPendingDeletes(ws, cfg, req.Database, req.Token)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return report, nil

	case "dbsync/apply/snapshot":
		var req struct {
			WorkspaceID      string               `json:"workspaceId"`
			Database         string               `json:"database"`
			Results          []dbsync.QueryResult `json:"results"`
			Origin           string               `json:"origin"`
			IsFullReconcile  bool                 `json:"isFullReconcile"`
			SkipIndexRebuild bool                 `json:"skipIndexRebuild"`
			SkipStateSave    bool                 `json:"skipStateSave"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid params")
		}
		ws, cfg, planner, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		objs, complete, err := planner.ParseObjects(cfg, req.Database, req.Results)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		report, err := p.engine.ApplySnapshotWithOrigin(ws, cfg, objs, req.IsFullReconcile, complete, req.Origin, req.SkipIndexRebuild, req.SkipStateSave)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return report, nil

	// --- Fuzzy index & SQL content search ---
	case "dbsync/fuzzy/search":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Query       string `json:"query"`
			TypeFilter  string `json:"typeFilter"`
			Limit       int    `json:"limit"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		idx := p.engine.IndexFor(req.WorkspaceID)
		if idx.Size() == 0 {
			_, _ = p.engine.RebuildIndex(req.WorkspaceID)
			idx = p.engine.IndexFor(req.WorkspaceID)
		}
		matches := idx.SearchFiltered(req.Query, req.TypeFilter, req.Limit)
		return map[string]any{
			"matches":    matches,
			"totalSize":  idx.Size(),
			"typeCounts": idx.TypeCounts(),
		}, nil

	case "dbsync/fuzzy/content":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Query       string `json:"query"`
			MaxHits     int    `json:"maxHits"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hits, truncated, err := fuzzy.SearchContent(ctx, cfg.RootDir(ws.RepoPath), req.Query, req.MaxHits)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"hits": hits, "truncated": truncated}, nil

	// --- OS Keyring (fallback credentials; never returns secret value) ---
	case "dbsync/creds/set":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Secret      string `json:"secret"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		if err := creds.Set(req.WorkspaceID, req.Secret); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true}, nil

	case "dbsync/creds/status":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		exists, err := creds.Exists(req.WorkspaceID)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"exists": exists}, nil

	case "dbsync/creds/delete":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		if err := creds.Delete(req.WorkspaceID); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true}, nil

	// --- Git source control (system git CLI) ---
	case "dbsync/git/status":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			RepoPath    string `json:"repoPath"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid params")
		}
		repoPath := req.RepoPath
		var guard map[string]any
		if req.WorkspaceID != "" {
			if ws, cfg, _, perr := p.loadContext(req.WorkspaceID); perr == nil {
				repoPath = ws.RepoPath
				ctx := context.Background()
				st, err := p.git.Status(ctx, repoPath)
				if err != nil {
					return nil, dbxpluginsdk.NewError(-32000, err.Error())
				}
				p.annotateGitStatus(ctx, ws, st)
				dirtyPaths := make(map[string]bool, len(st.Staged)+len(st.Unstaged))
				for _, ch := range st.Staged {
					dirtyPaths[ch.Path] = true
				}
				for _, ch := range st.Unstaged {
					dirtyPaths[ch.Path] = true
				}
				hydrated, mergedCount, lockSum := p.syncLockState(ws, cfg, dirtyPaths)
				blocked, warnOnly, pat := cfg.CheckBranchGuard(ws.Environment, st.Branch)
				guard = map[string]any{
					"blocked":  blocked,
					"warnOnly": warnOnly,
					"pattern":  pat,
					"env":      ws.Environment,
					"branch":   st.Branch,
				}
				changes := pickCommitSuggestionTargets(st)
				return map[string]any{
					"status":          st,
					"branchGuard":     guard,
					"suggestedCommit": gitpkg.SuggestCommitMessage(changes),
					"lockfile": map[string]any{
						"enabled":     cfg.LockfileEnabled(),
						"exists":      lockSum.Exists,
						"objectCount": lockSum.ObjectCount,
						"hydrated":    hydrated,
						"mergedCount": mergedCount,
					},
				}, nil
			}
		}
		if repoPath == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId or repoPath is required")
		}
		st, err := p.git.Status(context.Background(), repoPath)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"status": st}, nil

	case "dbsync/git/diff":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Path        string `json:"path"`
			Staged      bool   `json:"staged"`
			Untracked   bool   `json:"untracked"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" || req.Path == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId and path are required")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		diff, err := p.git.Diff(context.Background(), ws.RepoPath, req.Path, req.Staged, req.Untracked)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"diff": diff}, nil

	case "dbsync/git/stage":
		var req struct {
			WorkspaceID string   `json:"workspaceId"`
			Paths       []string `json:"paths"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		if err := p.git.Stage(context.Background(), ws.RepoPath, req.Paths); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true}, nil

	case "dbsync/git/unstage":
		var req struct {
			WorkspaceID string   `json:"workspaceId"`
			Paths       []string `json:"paths"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		if err := p.git.Unstage(context.Background(), ws.RepoPath, req.Paths); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true}, nil

	case "dbsync/git/discard":
		var req struct {
			WorkspaceID string   `json:"workspaceId"`
			Paths       []string `json:"paths"`
			Untracked   bool     `json:"untracked"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		ctx := context.Background()
		var localVersion map[string]bool
		if !req.Untracked {
			localVersion = p.stagedLocalEdits(ctx, ws, req.Paths)
		}
		if err := p.git.Discard(ctx, ws.RepoPath, req.Paths, req.Untracked); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		discardSet := make(map[string]bool, len(req.Paths))
		untrackedSet := make(map[string]bool, len(req.Paths))
		for _, rel := range req.Paths {
			norm := filepath.ToSlash(rel)
			discardSet[norm] = true
			if req.Untracked {
				untrackedSet[norm] = true
			}
		}
		if _, err := p.engine.InvalidateDiscardedExternal(ws, discardSet, untrackedSet, localVersion); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true}, nil

	case "dbsync/git/discardExternal":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			PullAfter   bool   `json:"pullAfter"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		ctx := context.Background()
		st, err := p.git.Status(ctx, ws.RepoPath)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		p.annotateGitStatus(ctx, ws, st)
		var trackedPaths []string
		var untrackedPaths []string
		discardSet := map[string]bool{}
		untrackedSet := map[string]bool{}
		for _, ch := range st.Unstaged {
			if ch.Origin != "external" {
				continue
			}
			discardSet[ch.Path] = true
			if ch.Untracked {
				untrackedPaths = append(untrackedPaths, ch.Path)
				untrackedSet[ch.Path] = true
			} else {
				trackedPaths = append(trackedPaths, ch.Path)
			}
		}
		if len(untrackedPaths) > 0 {
			if err := p.git.Discard(ctx, ws.RepoPath, untrackedPaths, true); err != nil {
				return nil, dbxpluginsdk.NewError(-32000, err.Error())
			}
			// Clean any empty directories created by untracked external files.
			rootDir := cfg.RootDir(ws.RepoPath)
			for _, rel := range untrackedPaths {
				dir := filepath.Dir(filepath.Join(ws.RepoPath, filepath.FromSlash(rel)))
				cleanEmptyParentDirs(dir, rootDir)
			}
		}
		if len(trackedPaths) > 0 {
			if err := p.git.Discard(ctx, ws.RepoPath, trackedPaths, false); err != nil {
				return nil, dbxpluginsdk.NewError(-32000, err.Error())
			}
		}
		discarded, err := p.engine.InvalidateDiscardedExternal(ws, discardSet, untrackedSet, nil)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		res := map[string]any{
			"ok":             true,
			"discardedCount": len(discardSet),
		}
		if req.PullAfter {
			out, pullErr := p.git.Pull(ctx, ws.RepoPath)
			if pullErr != nil {
				res["pulled"] = false
				res["pullError"] = pullErr.Error()
			} else {
				res["pulled"] = true
				res["pullMessage"] = out
				if err := p.engine.ReconcilePulled(ws, discarded); err != nil {
					return nil, dbxpluginsdk.NewError(-32000, err.Error())
				}
			}
		}
		return res, nil

	case "dbsync/git/commit":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Message     string `json:"message"`
			Push        bool   `json:"push"`
			ForceGuard  bool   `json:"forceGuard"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		ctx := context.Background()
		branch, err := p.git.CurrentBranch(ctx, ws.RepoPath)
		if err != nil {
			branch = ""
		}
		blocked, warnOnly, pat := cfg.CheckBranchGuard(ws.Environment, branch)
		if blocked && !warnOnly && !req.ForceGuard {
			return nil, dbxpluginsdk.NewError(-32010, fmt.Sprintf("Branch-Env Guard: env %q is blocked from committing to branch %q (rule %q)", ws.Environment, branch, pat))
		}
		lockUpdated := false
		if cfg.LockfileEnabled() {
			if stagedChanges, hasHEAD, serr := p.git.StagedChanges(ctx, ws.RepoPath); serr == nil && len(stagedChanges) > 0 {
				lockInputs := make([]state.StagedPathChange, 0, len(stagedChanges))
				for _, ch := range stagedChanges {
					lockInputs = append(lockInputs, state.StagedPathChange{
						Path:     ch.Path,
						OrigPath: ch.OrigPath,
						Status:   ch.Status,
					})
				}
				if updated, _, lerr := p.store.SyncLockFileForStaged(ws.ID, ws.RepoPath, cfg.Dialect, ws.DefaultDatabase, hasHEAD, lockInputs); lerr == nil && updated {
					if stageErr := p.git.Stage(ctx, ws.RepoPath, []string{state.LockFileName}); stageErr != nil {
						return nil, dbxpluginsdk.NewError(-32000, "Failed to stage .dbsync.lock: "+stageErr.Error())
					}
					lockUpdated = true
				}
			}
		}
		commitOut, err := p.git.Commit(ctx, ws.RepoPath, req.Message)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		pushOut := ""
		if req.Push {
			pushOut, err = p.git.Push(ctx, ws.RepoPath, false)
			if err != nil {
				return nil, dbxpluginsdk.NewError(-32000, "Committed, but push failed: "+err.Error())
			}
		}
		return map[string]any{"ok": true, "commit": commitOut, "push": pushOut, "lockUpdated": lockUpdated}, nil

	case "dbsync/git/push":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			SetUpstream bool   `json:"setUpstream"`
			ForceGuard  bool   `json:"forceGuard"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		branch, err := p.git.CurrentBranch(context.Background(), ws.RepoPath)
		if err != nil {
			branch = ""
		}
		blocked, warnOnly, pat := cfg.CheckBranchGuard(ws.Environment, branch)
		if blocked && !warnOnly && !req.ForceGuard {
			return nil, dbxpluginsdk.NewError(-32010, fmt.Sprintf("Branch-Env Guard: env %q is blocked from pushing to branch %q (rule %q)", ws.Environment, branch, pat))
		}
		out, err := p.git.Push(context.Background(), ws.RepoPath, req.SetUpstream)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true, "message": out}, nil

	case "dbsync/git/pull":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		out, err := p.git.Pull(context.Background(), ws.RepoPath)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true, "message": out}, nil

	case "dbsync/git/fetch":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		out, err := p.git.Fetch(context.Background(), ws.RepoPath)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true, "message": out}, nil

	case "dbsync/git/branches":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		info, err := p.git.Branches(context.Background(), ws.RepoPath)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return info, nil

	case "dbsync/git/checkout":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Branch      string `json:"branch"`
			CreateNew   bool   `json:"createNew"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		if err := p.git.Checkout(context.Background(), ws.RepoPath, req.Branch, req.CreateNew); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true}, nil

	case "dbsync/git/init":
		var req struct {
			RepoPath string `json:"repoPath"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.RepoPath == "" {
			return nil, dbxpluginsdk.NewError(-32602, "repoPath is required")
		}
		req.RepoPath = config.CleanRepoPath(req.RepoPath)
		if err := p.git.Init(context.Background(), req.RepoPath); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true}, nil

	case "dbsync/git/clone":
		var req struct {
			RemoteURL string `json:"remoteUrl"`
			TargetDir string `json:"targetDir"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.RemoteURL == "" || req.TargetDir == "" {
			return nil, dbxpluginsdk.NewError(-32602, "remoteUrl and targetDir are required")
		}
		req.TargetDir = config.CleanRepoPath(req.TargetDir)
		if err := p.git.Clone(context.Background(), req.RemoteURL, req.TargetDir); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true}, nil

	case "dbsync/git/remotes":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			RepoPath    string `json:"repoPath"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid params")
		}
		repoPath := config.CleanRepoPath(req.RepoPath)
		if req.WorkspaceID != "" {
			if ws, _, _, perr := p.loadContext(req.WorkspaceID); perr == nil {
				repoPath = ws.RepoPath
			}
		}
		if repoPath == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId or repoPath is required")
		}
		remotes, err := p.git.ListRemotes(context.Background(), repoPath)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"remotes": remotes}, nil

	case "dbsync/git/remote/set":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			RepoPath    string `json:"repoPath"`
			Name        string `json:"name"`
			URL         string `json:"url"`
		}
		if err := json.Unmarshal(params, &req); err != nil || strings.TrimSpace(req.URL) == "" {
			return nil, dbxpluginsdk.NewError(-32602, "url is required")
		}
		repoPath := config.CleanRepoPath(req.RepoPath)
		if req.WorkspaceID != "" {
			if ws, _, _, perr := p.loadContext(req.WorkspaceID); perr == nil {
				repoPath = ws.RepoPath
			}
		}
		if repoPath == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId or repoPath is required")
		}
		if err := p.git.SetRemote(context.Background(), repoPath, req.Name, req.URL); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		remotes, err := p.git.ListRemotes(context.Background(), repoPath)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true, "remotes": remotes}, nil

	case "dbsync/git/remote/remove":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			RepoPath    string `json:"repoPath"`
			Name        string `json:"name"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid params")
		}
		repoPath := config.CleanRepoPath(req.RepoPath)
		if req.WorkspaceID != "" {
			if ws, _, _, perr := p.loadContext(req.WorkspaceID); perr == nil {
				repoPath = ws.RepoPath
			}
		}
		if repoPath == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId or repoPath is required")
		}
		if err := p.git.RemoveRemote(context.Background(), repoPath, req.Name); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		remotes, err := p.git.ListRemotes(context.Background(), repoPath)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true, "remotes": remotes}, nil

	// --- Phase 4: 2-Way Drift Detection & Deploy Preview (Git -> DB) ---
	case "dbsync/deploy/drift":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		ctx := context.Background()
		snap, _ := p.git.CaptureDriftSnapshot(ctx, ws.RepoPath)
		if snap != nil && snap.IsRepo {
			dirtyAll := make(map[string]bool, len(snap.DirtyPaths)+len(snap.UntrackedPaths))
			for k := range snap.DirtyPaths {
				dirtyAll[k] = true
			}
			for _, u := range snap.UntrackedPaths {
				dirtyAll[u] = true
			}
			p.syncLockState(ws, cfg, dirtyAll)
		} else {
			p.syncLockState(ws, cfg, nil)
		}
		st, err := p.store.LoadState(ws.ID)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		var gitIn *deploy.GitDriftInput
		branch := ""
		var guard map[string]any
		if snap != nil && snap.IsRepo {
			gitIn = &deploy.GitDriftInput{
				IndexOIDs:      snap.IndexOIDs,
				DirtyPaths:     snap.DirtyPaths,
				UntrackedPaths: snap.UntrackedPaths,
			}
			branch = snap.Branch
			blocked, warnOnly, pat := cfg.CheckBranchGuard(ws.Environment, branch)
			guard = map[string]any{
				"blocked":  blocked,
				"warnOnly": warnOnly,
				"pattern":  pat,
				"env":      ws.Environment,
				"branch":   branch,
			}
		}
		report, backfilled, err := deploy.DetectDriftWithGit(ws, cfg, st, gitIn)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		if backfilled {
			go func() {
				_ = p.store.SaveState(st)
			}()
		}
		p.driftMu.Lock()
		p.driftCache[ws.ID] = report
		p.driftMu.Unlock()
		return map[string]any{
			"report":      report,
			"branch":      branch,
			"branchGuard": guard,
		}, nil

	case "dbsync/deploy/preview":
		var req struct {
			WorkspaceID     string   `json:"workspaceId"`
			Paths           []string `json:"paths"`
			IncludeDrops    bool     `json:"includeDrops"`
			WrapTransaction bool     `json:"wrapTransaction"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId is required")
		}
		ws, cfg, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		ctx := context.Background()
		p.driftMu.RLock()
		report := p.driftCache[ws.ID]
		p.driftMu.RUnlock()
		if report == nil {
			st, err := p.store.LoadState(ws.ID)
			if err != nil {
				return nil, dbxpluginsdk.NewError(-32000, err.Error())
			}
			snap, _ := p.git.CaptureDriftSnapshot(ctx, ws.RepoPath)
			var gitIn *deploy.GitDriftInput
			if snap != nil && snap.IsRepo {
				gitIn = &deploy.GitDriftInput{
					IndexOIDs:      snap.IndexOIDs,
					DirtyPaths:     snap.DirtyPaths,
					UntrackedPaths: snap.UntrackedPaths,
				}
			}
			var derr error
			report, _, derr = deploy.DetectDriftWithGit(ws, cfg, st, gitIn)
			if derr != nil {
				return nil, dbxpluginsdk.NewError(-32000, derr.Error())
			}
			p.driftMu.Lock()
			p.driftCache[ws.ID] = report
			p.driftMu.Unlock()
		}
		branch, _ := p.git.CurrentBranch(ctx, ws.RepoPath)
		var guard map[string]any
		if branch != "" {
			blocked, warnOnly, pat := cfg.CheckBranchGuard(ws.Environment, branch)
			guard = map[string]any{
				"blocked":  blocked,
				"warnOnly": warnOnly,
				"pattern":  pat,
				"env":      ws.Environment,
				"branch":   branch,
			}
		}
		preview := deploy.BuildDeployPreview(ctx, ws, cfg, p.git, report.Items, deploy.PreviewOptions{
			Paths:           req.Paths,
			IncludeDrops:    req.IncludeDrops,
			WrapTransaction: req.WrapTransaction,
			Branch:          branch,
		})
		return map[string]any{
			"preview":     preview,
			"branchGuard": guard,
		}, nil

	case "dbsync/deploy/export":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Slug        string `json:"slug"`
			SQL         string `json:"sql"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" || strings.TrimSpace(req.SQL) == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId and sql are required")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		relPath, absPath, err := deploy.ExportMigrationFile(ws.RepoPath, req.Slug, req.SQL)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"ok": true, "relativePath": relPath, "absPath": absPath}, nil

	// --- Safe local SQL file read (for Fuzzy Finder preview) ---
	case "dbsync/file/read":
		var req struct {
			WorkspaceID string `json:"workspaceId"`
			Path        string `json:"path"`
		}
		if err := json.Unmarshal(params, &req); err != nil || req.WorkspaceID == "" || req.Path == "" {
			return nil, dbxpluginsdk.NewError(-32602, "workspaceId and path are required")
		}
		if strings.Contains(req.Path, "..") || filepath.IsAbs(req.Path) {
			return nil, dbxpluginsdk.NewError(-32602, "Invalid relative path")
		}
		ws, _, _, perr := p.loadContext(req.WorkspaceID)
		if perr != nil {
			return nil, perr
		}
		abs := filepath.Join(ws.RepoPath, filepath.FromSlash(req.Path))
		data, err := os.ReadFile(abs)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		content := string(data)
		truncated := false
		if len(content) > 512*1024 {
			content = content[:512*1024]
			truncated = true
		}
		return map[string]any{"path": req.Path, "content": content, "truncated": truncated}, nil

	// --- Host observation bus (realtime DDL detection) ---
	case "host/observation":
		go p.handleObservation(params)
		return nil, nil

	case "host/observation_gap":
		fmt.Fprintf(os.Stderr, "[dbsync] observation gap: %s\n", string(params))
		return nil, nil

	default:
		return nil, dbxpluginsdk.MethodNotFound(method)
	}
}

func (p *plugin) syncLockState(ws config.WorkspaceMapping, cfg config.TeamConfig, dirtyPaths map[string]bool) (bool, int, state.LockSummary) {
	if !cfg.LockfileEnabled() {
		sum, _ := p.store.ReadLockSummary(ws.RepoPath)
		return false, 0, sum
	}
	changed, mergedCount, sum, err := p.store.HydrateOrMergeFromLock(ws.ID, ws.RepoPath, dirtyPaths)
	if err != nil {
		return false, 0, sum
	}
	if changed {
		p.driftMu.Lock()
		delete(p.driftCache, ws.ID)
		p.driftMu.Unlock()
		_, _ = p.engine.RebuildIndex(ws.ID)
	}
	return changed, mergedCount, sum
}

func (p *plugin) annotateGitStatus(ctx context.Context, ws config.WorkspaceMapping, st *gitpkg.RepoStatus) {
	attr, err := p.store.LoadAttribution(ws.ID)
	if err != nil {
		return
	}
	dirtyPaths := make(map[string]bool, len(st.Staged)+len(st.Unstaged))

	// Track which paths also have unstaged working-tree edits (so legacy staged entries without
	// GitBlobSHA1 can safely verify working-tree bytes in parallel when clean).
	unstagedSet := make(map[string]bool, len(st.Unstaged))
	for i := range st.Unstaged {
		unstagedSet[st.Unstaged[i].Path] = true
	}

	// Fast O(1) staged attribution via scoped/full `git ls-files --stage -z` (~15ms for <=60 files,
	// ~0.4s for 38k files; avoids decompressing blobs with `git cat-file --batch`).
	var indexOIDPaths []string
	type legacyStagedCheck struct {
		idx     int
		path    string
		absPath string
		extHash string
	}
	var legacyChecks []legacyStagedCheck
	for i := range st.Staged {
		ch := &st.Staged[i]
		dirtyPaths[ch.Path] = true
		ch.Origin = "mine"
		if ext, ok := attr.External[ch.Path]; ok {
			if ext.Deleted && ch.Status == "D" {
				ch.Origin = "external"
				continue
			}
			if !ext.Deleted && ext.GitBlobSHA1 != "" {
				indexOIDPaths = append(indexOIDPaths, ch.Path)
				continue
			}
			if !ext.Deleted && ext.Hash != "" {
				indexOIDPaths = append(indexOIDPaths, ch.Path)
				if !unstagedSet[ch.Path] {
					legacyChecks = append(legacyChecks, legacyStagedCheck{
						idx:     i,
						path:    ch.Path,
						absPath: filepath.Join(ws.RepoPath, filepath.FromSlash(ch.Path)),
						extHash: ext.Hash,
					})
				}
			}
		}
	}
	var indexOIDs map[string]string
	if len(indexOIDPaths) > 0 {
		indexOIDs, _ = p.git.ReadIndexOIDsForPaths(ctx, ws.RepoPath, indexOIDPaths)
	}
	var fallbackCatPaths []string
	fallbackIdxByPath := map[string][]int{}
	for i := range st.Staged {
		ch := &st.Staged[i]
		ext, ok := attr.External[ch.Path]
		if !ok || ext.Deleted {
			continue
		}
		if ext.GitBlobSHA1 != "" {
			if oid, found := indexOIDs[ch.Path]; found && oid == ext.GitBlobSHA1 {
				ch.Origin = "external"
			} else {
				ch.Origin = "mine_on_external"
			}
			continue
		}
		if ext.Hash != "" && unstagedSet[ch.Path] {
			// Rare case: legacy entry (no GitBlobSHA1) that is BOTH staged AND unstaged.
			if _, seen := fallbackIdxByPath[ch.Path]; !seen {
				fallbackCatPaths = append(fallbackCatPaths, ch.Path)
			}
			fallbackIdxByPath[ch.Path] = append(fallbackIdxByPath[ch.Path], i)
		}
	}
	attrUpdated := false
	if len(legacyChecks) > 0 {
		workers := 8
		if len(legacyChecks) < workers {
			workers = len(legacyChecks)
		}
		jobs := make(chan legacyStagedCheck, len(legacyChecks))
		var wg sync.WaitGroup
		var mu sync.Mutex
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for item := range jobs {
					data, rerr := os.ReadFile(item.absPath)
					if rerr != nil {
						mu.Lock()
						st.Staged[item.idx].Origin = "mine_on_external"
						mu.Unlock()
						continue
					}
					text := string(data)
					matches := ddl.HashDDL(text) == item.extHash
					mu.Lock()
					if matches {
						st.Staged[item.idx].Origin = "external"
						if oid, ok := indexOIDs[item.path]; ok && oid != "" {
							ext := attr.External[item.path]
							if ext.GitBlobSHA1 == "" {
								ext.GitBlobSHA1 = oid
								attr.External[item.path] = ext
								attrUpdated = true
							}
						}
					} else {
						st.Staged[item.idx].Origin = "mine_on_external"
					}
					mu.Unlock()
				}
			}()
		}
		for _, item := range legacyChecks {
			jobs <- item
		}
		close(jobs)
		wg.Wait()
	}
	if len(fallbackCatPaths) > 0 {
		_ = p.git.ReadIndexBlobs(ctx, ws.RepoPath, fallbackCatPaths, func(relPath string, data []byte) {
			ext := attr.External[relPath]
			origin := "mine_on_external"
			if ddl.HashDDL(string(data)) == ext.Hash {
				origin = "external"
			}
			for _, idx := range fallbackIdxByPath[relPath] {
				st.Staged[idx].Origin = origin
			}
		})
	}

	// Collect unstaged external files that need disk hashing and hash them in parallel (8 workers).
	type unstagedCheck struct {
		idx     int
		absPath string
		extHash string
	}
	var unstagedChecks []unstagedCheck
	for i := range st.Unstaged {
		ch := &st.Unstaged[i]
		dirtyPaths[ch.Path] = true
		if c, ok := attr.Conflicts[ch.Path]; ok {
			ch.Origin = "conflict"
			ch.ConflictReason = c.Reason
			continue
		}
		if ext, ok := attr.External[ch.Path]; ok {
			absPath := filepath.Join(ws.RepoPath, filepath.FromSlash(ch.Path))
			if ext.Deleted {
				if _, serr := os.Stat(absPath); os.IsNotExist(serr) {
					ch.Origin = "external"
				} else {
					ch.Origin = "mine_on_external"
				}
				continue
			}
			if ext.Hash != "" {
				ch.Origin = "mine_on_external"
				unstagedChecks = append(unstagedChecks, unstagedCheck{idx: i, absPath: absPath, extHash: ext.Hash})
				continue
			}
		}
		ch.Origin = "mine"
	}
	if len(unstagedChecks) > 0 {
		workers := 8
		if len(unstagedChecks) < workers {
			workers = len(unstagedChecks)
		}
		jobs := make(chan unstagedCheck, len(unstagedChecks))
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for item := range jobs {
					if data, rerr := os.ReadFile(item.absPath); rerr == nil && ddl.HashDDL(string(data)) == item.extHash {
						st.Unstaged[item.idx].Origin = "external"
					}
				}
			}()
		}
		for _, item := range unstagedChecks {
			jobs <- item
		}
		close(jobs)
		wg.Wait()
	}

	// Auto-prune attribution entries that are no longer dirty (committed, discarded, or pulled).
	pruned := false
	for path := range attr.External {
		if !dirtyPaths[path] {
			delete(attr.External, path)
			pruned = true
		}
	}
	for path := range attr.Conflicts {
		if !dirtyPaths[path] {
			delete(attr.Conflicts, path)
			pruned = true
		}
	}
	if pruned || attrUpdated {
		_ = p.store.SaveAttribution(attr)
	}
}

// stagedLocalEdits returns the paths where a discard brings back a staged local edit made on top
// of an External DB Update, instead of a version that came from the DB.
func (p *plugin) stagedLocalEdits(ctx context.Context, ws config.WorkspaceMapping, paths []string) map[string]bool {
	norm := make([]string, len(paths))
	for i, rel := range paths {
		norm[i] = filepath.ToSlash(rel)
	}
	edited, err := p.engine.LocalEditsOnExternal(ws, norm)
	if err != nil || len(edited) == 0 {
		return nil
	}
	staged, _, err := p.git.StagedChanges(ctx, ws.RepoPath)
	if err != nil {
		return edited // unknown: keep every baseline rather than risk overwriting an edit
	}
	out := map[string]bool{}
	for _, ch := range staged {
		if edited[ch.Path] {
			out[ch.Path] = true
		}
	}
	return out
}

func pickCommitSuggestionTargets(st *gitpkg.RepoStatus) []gitpkg.FileChange {
	if len(st.Staged) > 0 {
		return st.Staged
	}
	mine := make([]gitpkg.FileChange, 0, len(st.Unstaged))
	for _, ch := range st.Unstaged {
		if ch.Origin != "external" {
			mine = append(mine, ch)
		}
	}
	return mine
}

func cleanEmptyParentDirs(dir, stopAt string) {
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

func (p *plugin) loadContext(workspaceID string) (config.WorkspaceMapping, config.TeamConfig, dbsync.DialectPlanner, *dbxpluginsdk.PluginError) {
	list, err := p.store.ListWorkspaces()
	if err != nil {
		return config.WorkspaceMapping{}, config.TeamConfig{}, nil, dbxpluginsdk.NewError(-32000, err.Error())
	}
	var ws *config.WorkspaceMapping
	for i := range list {
		if list[i].ID == workspaceID {
			ws = &list[i]
			break
		}
	}
	if ws == nil {
		return config.WorkspaceMapping{}, config.TeamConfig{}, nil, dbxpluginsdk.NewError(-32004, "Workspace not found: "+workspaceID)
	}
	cfg, _, err := config.LoadTeamConfig(ws.RepoPath, ws.Dialect)
	if err != nil {
		return config.WorkspaceMapping{}, config.TeamConfig{}, nil, dbxpluginsdk.NewError(-32000, err.Error())
	}
	planner, err := dbsync.NewPlanner(cfg.Dialect)
	if err != nil {
		return config.WorkspaceMapping{}, config.TeamConfig{}, nil, dbxpluginsdk.NewError(-32000, err.Error())
	}
	return *ws, cfg, planner, nil
}

func filterAllowedSchemas(cfg config.TeamConfig, database string, schemas []string) []string {
	out := make([]string, 0, len(schemas))
	for _, s := range schemas {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" && cfg.AllowsSchemaInDB(database, trimmed) {
			out = append(out, trimmed)
		}
	}
	return out
}

func (p *plugin) markObservationSeen(id uint64) bool {
	if id == 0 {
		return true
	}
	p.obsMu.Lock()
	defer p.obsMu.Unlock()
	if _, dup := p.seenObs[id]; dup {
		return false
	}
	p.seenObs[id] = struct{}{}
	p.obsOrder = append(p.obsOrder, id)
	if len(p.obsOrder) > 512 {
		old := p.obsOrder[0]
		p.obsOrder = p.obsOrder[1:]
		delete(p.seenObs, old)
	}
	return true
}

func isSuccessStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "ok", "success", "succeeded", "completed":
		return true
	default:
		return false
	}
}

func resolveDefaultSchema(cfg config.TeamConfig, database, obsSchema string) string {
	if s := strings.TrimSpace(obsSchema); s != "" {
		return s
	}
	if database != "" && len(cfg.DatabaseSchemas) > 0 {
		for k, v := range cfg.DatabaseSchemas {
			if strings.EqualFold(k, database) && len(v) == 1 && strings.TrimSpace(v[0]) != "" {
				return strings.TrimSpace(v[0])
			}
		}
	}
	// If observation omitted database (common on Oracle) and exactly one DB->schema mapping exists, use it.
	if len(cfg.DatabaseSchemas) == 1 {
		for _, v := range cfg.DatabaseSchemas {
			if len(v) == 1 && strings.TrimSpace(v[0]) != "" {
				return strings.TrimSpace(v[0])
			}
		}
	}
	if len(cfg.Schemas.Include) == 1 && strings.TrimSpace(cfg.Schemas.Include[0]) != "" {
		return strings.TrimSpace(cfg.Schemas.Include[0])
	}
	if cfg.Dialect == config.DialectOracle {
		return ""
	}
	return "public"
}

func parseDDL(cfg config.TeamConfig, sqlText, defaultSchema string) *ddl.ParsedDDL {
	parsed := ddl.ParseDDLStatement(sqlText, defaultSchema)
	if parsed != nil && cfg.Dialect == config.DialectPostgres {
		parsed.ResolvePGTrigger(sqlText)
	}
	return parsed
}

func (p *plugin) handleObservation(params json.RawMessage) {
	var obs struct {
		ID           uint64 `json:"id"`
		Kind         string `json:"kind"`
		ConnectionID string `json:"connectionId"`
		Database     string `json:"database"`
		Schema       string `json:"schema"`
		Payload      struct {
			SQL    string `json:"sql"`
			Schema string `json:"schema"`
			Status string `json:"status"`
			Scope  string `json:"scope"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(params, &obs); err != nil {
		return
	}
	if obs.Kind != "query.finished" || obs.ConnectionID == "" || obs.Payload.SQL == "" {
		return
	}
	if !isSuccessStatus(obs.Payload.Status) {
		return
	}
	if !p.markObservationSeen(obs.ID) {
		return
	}
	workspaces, err := p.store.ListWorkspaces()
	if err != nil {
		return
	}
	obsSchema := obs.Payload.Schema
	if obsSchema == "" {
		obsSchema = obs.Schema
	}
	for _, ws := range workspaces {
		if ws.ConnectionID != obs.ConnectionID {
			continue
		}
		cfg, _, err := config.LoadTeamConfig(ws.RepoPath, ws.Dialect)
		if err != nil {
			continue
		}
		obsDB := obs.Database
		if cfg.Dialect == config.DialectOracle && ws.DefaultDatabase != "" {
			obsDB = ws.DefaultDatabase
		}
		defSchema := resolveDefaultSchema(cfg, obsDB, obsSchema)
		parsed := parseDDL(cfg, obs.Payload.SQL, defSchema)
		if parsed == nil {
			continue
		}
		if cfg.Dialect != config.DialectOracle && obsDB != "" && !cfg.AllowsDatabase(obsDB) {
			continue
		}
		if parsed.Schema != "" && !cfg.AllowsSchemaInDB(obsDB, parsed.Schema) {
			continue
		}
		fmt.Fprintf(os.Stderr, "[dbsync] ddl detected ws=%s db=%s action=%s type=%s schema=%s name=%s reconcile=%v\n",
			ws.ID, obsDB, parsed.Action, parsed.Type, parsed.Schema, parsed.Name, parsed.NeedsSchemaReconcile)
		p.engine.QueueObservation(ws.ID, obsDB, *parsed)
	}
}

func main() {
	p, err := newPlugin()
	if err != nil {
		log.Fatalf("init failed: %v", err)
	}
	metadata := dbxpluginsdk.Metadata{
		ID:           pluginID,
		Version:      pluginVersion,
		Capabilities: []string{"events"},
	}
	server := dbxpluginsdk.NewServer(metadata, p)
	if err := server.Serve(); err != nil {
		log.Fatal(err)
	}
}
