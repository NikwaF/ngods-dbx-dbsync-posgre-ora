package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitLifecycleAndSuggestCommit(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	svc := NewService()

	if err := svc.Init(ctx, repo); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	// Configure local test git identity.
	_, _, _ = svc.run(ctx, repo, "config", "user.email", "test@example.com")
	_, _, _ = svc.run(ctx, repo, "config", "user.name", "DBSync Test")

	sqlDir := filepath.Join(repo, "hr", "procedures")
	if err := os.MkdirAll(sqlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sqlFile := filepath.Join(sqlDir, "sp_promote_emp.sql")
	if err := os.WriteFile(sqlFile, []byte("CREATE OR REPLACE PROCEDURE sp_promote_emp AS BEGIN NULL; END;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := svc.Status(ctx, repo)
	if err != nil || !st.IsRepo {
		t.Fatalf("Status failed: st=%+v err=%v", st, err)
	}
	if st.HasHEAD {
		t.Fatalf("expected HasHEAD=false before initial commit, got true")
	}
	if len(st.Unstaged) != 1 || st.Unstaged[0].Status != "U" {
		t.Fatalf("expected 1 untracked file, got %+v", st.Unstaged)
	}

	// Non-git directory returns IsRepo=false cleanly without error.
	nonRepo := t.TempDir()
	nonSt, nonErr := svc.Status(ctx, nonRepo)
	if nonErr != nil || nonSt.IsRepo {
		t.Fatalf("expected non-repo status IsRepo=false err=nil, got st=%+v err=%v", nonSt, nonErr)
	}

	diffNew, err := svc.Diff(ctx, repo, "hr/procedures/sp_promote_emp.sql", false, true)
	if err != nil || !strings.Contains(diffNew, "+CREATE OR REPLACE PROCEDURE") {
		t.Fatalf("unexpected new file diff: err=%v diff=%s", err, diffNew)
	}

	msg := SuggestCommitMessage(st.Unstaged)
	if !strings.Contains(msg, "feat(db): add procedure hr.sp_promote_emp") {
		t.Fatalf("unexpected commit suggestion: %s", msg)
	}

	if err := svc.Stage(ctx, repo, []string{"hr/procedures/sp_promote_emp.sql"}); err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	st, _ = svc.Status(ctx, repo)
	if len(st.Staged) != 1 || len(st.Unstaged) != 0 {
		t.Fatalf("expected 1 staged, got staged=%d unstaged=%d", len(st.Staged), len(st.Unstaged))
	}

	if _, err := svc.Commit(ctx, repo, msg); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	st, _ = svc.Status(ctx, repo)
	if len(st.Staged) != 0 || len(st.Unstaged) != 0 {
		t.Fatalf("expected clean working tree after commit, got %+v", st)
	}

	if err := svc.Checkout(ctx, repo, "feature/payroll", true); err != nil {
		t.Fatalf("Checkout -b failed: %v", err)
	}
	branches, err := svc.Branches(ctx, repo)
	if err != nil || branches.Current != "feature/payroll" {
		t.Fatalf("unexpected branches: %+v err=%v", branches, err)
	}
}

func TestRemoteManagement(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	svc := NewService()

	if err := svc.Init(ctx, repo); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	remotes, err := svc.ListRemotes(ctx, repo)
	if err != nil || len(remotes) != 0 {
		t.Fatalf("expected no remotes initially, got %+v err=%v", remotes, err)
	}

	if err := svc.SetRemote(ctx, repo, "origin", "https://example.com/org/db.git"); err != nil {
		t.Fatalf("SetRemote add failed: %v", err)
	}
	remotes, err = svc.ListRemotes(ctx, repo)
	if err != nil || len(remotes) != 1 || remotes[0].Name != "origin" || remotes[0].FetchURL != "https://example.com/org/db.git" {
		t.Fatalf("unexpected remotes after add: %+v err=%v", remotes, err)
	}

	// Updating existing remote uses set-url cleanly.
	if err := svc.SetRemote(ctx, repo, "origin", "git@example.com:org/db.git"); err != nil {
		t.Fatalf("SetRemote update failed: %v", err)
	}
	remotes, err = svc.ListRemotes(ctx, repo)
	if err != nil || len(remotes) != 1 || remotes[0].FetchURL != "git@example.com:org/db.git" {
		t.Fatalf("unexpected remotes after update: %+v err=%v", remotes, err)
	}

	if err := svc.SetRemote(ctx, repo, "-bad", "https://example.com/x.git"); err == nil {
		t.Fatalf("expected error for invalid remote name")
	}

	if err := svc.RemoveRemote(ctx, repo, "origin"); err != nil {
		t.Fatalf("RemoveRemote failed: %v", err)
	}
	remotes, err = svc.ListRemotes(ctx, repo)
	if err != nil || len(remotes) != 0 {
		t.Fatalf("expected no remotes after remove, got %+v err=%v", remotes, err)
	}
}

func TestPathspecSingleProcessAndReadIndexBlobs(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	svc := NewService()

	if err := svc.Init(ctx, repo); err != nil {
		t.Fatal(err)
	}
	_, _, _ = svc.run(ctx, repo, "config", "user.email", "test@example.com")
	_, _, _ = svc.run(ctx, repo, "config", "user.name", "DBSync Test")

	relA := "mcgdata/procedures/excelgen$setbindvariable.sql"
	relB := "mcgdata/views/v_with space.sql"
	contentA := "CREATE PROCEDURE excelgen$setbindvariable AS BEGIN NULL; END;\n"
	contentB := "CREATE VIEW v_space AS SELECT 1;\n"
	for rel, content := range map[string]string{relA: contentA, relB: contentB} {
		abs := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Stage both (special chars '$' and space) in a single pathspec-from-file process.
	if err := svc.Stage(ctx, repo, []string{relA, relB}); err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	st, err := svc.Status(ctx, repo)
	if err != nil || len(st.Staged) != 2 {
		t.Fatalf("expected 2 staged files, got %+v err=%v", st, err)
	}

	// ReadIndexBlobs via single `git cat-file --batch` (including 1 missing path).
	got := map[string]string{}
	if err := svc.ReadIndexBlobs(ctx, repo, []string{relA, "does/not/exist.sql", relB}, func(p string, data []byte) {
		got[p] = string(data)
	}); err != nil {
		t.Fatalf("ReadIndexBlobs failed: %v", err)
	}
	if len(got) != 2 || got[relA] != contentA || got[relB] != contentB {
		t.Fatalf("unexpected ReadIndexBlobs result: %+v", got)
	}

	// ReadIndexOIDs via single `git ls-files --stage -z` matches staged blobs instantly.
	oids, err := svc.ReadIndexOIDs(ctx, repo)
	if err != nil {
		t.Fatalf("ReadIndexOIDs failed: %v", err)
	}
	if oids[relA] == "" || oids[relB] == "" || oids[relA] == oids[relB] {
		t.Fatalf("unexpected ReadIndexOIDs result: %+v", oids)
	}

	// Unstage single path via pathspec-from-file (works even before initial commit).
	if err := svc.Unstage(ctx, repo, []string{relB}); err != nil {
		t.Fatalf("Unstage failed: %v", err)
	}
	st, _ = svc.Status(ctx, repo)
	if len(st.Staged) != 1 || len(st.Unstaged) != 1 {
		t.Fatalf("expected 1 staged + 1 unstaged after Unstage, got staged=%d unstaged=%d", len(st.Staged), len(st.Unstaged))
	}

	// Commit relA, modify it, then Discard via pathspec-from-file.
	if _, err := svc.Commit(ctx, repo, "feat: initial"); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	absA := filepath.Join(repo, filepath.FromSlash(relA))
	if err := os.WriteFile(absA, []byte("MODIFIED\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.Discard(ctx, repo, []string{relA}, false); err != nil {
		t.Fatalf("Discard failed: %v", err)
	}
	restored, _ := os.ReadFile(absA)
	if strings.ReplaceAll(string(restored), "\r\n", "\n") != contentA {
		t.Fatalf("expected restored content %q, got %q", contentA, string(restored))
	}

	// Verify StagedChanges and SuggestCommitMessage ignore .dbsync.lock when SQL files are present.
	if err := os.WriteFile(filepath.Join(repo, ".dbsync.lock"), []byte("# dbsync-lock\tv1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.Stage(ctx, repo, []string{".dbsync.lock", relB}); err != nil {
		t.Fatalf("Stage lock+sql failed: %v", err)
	}
	staged, hasHEAD, err := svc.StagedChanges(ctx, repo)
	if err != nil || !hasHEAD || len(staged) != 2 {
		t.Fatalf("unexpected StagedChanges: staged=%+v hasHEAD=%v err=%v", staged, hasHEAD, err)
	}
	if msg := SuggestCommitMessage(staged); strings.Contains(msg, ".dbsync.lock") {
		t.Fatalf("expected commit suggestion to ignore .dbsync.lock when SQL files exist, got %q", msg)
	}
	if msg := SuggestCommitMessage([]FileChange{{Path: ".dbsync.lock", Status: "A", Staged: true}}); !strings.Contains(msg, ".dbsync.lock") {
		t.Fatalf("expected lock-only commit suggestion to mention .dbsync.lock, got %q", msg)
	}
}
