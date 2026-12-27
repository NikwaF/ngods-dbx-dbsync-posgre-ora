package deploy

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	gitpkg "github.com/ngods/dbsync-dbx/internal/git"
	"github.com/ngods/dbsync-dbx/internal/state"
)

// Drift scan over 38k tracked objects plus a preview of 200 modified, uncommitted tables.
// See internal/sync/bench38k_test.go for how to compare two versions.
func bench38kDeploy(b *testing.B) (config.WorkspaceMapping, config.TeamConfig, *state.WorkspaceState, *GitDriftInput, *gitpkg.Service) {
	b.Helper()
	repo := b.TempDir()
	cfg := config.DefaultTeamConfig(config.DialectPostgres)
	ws := config.WorkspaceMapping{ID: "bench", Dialect: config.DialectPostgres, RepoPath: repo, DefaultDatabase: "db"}
	st := &state.WorkspaceState{WorkspaceID: ws.ID, Objects: map[string]state.TrackedObject{}}
	in := &GitDriftInput{IndexOIDs: map[string]string{}, DirtyPaths: map[string]bool{}}
	table := func(name string, cols int) string {
		var sb strings.Builder
		fmt.Fprintf(&sb, "CREATE TABLE app.%s (\n    id integer NOT NULL", name)
		for c := 0; c < cols; c++ {
			fmt.Fprintf(&sb, ",\n    col_%d character varying(50)", c)
		}
		sb.WriteString("\n);\n")
		return sb.String()
	}
	var modified []string
	for i := 0; i < 38000; i++ {
		typ, name := ddl.TypeView, fmt.Sprintf("obj_%05d", i)
		if i < 200 {
			typ = ddl.TypeTable
		}
		ref := ddl.ObjectRef{Database: "db", Schema: "app", Type: typ, Name: name}
		rel := ddl.RelativePath(ref, "", false, false, true)
		content := table(name, 30)
		oid := ddl.GitBlobSHA1(content)
		st.Objects[ref.Key()] = state.TrackedObject{Key: ref.Key(), Ref: ref, RelativePath: rel, ContentHash: ddl.HashDDL(content), GitBlobSHA1: oid}
		in.IndexOIDs[rel] = oid
		if i < 200 {
			writeBenchFile(b, repo, rel, content)
			modified = append(modified, rel)
		}
	}
	svc := gitpkg.NewService()
	ctx := context.Background()
	if err := svc.Init(ctx, repo); err != nil {
		b.Fatal(err)
	}
	if err := svc.Stage(ctx, repo, modified); err != nil {
		b.Fatal(err)
	}
	benchGitCommit(b, repo)
	for i, rel := range modified {
		writeBenchFile(b, repo, rel, table(fmt.Sprintf("obj_%05d", i), 31))
		in.DirtyPaths[rel] = true
	}
	return ws, cfg, st, in, svc
}

func Benchmark38kDrift(b *testing.B) {
	ws, cfg, st, in, _ := bench38kDeploy(b)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		rep, _, err := DetectDriftWithGit(ws, cfg, st, in)
		if err != nil || rep.ModifiedCount != 200 {
			b.Fatalf("modified=%d err=%v", rep.ModifiedCount, err)
		}
	}
}

func Benchmark38kPreview200Tables(b *testing.B) {
	ws, cfg, st, in, svc := bench38kDeploy(b)
	rep, _, err := DetectDriftWithGit(ws, cfg, st, in)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		p := BuildDeployPreview(context.Background(), ws, cfg, svc, rep.Items, PreviewOptions{WrapTransaction: true})
		if p.StatementCount != 200 {
			b.Fatalf("statements=%d", p.StatementCount)
		}
	}
}
