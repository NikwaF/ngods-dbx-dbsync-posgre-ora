package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/deploy"
	gitpkg "github.com/ngods/dbsync-dbx/internal/git"
	"github.com/ngods/dbsync-dbx/internal/state"
	dbsync "github.com/ngods/dbsync-dbx/internal/sync"
	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

// pluginEnv is a plugin on a real Git repository, so discard, pull and lockfile merges run
// exactly as they do inside DBX.
type pluginEnv struct {
	t    *testing.T
	p    *plugin
	ws   config.WorkspaceMapping
	cfg  config.TeamConfig
	repo string
	// chunk is the number of objects per apply call; 0 applies all at once.
	chunk int
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newPluginEnv(t *testing.T, lockfile bool) *pluginEnv {
	t.Helper()
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	cfg := config.DefaultTeamConfig(config.DialectPostgres)
	cfg.Lockfile = &lockfile
	if err := config.SaveTeamConfig(repo, cfg); err != nil {
		t.Fatal(err)
	}
	return openPluginEnv(t, repo, cfg)
}

// openPluginEnv opens an existing repository with its own empty plugin data dir.
func openPluginEnv(t *testing.T, repo string, cfg config.TeamConfig) *pluginEnv {
	t.Helper()
	store, err := state.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := config.WorkspaceMapping{ID: "w", Name: "w", Dialect: cfg.Dialect, RepoPath: repo, DefaultDatabase: "db"}
	if err := store.UpsertWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	p := &plugin{
		store:      store,
		engine:     dbsync.NewEngine(store, nil),
		git:        gitpkg.NewService(),
		seenObs:    map[uint64]struct{}{},
		driftCache: map[string]*deploy.DriftReport{},
	}
	return &pluginEnv{t: t, p: p, ws: ws, cfg: cfg, repo: repo}
}

// clone returns a second developer working on the same remote.
func (e *pluginEnv) clone() *pluginEnv {
	e.t.Helper()
	bare, dir := e.t.TempDir(), e.t.TempDir()
	git(e.t, bare, "init", "-q", "--bare", "-b", "main")
	git(e.t, e.repo, "remote", "add", "origin", bare)
	git(e.t, e.repo, "push", "-q", "-u", "origin", "main")
	git(e.t, dir, "clone", "-q", "-c", "core.autocrlf=false", bare, "r")
	return openPluginEnv(e.t, filepath.Join(dir, "r"), e.cfg)
}

func (e *pluginEnv) call(method string, params map[string]any) map[string]any {
	e.t.Helper()
	params["workspaceId"] = e.ws.ID
	raw, _ := json.Marshal(params)
	res, perr := e.p.Handle(dbxpluginsdk.RequestContext{}, method, raw, nil)
	if perr != nil {
		e.t.Fatalf("%s: %+v", method, perr)
	}
	out := map[string]any{}
	data, _ := json.Marshal(res)
	_ = json.Unmarshal(data, &out)
	return out
}

func view(name, body, fp string) ddl.SchemaObject {
	return ddl.SchemaObject{
		Ref:         ddl.ObjectRef{Database: "db", Schema: "app", Type: ddl.TypeView, Name: name},
		DDL:         "CREATE OR REPLACE VIEW app." + name + " AS SELECT " + body + ";\n",
		Fingerprint: fp,
	}
}

// sync runs a complete Sync Now against the given DB content and returns the changed objects.
func (e *pluginEnv) sync(db ...ddl.SchemaObject) (*dbsync.SyncReport, int) {
	e.t.Helper()
	en := e.p.engine
	en.BeginSession(e.ws.ID, "db")
	en.ResetFingerprintBuffer(e.ws.ID, "db")
	fps := make([]ddl.ObjectFingerprint, len(db))
	byKey := map[string]ddl.SchemaObject{}
	for i, o := range db {
		fps[i] = ddl.ObjectFingerprint{Ref: o.Ref, Fingerprint: o.Fingerprint}
		byKey[o.Ref.Key()] = o
	}
	en.PushFingerprints(e.ws.ID, "db", fps)
	changed, _, err := en.ComputeFingerprintDiff(e.ws.ID, "db", e.cfg, true)
	if err != nil {
		e.t.Fatal(err)
	}
	var objs []ddl.SchemaObject
	for _, ref := range changed {
		o := byKey[ref.Key()]
		o.Fingerprint = "" // stamped from the streamed fingerprints
		objs = append(objs, o)
	}
	size := e.chunk
	if size == 0 {
		size = max(1, len(objs))
	}
	rep := &dbsync.SyncReport{}
	for i := 0; i < len(objs); i += size {
		part, err := en.ApplySnapshotWithOrigin(e.ws, e.cfg, objs[i:min(i+size, len(objs))], false, true, dbsync.OriginExternal, true, true)
		if err != nil {
			e.t.Fatal(err)
		}
		rep.Conflicts = append(rep.Conflicts, part.Conflicts...)
		rep.Failed = append(rep.Failed, part.Failed...)
	}
	fin, err := en.FinalizeSession(e.ws, e.cfg, "db", true)
	if err != nil {
		e.t.Fatal(err)
	}
	rep.Deleted, rep.PendingDelete, rep.Renamed = fin.Deleted, fin.PendingDelete, fin.Renamed
	rep.Conflicts = append(rep.Conflicts, fin.Conflicts...)
	return rep, len(changed)
}

func (e *pluginEnv) commitAll() {
	e.t.Helper()
	if e.cfg.LockfileEnabled() {
		e.call("dbsync/lockfile/export", map[string]any{})
	}
	git(e.t, e.repo, "add", "-A")
	git(e.t, e.repo, "commit", "-q", "-m", "c")
}

func (e *pluginEnv) wantFile(rel string, o ddl.SchemaObject) {
	e.t.Helper()
	data, err := os.ReadFile(filepath.Join(e.repo, filepath.FromSlash(rel)))
	// Git may check files out with CRLF, which sync treats as equal.
	if err != nil || strings.ReplaceAll(string(data), "\r\n", "\n") != o.DDL {
		e.t.Fatalf("%s: got %q (err %v), want %q", rel, data, err, o.DDL)
	}
}

// wantDrift checks what Deploy would offer to send to the DB.
func (e *pluginEnv) wantDrift(want ...string) {
	e.t.Helper()
	res := e.call("dbsync/deploy/drift", map[string]any{})
	got := []string{}
	for _, it := range res["report"].(map[string]any)["items"].([]any) {
		m := it.(map[string]any)
		got = append(got, m["kind"].(string)+" "+m["path"].(string))
	}
	if len(got) != len(want) {
		e.t.Fatalf("drift = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			e.t.Fatalf("drift = %v, want %v", got, want)
		}
	}
}

func (e *pluginEnv) status() { e.call("dbsync/git/status", map[string]any{}) }

const pathX = "app/views/x.sql"

func TestDiscardThenSyncRestoresDBVersion(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"dbsync/git/discard", "dbsync/git/discardExternal"} {
		t.Run(filepath.Base(method), func(t *testing.T) {
			t.Parallel()
			e := newPluginEnv(t, true)
			v1, v2, v3 := view("x", "1", "f1"), view("x", "2", "f2"), view("x", "3", "f3")
			keep := view("keep", "0", "k")
			e.sync(v1, keep)
			e.commitAll()
			e.status()
			for _, next := range []ddl.SchemaObject{v2, v3} { // same DB version, then a newer one
				e.sync(v2, keep)
				e.wantFile(pathX, v2)
				e.status()
				e.call(method, map[string]any{"paths": []string{pathX}})
				e.wantFile(pathX, v1)
				e.wantDrift()
				rep, _ := e.sync(next, keep)
				if len(rep.Conflicts) != 0 {
					t.Fatalf("nobody edited the file, got conflicts %v", rep.Conflicts)
				}
				e.wantFile(pathX, next)
				e.wantDrift()
				e.call("dbsync/git/discardExternal", map[string]any{})
			}
		})
	}
}

// Editing on top of an external update and discarding goes back to the committed version, which
// is just as outdated.
func TestDiscardEditOnExternalThenSync(t *testing.T) {
	t.Parallel()
	e := newPluginEnv(t, true)
	v1, v2 := view("x", "1", "f1"), view("x", "2", "f2")
	e.sync(v1)
	e.commitAll()
	e.sync(v2)
	writeRepo(t, e.repo, pathX, "my edit\n")
	e.status()
	e.call("dbsync/git/discard", map[string]any{"paths": []string{pathX}})
	e.wantFile(pathX, v1)
	e.sync(v2)
	e.wantFile(pathX, v2)
}

func writeRepo(t *testing.T, repo, rel, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A discard that goes back to a staged or committed local edit must not let sync overwrite it.
func TestDiscardKeepsStagedAndCommittedEdits(t *testing.T) {
	t.Parallel()
	e := newPluginEnv(t, true)
	v1, v2 := view("x", "1", "f1"), view("x", "2", "f2")
	mine := view("x", "42", "")
	e.sync(v1)
	e.commitAll()
	e.sync(v2)
	writeRepo(t, e.repo, pathX, mine.DDL)
	git(t, e.repo, "add", pathX)
	writeRepo(t, e.repo, pathX, "second edit\n")
	e.status()
	e.call("dbsync/git/discard", map[string]any{"paths": []string{pathX}})
	e.sync(v2)
	e.wantFile(pathX, mine)
	e.wantDrift("modified " + pathX)

	git(t, e.repo, "commit", "-q", "-m", "mine")
	e.status()
	writeRepo(t, e.repo, pathX, "third edit\n")
	e.status()
	e.call("dbsync/git/discard", map[string]any{"paths": []string{pathX}})
	e.sync(v2)
	e.wantFile(pathX, mine)
	e.wantDrift("modified " + pathX)
}

func TestDiscardDroppedObject(t *testing.T) {
	t.Parallel()
	e := newPluginEnv(t, true)
	var db []ddl.SchemaObject
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		db = append(db, view(n, "1", "f"))
	}
	x := view("x", "1", "f1")
	e.sync(append(db, x)...)
	e.commitAll()
	if rep, _ := e.sync(db...); len(rep.Deleted) != 1 {
		t.Fatalf("expected x to be deleted, got %+v", rep)
	}
	e.status()
	e.call("dbsync/git/discard", map[string]any{"paths": []string{pathX}})
	e.wantFile(pathX, x)
	e.wantDrift() // Deploy must not offer to recreate it
	if rep, _ := e.sync(db...); len(rep.Deleted) != 1 {
		t.Fatalf("expected x to be deleted again, got %+v", rep)
	}
	e.wantDrift()
}

// Discard & Pull with and without a .dbsync.lock change in the pulled commit.
func TestDiscardAndPull(t *testing.T) {
	t.Parallel()
	for _, lock := range []bool{true, false} {
		for _, dbMoved := range []bool{false, true} {
			name := map[bool]string{true: "lock", false: "nolock"}[lock] + map[bool]string{true: "/dbMoved", false: "/dbSame"}[dbMoved]
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				e := newPluginEnv(t, lock)
				x1, x2, x3 := view("x", "1", "f1"), view("x", "2", "f2"), view("x", "3", "f3")
				gone, added := view("gone", "1", "g"), view("added", "1", "n")
				db := []ddl.SchemaObject{}
				for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
					db = append(db, view(n, "1", "f"))
				}
				e.sync(append(db, x1, gone)...)
				e.commitAll()

				// The teammate commits the new DB state first.
				m := e.clone()
				m.sync(append(db, x1, gone)...)
				m.sync(append(db, x2, added)...)
				m.commitAll()
				git(t, m.repo, "push", "-q")

				e.sync(append(db, x2, added)...)
				e.status()
				res := e.call("dbsync/git/discardExternal", map[string]any{"pullAfter": true})
				if res["pulled"] != true {
					t.Fatalf("pull failed: %+v", res)
				}
				e.wantFile(pathX, x2)
				e.status()
				e.wantDrift()
				if dbMoved {
					x2 = x3
				}
				rep, changed := e.sync(append(db, x2, added)...)
				if len(rep.Conflicts) != 0 || len(rep.Deleted) != 0 || rep.PendingDelete != nil {
					t.Fatalf("unexpected report %+v", rep)
				}
				if !dbMoved && changed != 0 {
					t.Fatalf("nothing changed in the DB, but %d object(s) were fetched", changed)
				}
				e.wantFile(pathX, x2)
				e.wantDrift()
			})
		}
	}
}

func trigger(table, name, body, fp string) ddl.SchemaObject {
	return ddl.SchemaObject{
		Ref:         ddl.ObjectRef{Database: "db", Schema: "app", Type: ddl.TypeTrigger, Name: name, Signature: table},
		DDL:         "CREATE TRIGGER " + name + " BEFORE INSERT ON app." + table + " FOR EACH ROW EXECUTE FUNCTION " + body + "();\n",
		Fingerprint: fp,
	}
}

// asLegacy is what versions before 0.1.30 tracked for the same trigger.
func asLegacy(o ddl.SchemaObject) ddl.SchemaObject {
	o.Ref.Signature = ""
	return o
}

func (e *pluginEnv) exists(rel string) bool {
	_, err := os.Stat(filepath.Join(e.repo, filepath.FromSlash(rel)))
	return err == nil
}

func (e *pluginEnv) origins() map[string]string {
	e.t.Helper()
	res := e.call("dbsync/git/status", map[string]any{})
	out := map[string]string{}
	if list, ok := res["status"].(map[string]any)["unstaged"].([]any); ok {
		for _, it := range list {
			m := it.(map[string]any)
			origin, _ := m["origin"].(string)
			out[m["path"].(string)] = origin
		}
	}
	return out
}

func manyTriggers(n int) (legacy, now []ddl.SchemaObject) {
	for i := 0; i < n; i++ {
		tr := trigger(fmt.Sprintf("t%02d", i), fmt.Sprintf("trg%02d", i), "f", "fp")
		now, legacy = append(now, tr), append(legacy, asLegacy(tr))
	}
	return legacy, now
}

func TestTriggerRename(t *testing.T) {
	t.Parallel()
	e := newPluginEnv(t, true)
	legacy, now := manyTriggers(20)
	// Two triggers of the same name used to share one file and one state entry.
	a, b := trigger("orders", "trg", "f", "fa"), trigger("items", "trg", "f", "fb")
	e.sync(append(legacy, asLegacy(b))...)
	e.commitAll()

	// One old file has a local edit.
	edited := "app/triggers/trg07.sql"
	mine := trigger("t07", "trg07", "my_function", "")
	writeRepo(t, e.repo, edited, mine.DDL)

	rep, changed := e.sync(append(now, a, b)...)
	if rep.PendingDelete != nil || len(rep.Deleted) != 0 || changed != 22 || rep.Renamed != 20 {
		t.Fatalf("expected a plain rename: changed=%d %+v", changed, rep)
	}
	e.wantFile("app/triggers/orders__trg.sql", a)
	e.wantFile("app/triggers/items__trg.sql", b)
	e.wantFile("app/triggers/t07__trg07.sql", now[7])
	e.wantFile(edited, mine)
	if e.exists("app/triggers/trg.sql") || e.exists("app/triggers/trg00.sql") {
		t.Fatal("old files are still there")
	}
	for path, origin := range e.origins() {
		if want := map[bool]string{true: "conflict", false: "external"}[path == edited]; origin != want {
			t.Fatalf("%s: origin %q, want %q", path, origin, want)
		}
	}
	e.wantDrift("modified " + edited) // the edit can still be deployed
	if rep, changed = e.sync(append(now, a, b)...); changed != 0 || rep.Renamed != 0 || rep.PendingDelete != nil {
		t.Fatalf("triggers must be fetched only once: changed=%d %+v", changed, rep)
	}

	// Once the edit is deployed the old file is redundant.
	now[7] = mine
	now[7].Fingerprint = "fp2"
	if rep, _ = e.sync(append(now, a, b)...); rep.Renamed != 1 || e.exists(edited) {
		t.Fatalf("expected the old file to be retired: %+v", rep)
	}
	e.wantDrift()
	e.commitAll()
	if o := e.origins(); len(o) != 0 {
		t.Fatalf("unexpected changes after commit: %v", o)
	}

	// A trigger that is really dropped is still deleted, and only that one.
	if rep, _ = e.sync(append(now, a)...); len(rep.Deleted) != 1 || rep.Deleted[0] != "app/triggers/items__trg.sql" {
		t.Fatalf("%+v", rep)
	}
	e.wantFile("app/triggers/orders__trg.sql", a)
}

// Dropped triggers must not hide behind the rename.
func TestTriggerRenameWithDroppedTriggers(t *testing.T) {
	t.Parallel()
	e := newPluginEnv(t, true)
	legacy, now := manyTriggers(20)
	e.sync(legacy...)
	rep, _ := e.sync(now[:12]...)
	if rep.Renamed != 12 || rep.PendingDelete == nil || rep.PendingDelete.Count != 8 {
		t.Fatalf("expected 12 renamed and 8 held back, got %+v %+v", rep, rep.PendingDelete)
	}
}

func TestTriggerRenameDiscard(t *testing.T) {
	t.Parallel()
	for _, perFile := range []bool{false, true} {
		e := newPluginEnv(t, true)
		legacy, now := manyTriggers(6)
		e.sync(legacy...)
		e.commitAll()
		e.sync(now...)
		origins := e.origins()
		if len(origins) != 12 {
			t.Fatalf("%v", origins)
		}
		if perFile { // as the UI does it: new files first
			var added, removed []string
			for path := range origins {
				if strings.Contains(path, "__") {
					added = append(added, path)
				} else {
					removed = append(removed, path)
				}
			}
			e.call("dbsync/git/discard", map[string]any{"paths": added, "untracked": true})
			e.call("dbsync/git/discard", map[string]any{"paths": removed})
		} else {
			e.call("dbsync/git/discardExternal", map[string]any{})
		}
		if o := e.origins(); len(o) != 0 {
			t.Fatalf("%v", o)
		}
		e.wantDrift()
		if rep, _ := e.sync(now...); rep.Renamed != 6 || rep.PendingDelete != nil {
			t.Fatalf("%+v", rep)
		}
		e.wantDrift()
	}
}

// A teammate pushes a lockfile that still has the old names while the rename is not committed here.
func TestTriggerRenameAndTeammateLockfile(t *testing.T) {
	t.Parallel()
	e := newPluginEnv(t, true)
	legacy, now := manyTriggers(8)
	x1, x2 := view("x", "1", "f1"), view("x", "2", "f2")
	e.sync(append(legacy, x1)...)
	e.commitAll()
	m := e.clone()
	m.status()
	m.sync(append(legacy, x2)...)
	m.commitAll()
	git(t, m.repo, "push", "-q")

	e.sync(append(now, x1)...)
	e.call("dbsync/git/pull", map[string]any{})
	e.status()
	e.wantDrift() // no DROP TRIGGER for the old names
	rep, changed := e.sync(append(now, x2)...)
	if changed != 0 || rep.PendingDelete != nil || len(rep.Deleted) != 0 || len(rep.Conflicts) != 0 {
		t.Fatalf("changed=%d %+v", changed, rep)
	}

	// After the rename is pushed, the teammate gets it by pulling, without a refetch.
	git(t, e.repo, "add", "-A")
	e.call("dbsync/git/commit", map[string]any{"message": "rename", "push": true, "forceGuard": true})
	m.call("dbsync/git/pull", map[string]any{})
	m.status()
	m.wantDrift()
	if rep, changed := m.sync(append(now, x2)...); changed != 0 || rep.PendingDelete != nil || rep.Renamed != 0 {
		t.Fatalf("changed=%d %+v", changed, rep)
	}
	if m.exists("app/triggers/trg00.sql") || !m.exists("app/triggers/t00__trg00.sql") {
		t.Fatal("teammate has the wrong files")
	}
}

func TestCaseClashGetsOwnFile(t *testing.T) {
	t.Parallel()
	table := func(name, col, fp string) ddl.SchemaObject {
		return ddl.SchemaObject{
			Ref:         ddl.ObjectRef{Database: "db", Schema: "app", Type: ddl.TypeTable, Name: name},
			DDL:         "CREATE TABLE app." + ddl.QuotePGIdent(name) + " (\n    " + col + " integer\n);\n",
			Fingerprint: fp,
		}
	}
	lower, upper := table("users", "a", "f1"), table("Users", "b", "f2")
	refs := func(visit func(ddl.ObjectRef)) { visit(lower.Ref); visit(upper.Ref) }
	upperPath := ddl.AddPathSuffix("app/tables/users.sql", ddl.PathClashes(refs)[upper.Ref.Key()])

	for name, onDisk := range map[string]ddl.SchemaObject{"lower on disk": lower, "upper on disk": upper} {
		for i := 0; i < 8; i++ {
			upperChanged, chunk := i%2 == 1, 1+i/6 // mostly one object per call
			e := newPluginEnv(t, true)
			// State of an older version: both objects point to one file.
			st, err := e.p.store.LoadState(e.ws.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range []ddl.SchemaObject{lower, upper} {
				st.Objects[o.Ref.Key()] = state.TrackedObject{Key: o.Ref.Key(), Ref: o.Ref, RelativePath: "app/tables/users.sql",
					Fingerprint: o.Fingerprint, ContentHash: ddl.HashDDL(o.DDL), GitBlobSHA1: ddl.GitBlobSHA1(o.DDL)}
			}
			if err := os.MkdirAll(filepath.Join(e.repo, "app", "tables"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeRepo(t, e.repo, "app/tables/users.sql", onDisk.DDL)

			up := upper
			if upperChanged {
				up = table("Users", "c", "f3")
			}
			e.chunk = chunk // with 1, the (random) order of the two objects matters
			rep, changed := e.sync(lower, up)
			if changed != 2 || len(rep.Conflicts) != 0 {
				t.Fatalf("%s: changed=%d %+v", name, changed, rep)
			}
			if rep, changed = e.sync(lower, up); changed != 0 {
				t.Fatalf("%s: must settle after one sync, changed=%d %+v", name, changed, rep)
			}
			e.wantFile("app/tables/users.sql", lower)
			e.wantFile(upperPath, up)
			e.wantDrift()
		}
	}
}

func TestTriggerDeployAndRealtime(t *testing.T) {
	t.Parallel()
	e := newPluginEnv(t, true)
	a, b := trigger("orders", "trg", "f", "fa"), trigger("items", "trg", "f", "fb")
	e.sync(a, b)
	e.commitAll()

	if err := os.Remove(filepath.Join(e.repo, "app", "triggers", "orders__trg.sql")); err != nil {
		t.Fatal(err)
	}
	writeRepo(t, e.repo, "app/triggers/stock__a__b.sql", trigger("stock", "a__b", "f", "").DDL)
	e.wantDrift("added app/triggers/stock__a__b.sql", "deleted app/triggers/orders__trg.sql")
	res := e.call("dbsync/deploy/preview", map[string]any{"includeDrops": true})
	sql := res["preview"].(map[string]any)["sql"].(string)
	if !strings.Contains(sql, "\nDROP TRIGGER IF EXISTS trg ON app.orders;") || !strings.Contains(sql, "CREATE OR REPLACE TRIGGER a__b") {
		t.Fatal(sql)
	}
	writeRepo(t, e.repo, "app/triggers/orders__trg.sql", a.DDL)

	// A DROP seen in DBX removes only the trigger of that table.
	res = e.call("dbsync/observation/parse", map[string]any{"sql": "DROP TRIGGER trg ON app.items", "database": "db"})
	parsed := res["event"].(map[string]any)["parsed"]
	step := e.call("dbsync/plan/verifyDrop", map[string]any{"database": "db", "parsed": parsed})["step"].(map[string]any)
	if !strings.Contains(step["sql"].(string), "c.relname = 'items'") {
		t.Fatal(step["sql"])
	}
	rep := e.call("dbsync/apply/dropIfMissing", map[string]any{"database": "db", "parsed": parsed})
	if del := rep["deleted"].([]any); len(del) != 1 || del[0] != "app/triggers/items__trg.sql" {
		t.Fatalf("%+v", rep)
	}
	if !e.exists("app/triggers/orders__trg.sql") {
		t.Fatal("trigger of the other table was removed")
	}
}

// A teammate who already ran Sync Now takes the pushed rename with Discard & Pull.
func TestTriggerRenameDiscardAndPull(t *testing.T) {
	t.Parallel()
	for _, lock := range []bool{true, false} {
		e := newPluginEnv(t, lock)
		legacy, now := manyTriggers(6)
		e.sync(legacy...)
		e.commitAll()
		m := e.clone()
		m.status()
		m.sync(legacy...)
		m.sync(now...)
		m.commitAll()
		git(t, m.repo, "push", "-q")

		e.sync(now...)
		e.call("dbsync/git/discardExternal", map[string]any{"pullAfter": true})
		e.status()
		if o := e.origins(); len(o) != 0 {
			t.Fatalf("lock=%v %v", lock, o)
		}
		e.wantDrift()
		rep, _ := e.sync(now...)
		if rep.PendingDelete != nil || len(rep.Conflicts) != 0 || len(e.origins()) != 0 {
			t.Fatalf("lock=%v %+v %v", lock, rep, e.origins())
		}
		if e.exists("app/triggers/trg00.sql") || !e.exists("app/triggers/t00__trg00.sql") {
			t.Fatalf("lock=%v: wrong files", lock)
		}
		e.wantDrift()
	}
}
