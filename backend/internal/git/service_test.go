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
	if len(st.Unstaged) != 1 || st.Unstaged[0].Status != "U" {
		t.Fatalf("expected 1 untracked file, got %+v", st.Unstaged)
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
