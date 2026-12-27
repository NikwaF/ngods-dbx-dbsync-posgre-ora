package deploy

import (
	"context"
	"strings"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	gitpkg "github.com/ngods/dbsync-dbx/internal/git"
	"github.com/ngods/dbsync-dbx/internal/state"
)

// A column added locally and already committed must still produce an ALTER.
func TestPreviewAfterLocalCommit(t *testing.T) {
	const rel = "public/tables/t.sql"
	synced := "CREATE TABLE public.t (\n    id integer\n);\n"
	edited := "CREATE TABLE public.t (\n    id integer,\n    email text\n);\n"
	run := func(t *testing.T, syncedInGit bool) *DeployPreview {
		repo := t.TempDir()
		cfg := config.DefaultTeamConfig(config.DialectPostgres)
		ws := config.WorkspaceMapping{ID: "w", Dialect: config.DialectPostgres, RepoPath: repo, DefaultDatabase: "db"}
		svc, ctx := gitpkg.NewService(), context.Background()
		if err := svc.Init(ctx, repo); err != nil {
			t.Fatal(err)
		}
		commit := func(content string) {
			writeTestFile(t, repo, rel, content)
			if err := svc.Stage(ctx, repo, []string{rel}); err != nil {
				t.Fatal(err)
			}
			benchGitCommit(t, repo)
		}
		if syncedInGit {
			commit(synced)
		}
		commit(edited)

		ref := ddl.ObjectRef{Database: "db", Schema: "public", Type: ddl.TypeTable, Name: "t"}
		st := &state.WorkspaceState{Objects: map[string]state.TrackedObject{ref.Key(): {
			Key: ref.Key(), Ref: ref, RelativePath: rel, ContentHash: ddl.HashDDL(synced), GitBlobSHA1: ddl.GitBlobSHA1(synced),
		}}}
		snap, err := svc.CaptureDriftSnapshot(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		rep, _, err := DetectDriftWithGit(ws, cfg, st, &GitDriftInput{IndexOIDs: snap.IndexOIDs, DirtyPaths: snap.DirtyPaths, UntrackedPaths: snap.UntrackedPaths})
		if err != nil || rep.ModifiedCount != 1 {
			t.Fatalf("modified=%d err=%v", rep.ModifiedCount, err)
		}
		return BuildDeployPreview(ctx, ws, cfg, svc, rep.Items, PreviewOptions{})
	}

	t.Run("synced version is in git", func(t *testing.T) {
		p := run(t, true)
		if p.StatementCount != 1 || !strings.Contains(p.SQL, "ALTER TABLE public.t ADD COLUMN email text;") || len(p.Warnings) != 0 {
			t.Fatalf("stmts=%d warnings=%v\n%s", p.StatementCount, p.Warnings, p.SQL)
		}
	})
	t.Run("synced version was never staged", func(t *testing.T) {
		p := run(t, false)
		if p.StatementCount != 0 || len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "NOT in this script") ||
			!strings.Contains(p.SQL, "--     email text") {
			t.Fatalf("expected a clear warning and reference DDL: %v\n%s", p.Warnings, p.SQL)
		}
	})
}
