package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func writeBenchFile(tb testing.TB, repo, rel, content string) {
	tb.Helper()
	abs := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		tb.Fatal(err)
	}
}

func benchGitCommit(tb testing.TB, repo string) {
	tb.Helper()
	cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "gc.auto=0", "commit", "-q", "-m", "base")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		tb.Fatalf("git commit: %v\n%s", err, out)
	}
}
