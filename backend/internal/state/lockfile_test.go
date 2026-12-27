package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/ddl"
)

func makeTracked(db, schema string, typ ddl.ObjectType, name, sig, rel, fp, sha, oid string) TrackedObject {
	ref := ddl.ObjectRef{
		Database:  db,
		Schema:    schema,
		Type:      typ,
		Name:      name,
		Signature: sig,
	}
	return TrackedObject{
		Key:          ref.Key(),
		Ref:          ref,
		RelativePath: rel,
		Fingerprint:  fp,
		ContentHash:  sha,
		GitBlobSHA1:  oid,
	}
}

func TestLockFileRoundTripAndSortedOutput(t *testing.T) {
	repo := t.TempDir()
	tbl := makeTracked("mcgdata", "mcgdata", ddl.TypeTable, "z_orders", "", "mcgdata/tables/z_orders.sql", "fp_z", "sha_z", "oid_z")
	fn := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "a_calc", "integer, text", "mcgdata/functions/a_calc__int4_text.sql", "fp_a", "sha_a", "oid_a")
	objs := map[string]TrackedObject{
		tbl.Key: tbl,
		fn.Key:  fn,
	}

	sum, err := WriteLockFile(repo, "postgres", "mcgdata", objs)
	if err != nil {
		t.Fatalf("WriteLockFile failed: %v", err)
	}
	if !sum.Exists || sum.ObjectCount != 2 || sum.FileHash == "" {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	raw, err := os.ReadFile(LockFilePath(repo))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected header + 2 lines, got %d lines:\n%s", len(lines), string(raw))
	}
	// Deterministic sorted order by relativePath: a_calc before z_orders.
	if !strings.HasPrefix(lines[1], "mcgdata/functions/a_calc__int4_text.sql\t") ||
		!strings.HasPrefix(lines[2], "mcgdata/tables/z_orders.sql\t") {
		t.Fatalf("expected sorted TSV lines, got:\n%s", string(raw))
	}

	lf, exists, err := ReadLockFile(repo)
	if err != nil || !exists || lf == nil {
		t.Fatalf("ReadLockFile failed: exists=%v err=%v", exists, err)
	}
	if lf.Header.Dialect != "postgres" || lf.Header.DefaultDatabase != "mcgdata" {
		t.Fatalf("unexpected header: %+v", lf.Header)
	}
	if lf.ObjectCount != 2 || lf.FileHash != sum.FileHash {
		t.Fatalf("mismatch count/hash: lf=%+v sum=%+v", lf, sum)
	}
	gotFn := lf.Objects[fn.Key]
	if gotFn.Fingerprint != "fp_a" || gotFn.ContentHash != "sha_a" || gotFn.GitBlobSHA1 != "oid_a" || gotFn.Ref.Signature != "integer, text" {
		t.Fatalf("unexpected function entry: %+v", gotFn)
	}
}

func TestHydrateAndSmartMergeFromLock(t *testing.T) {
	dataDir := t.TempDir()
	repo := t.TempDir()
	store, err := NewStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	// Dev A writes initial lockfile with 2 objects.
	fnA1 := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "fn_a", "", "mcgdata/functions/fn_a.sql", "fp_a_v1", "sha_a_v1", "oid_a_v1")
	fnB1 := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "fn_b", "", "mcgdata/functions/fn_b.sql", "fp_b_v1", "sha_b_v1", "oid_b_v1")
	lockObjs := map[string]TrackedObject{
		fnA1.Key: fnA1,
		fnB1.Key: fnB1,
	}
	if _, err := WriteLockFile(repo, "postgres", "mcgdata", lockObjs); err != nil {
		t.Fatal(err)
	}

	// Dev B clones repo with empty local state -> auto-hydrate immediately.
	changed, count, sum, err := store.HydrateOrMergeFromLock("ws-dev-b", repo, nil)
	if err != nil || !changed || count != 2 || !sum.Exists {
		t.Fatalf("expected hydrate of 2 objects, got changed=%v count=%d sum=%+v err=%v", changed, count, sum, err)
	}

	// Repeated call with unchanged lockfile is a fast no-op.
	changed, _, _, err = store.HydrateOrMergeFromLock("ws-dev-b", repo, nil)
	if err != nil || changed {
		t.Fatalf("expected no-op on unchanged lockfile, got changed=%v err=%v", changed, err)
	}

	// Dev B makes an uncommitted realtime DDL edit to fn_b (updates local state to v2_local).
	stB, _ := store.LoadState("ws-dev-b")
	fnBLocal := stB.Objects[fnB1.Key]
	fnBLocal.Fingerprint = "fp_b_v2_local"
	fnBLocal.ContentHash = "sha_b_v2_local"
	stB.Objects[fnB1.Key] = fnBLocal
	_ = store.SaveState(stB)

	// Meanwhile Dev A commits fn_a v2 + adds fn_c, and Dev B pulls new .dbsync.lock.
	fnA2 := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "fn_a", "", "mcgdata/functions/fn_a.sql", "fp_a_v2", "sha_a_v2", "oid_a_v2")
	fnC1 := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "fn_c", "", "mcgdata/functions/fn_c.sql", "fp_c_v1", "sha_c_v1", "oid_c_v1")
	lockObjs[fnA2.Key] = fnA2
	lockObjs[fnC1.Key] = fnC1
	if _, err := WriteLockFile(repo, "postgres", "mcgdata", lockObjs); err != nil {
		t.Fatal(err)
	}

	// Smart merge with fn_b dirty: fn_a updated to v2, fn_c added, fn_b PRESERVED at v2_local!
	dirty := map[string]bool{"mcgdata/functions/fn_b.sql": true}
	changed, merged, _, err := store.HydrateOrMergeFromLock("ws-dev-b", repo, dirty)
	if err != nil || !changed || merged != 2 {
		t.Fatalf("expected smart merge of 2 entries, got changed=%v merged=%d err=%v", changed, merged, err)
	}

	stB, _ = store.LoadState("ws-dev-b")
	if stB.Objects[fnA2.Key].Fingerprint != "fp_a_v2" {
		t.Fatalf("expected fn_a updated to v2, got %+v", stB.Objects[fnA2.Key])
	}
	if stB.Objects[fnC1.Key].Fingerprint != "fp_c_v1" {
		t.Fatalf("expected fn_c added, got %+v", stB.Objects[fnC1.Key])
	}
	if stB.Objects[fnB1.Key].Fingerprint != "fp_b_v2_local" {
		t.Fatalf("expected dirty fn_b preserved at v2_local, got %+v", stB.Objects[fnB1.Key])
	}
}

func TestSyncLockFileForStagedSelectiveCommit(t *testing.T) {
	dataDir := t.TempDir()
	repo := t.TempDir()
	store, err := NewStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	fnA2 := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "fn_a", "", "mcgdata/functions/fn_a.sql", "fp_a_v2", "sha_a_v2", "")
	fnExt2 := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "fn_ext", "", "mcgdata/functions/fn_ext.sql", "fp_ext_v2_unstaged", "sha_ext_v2_unstaged", "")
	fnA1 := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "fn_a", "", "mcgdata/functions/fn_a.sql", "fp_a_v1", "sha_a_v1", "")
	fnExt1 := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "fn_ext", "", "mcgdata/functions/fn_ext.sql", "fp_ext_v1", "sha_ext_v1", "")
	fnDrop1 := makeTracked("mcgdata", "mcgdata", ddl.TypeFunction, "fn_drop", "", "mcgdata/functions/fn_drop.sql", "fp_drop_v1", "sha_drop_v1", "")

	// Local state has fn_a (v2), fn_ext (v2 - unstaged external!), and fn_drop was deleted.
	st, _ := store.LoadState("ws-1")
	st.Objects = map[string]TrackedObject{
		fnA2.Key:   fnA2,
		fnExt2.Key: fnExt2,
	}
	_ = store.SaveState(st)

	// Guard: existing repo (hasHEAD=true) without .dbsync.lock does NOT create a misleading partial lockfile.
	updated, sum, err := store.SyncLockFileForStaged("ws-1", repo, "postgres", "mcgdata", true, []StagedPathChange{
		{Path: "mcgdata/functions/fn_a.sql", Status: "M"},
	})
	if err != nil || updated || sum.Exists {
		t.Fatalf("expected no partial lockfile on existing repo without lockfile, got updated=%v sum=%+v err=%v", updated, sum, err)
	}

	// Seed existing lockfile with fn_a v1, fn_ext v1, fn_drop v1.
	seed := map[string]TrackedObject{
		fnA1.Key:    fnA1,
		fnExt1.Key:  fnExt1,
		fnDrop1.Key: fnDrop1,
	}
	if _, err := WriteLockFile(repo, "postgres", "mcgdata", seed); err != nil {
		t.Fatal(err)
	}

	// Selective commit stages ONLY fn_a (M) and fn_drop (D) — fn_ext stays untouched in lockfile!
	updated, sum, err = store.SyncLockFileForStaged("ws-1", repo, "postgres", "mcgdata", true, []StagedPathChange{
		{Path: "mcgdata/functions/fn_a.sql", Status: "M"},
		{Path: "mcgdata/functions/fn_drop.sql", Status: "D"},
	})
	if err != nil || !updated || sum.ObjectCount != 2 {
		t.Fatalf("expected updated lockfile with 2 objects, got updated=%v sum=%+v err=%v", updated, sum, err)
	}

	lf, _, err := ReadLockFile(repo)
	if err != nil {
		t.Fatal(err)
	}
	if lf.Objects[fnA2.Key].Fingerprint != "fp_a_v2" {
		t.Fatalf("expected fn_a updated to v2, got %+v", lf.Objects[fnA2.Key])
	}
	if lf.Objects[fnExt1.Key].Fingerprint != "fp_ext_v1" {
		t.Fatalf("expected unstaged fn_ext to remain v1, got %+v", lf.Objects[fnExt1.Key])
	}
	if _, stillThere := lf.Objects[fnDrop1.Key]; stillThere {
		t.Fatalf("expected dropped fn_drop removed from lockfile")
	}

	// Verify initial bootstrap commit (hasHEAD=false, no lockfile yet) creates lockfile cleanly.
	repo2 := t.TempDir()
	updated, sum, err = store.SyncLockFileForStaged("ws-1", repo2, "postgres", "mcgdata", false, []StagedPathChange{
		{Path: filepath.ToSlash("mcgdata/functions/fn_a.sql"), Status: "A"},
	})
	if err != nil || !updated || !sum.Exists || sum.ObjectCount != 1 {
		t.Fatalf("expected bootstrap lockfile creation, got updated=%v sum=%+v err=%v", updated, sum, err)
	}
}

func TestLockMergeKeepsUpgradedFingerprint(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	mk := func(name, fp, hash string) TrackedObject {
		return makeTracked("db", "HR", ddl.TypeTable, name, "", "HR/tables/"+name+".sql", fp, hash, "oid")
	}
	same, other, touched := mk("SAME", "f1", "h1"), mk("OTHER", "f2-new", "h2-new"), mk("TOUCHED", "f3", "h3")
	if _, err := WriteLockFile(repo, "oracle", "db", map[string]TrackedObject{same.Key: same, other.Key: other, touched.Key: touched}); err != nil {
		t.Fatal(err)
	}
	st, _ := store.LoadState("w")
	st.Objects[same.Key] = mk("SAME", "f1"+ddl.FingerprintRev, "h1")
	st.Objects[other.Key] = mk("OTHER", "f2"+ddl.FingerprintRev, "h2-old")
	st.Objects[touched.Key] = touched
	if _, _, _, err := store.HydrateOrMergeFromLock("w", repo, nil); err != nil {
		t.Fatal(err)
	}
	if got := st.Objects[same.Key].Fingerprint; got != "f1"+ddl.FingerprintRev {
		t.Fatalf("same content must keep the upgraded fingerprint, got %q", got)
	}
	if got := st.Objects[other.Key].Fingerprint; got != "f2-new" {
		t.Fatalf("different content must follow the lockfile, got %q", got)
	}
	// A later commit of any file upgrades the shared lockfile as well.
	if _, _, err := store.SyncLockFileForStaged("w", repo, "oracle", "db", true, []StagedPathChange{{Path: touched.RelativePath, Status: "M"}}); err != nil {
		t.Fatal(err)
	}
	lf, _, err := ReadLockFile(repo)
	if err != nil || lf.Objects[same.Key].Fingerprint != "f1"+ddl.FingerprintRev {
		t.Fatalf("lockfile not upgraded: %+v err=%v", lf.Objects[same.Key], err)
	}
}
