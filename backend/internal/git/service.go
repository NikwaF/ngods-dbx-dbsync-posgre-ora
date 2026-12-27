package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FileChange represents one changed file parsed from `git status --porcelain=v1 -z -uall`.
type FileChange struct {
	Path           string `json:"path"`
	OrigPath       string `json:"origPath,omitempty"`
	Status         string `json:"status"` // "A", "M", "D", "R", "U"
	Staged         bool   `json:"staged"`
	Untracked      bool   `json:"untracked,omitempty"`
	Origin         string `json:"origin,omitempty"`         // "mine" | "external" | "mine_on_external" | "conflict"
	ConflictReason string `json:"conflictReason,omitempty"` // "modified_in_both" | "added_in_both" | "dropped_in_db"
}

// RepoStatus summarizes the Git repository state.
type RepoStatus struct {
	IsRepo    bool         `json:"isRepo"`
	HasHEAD   bool         `json:"hasHead"`
	Branch    string       `json:"branch"`
	Upstream  string       `json:"upstream,omitempty"`
	Ahead     int          `json:"ahead"`
	Behind    int          `json:"behind"`
	Staged    []FileChange `json:"staged"`
	Unstaged  []FileChange `json:"unstaged"`
	HasRemote bool         `json:"hasRemote"`
}

// BranchInfo lists local/remote branches.
type BranchInfo struct {
	Current  string   `json:"current"`
	Local    []string `json:"local"`
	Remote   []string `json:"remote"`
}

// RemoteInfo describes a configured Git remote (fetch/push URLs).
type RemoteInfo struct {
	Name     string `json:"name"`
	FetchURL string `json:"fetchUrl"`
	PushURL  string `json:"pushUrl,omitempty"`
}

// Service runs system Git CLI commands safely (no shell, inherits OS SSH/GCM auth).
type Service struct {
	timeout time.Duration
}

func NewService() *Service {
	return &Service{timeout: 30 * time.Second}
}

func (s *Service) run(ctx context.Context, dir string, args ...string) (string, string, error) {
	return s.runWithStdin(ctx, dir, nil, args...)
}

func (s *Service) runWithStdin(ctx context.Context, dir string, stdin []byte, args ...string) (string, string, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	// Prevent interactive terminal prompts from hanging inside the sidecar.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func nulPathspec(paths []string) []byte {
	var b bytes.Buffer
	for _, p := range paths {
		b.WriteString(filepath.ToSlash(p))
		b.WriteByte(0)
	}
	return b.Bytes()
}

// Status reads branch, ahead/behind, and staged/unstaged file lists.
// Runs `git status` and `git remote` concurrently and derives IsRepo/HasHEAD
// directly from porcelain output (cutting 4 sequential git spawns down to 2 parallel).
func (s *Service) Status(ctx context.Context, repoPath string) (*RepoStatus, error) {
	res := &RepoStatus{
		Staged:   []FileChange{},
		Unstaged: []FileChange{},
	}
	if strings.TrimSpace(repoPath) == "" {
		return res, nil
	}

	var (
		statusOut, statusErr string
		statusRunErr         error
		remOut               string
		remErr               error
		wg                   sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		statusOut, statusErr, statusRunErr = s.run(ctx, repoPath, "status", "--porcelain=v1", "-b", "-z", "-uall")
	}()
	go func() {
		defer wg.Done()
		remOut, _, remErr = s.run(ctx, repoPath, "remote")
	}()
	wg.Wait()

	if statusRunErr != nil {
		lowerErr := strings.ToLower(statusErr)
		if strings.Contains(lowerErr, "not a git repository") || os.IsNotExist(statusRunErr) {
			return res, nil
		}
		// Directory itself may not exist yet.
		if _, statErr := os.Stat(repoPath); statErr != nil {
			return res, nil
		}
		return nil, fmt.Errorf("git status failed: %s", strings.TrimSpace(statusErr))
	}
	res.IsRepo = true
	res.HasHEAD = true
	parsePorcelainStatus(statusOut, res)
	if remErr == nil && strings.TrimSpace(remOut) != "" {
		res.HasRemote = true
	}
	return res, nil
}

func parsePorcelainStatus(raw string, res *RepoStatus) {
	entries := strings.Split(raw, "\x00")
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if e == "" {
			continue
		}
		if strings.HasPrefix(e, "## ") {
			parseBranchHeader(strings.TrimPrefix(e, "## "), res)
			continue
		}
		if len(e) < 4 {
			continue
		}
		x := e[0]
		y := e[1]
		path := filepath.ToSlash(e[3:])
		origPath := ""
		if (x == 'R' || x == 'C' || y == 'R' || y == 'C') && i+1 < len(entries) {
			origPath = filepath.ToSlash(entries[i+1])
			i++
		}
		if x == '?' && y == '?' {
			res.Unstaged = append(res.Unstaged, FileChange{
				Path:      path,
				Status:    "U",
				Staged:    false,
				Untracked: true,
			})
			continue
		}
		if x != ' ' && x != '?' {
			res.Staged = append(res.Staged, FileChange{
				Path:     path,
				OrigPath: origPath,
				Status:   string(x),
				Staged:   true,
			})
		}
		if y != ' ' && y != '?' {
			res.Unstaged = append(res.Unstaged, FileChange{
				Path:     path,
				OrigPath: origPath,
				Status:   string(y),
				Staged:   false,
			})
		}
	}
}

func parseBranchHeader(hdr string, res *RepoStatus) {
	hdr = strings.TrimSpace(hdr)
	if strings.HasPrefix(hdr, "No commits yet on ") {
		res.Branch = strings.TrimPrefix(hdr, "No commits yet on ")
		res.HasHEAD = false
		return
	}
	if strings.HasPrefix(hdr, "Initial commit on ") {
		res.Branch = strings.TrimPrefix(hdr, "Initial commit on ")
		res.HasHEAD = false
		return
	}
	// Format: main...origin/main [ahead 1, behind 2]
	if idx := strings.Index(hdr, " ["); idx >= 0 {
		meta := strings.TrimSuffix(hdr[idx+2:], "]")
		hdr = hdr[:idx]
		for _, part := range strings.Split(meta, ",") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, "ahead ") {
				_, _ = fmt.Sscanf(strings.TrimPrefix(part, "ahead "), "%d", &res.Ahead)
			} else if strings.HasPrefix(part, "behind ") {
				_, _ = fmt.Sscanf(strings.TrimPrefix(part, "behind "), "%d", &res.Behind)
			}
		}
	}
	if idx := strings.Index(hdr, "..."); idx >= 0 {
		res.Branch = hdr[:idx]
		res.Upstream = hdr[idx+3:]
	} else {
		res.Branch = hdr
	}
}

// Diff returns unified diff text for a single file (lazy-loaded).
func (s *Service) Diff(ctx context.Context, repoPath, relPath string, staged bool, untracked bool) (string, error) {
	if relPath == "" {
		return "", errors.New("path is required")
	}
	if untracked {
		abs := filepath.Join(repoPath, filepath.FromSlash(relPath))
		data, err := os.ReadFile(abs)
		if err != nil {
			return "", err
		}
		return formatNewFileDiff(relPath, string(data)), nil
	}
	args := []string{"diff", "--no-color", "-U5"}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, "--", relPath)
	out, stderr, err := s.run(ctx, repoPath, args...)
	if err != nil {
		return "", fmt.Errorf("git diff failed: %s", strings.TrimSpace(stderr))
	}
	if strings.TrimSpace(out) == "" && !staged {
		// Newly added file staged or empty diff fallback.
		return "", nil
	}
	return out, nil
}

// ShowFileAtHEAD returns the committed content of relPath at HEAD (used for table migration diffs).
func (s *Service) ShowFileAtHEAD(ctx context.Context, repoPath, relPath string) (string, error) {
	if relPath == "" {
		return "", errors.New("path is required")
	}
	out, stderr, err := s.run(ctx, repoPath, "show", "HEAD:"+filepath.ToSlash(relPath))
	if err != nil {
		return "", fmt.Errorf("git show HEAD:%s failed: %s", relPath, strings.TrimSpace(stderr))
	}
	return out, nil
}

// ShowFileAtIndex returns the staged content of relPath in the Git index.
func (s *Service) ShowFileAtIndex(ctx context.Context, repoPath, relPath string) (string, error) {
	if relPath == "" {
		return "", errors.New("path is required")
	}
	out, stderr, err := s.run(ctx, repoPath, "show", ":"+filepath.ToSlash(relPath))
	if err != nil {
		return "", fmt.Errorf("git show :%s failed: %s", relPath, strings.TrimSpace(stderr))
	}
	return out, nil
}

// ReadIndexOIDs returns a map of relative path -> Git blob SHA-1 OID for all staged/indexed files
// using a single fast `git ls-files --stage -z` call (~0.4s for 38k files; avoids decompressing blobs).
func (s *Service) ReadIndexOIDs(ctx context.Context, repoPath string) (map[string]string, error) {
	return s.ReadIndexOIDsForPaths(ctx, repoPath, nil)
}

// ReadIndexOIDsForPaths scopes `git ls-files --stage -z` to specific paths when <= 60 paths are requested
// (~15ms vs ~440ms full scan on 38k-file repos), falling back to a full scan for larger batches.
func (s *Service) ReadIndexOIDsForPaths(ctx context.Context, repoPath string, paths []string) (map[string]string, error) {
	args := []string{"ls-files", "--stage", "-z"}
	if len(paths) > 0 && len(paths) <= 60 {
		args = append(args, "--")
		for _, p := range paths {
			args = append(args, filepath.ToSlash(p))
		}
	}
	out, stderr, err := s.run(ctx, repoPath, args...)
	if err != nil {
		return nil, fmt.Errorf("git ls-files --stage failed: %s", strings.TrimSpace(stderr))
	}
	capHint := 1024
	if len(paths) > 0 && len(paths) < capHint {
		capHint = len(paths)
	}
	oids := make(map[string]string, capHint)
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		tab := strings.IndexByte(entry, '\t')
		if tab < 0 {
			continue
		}
		meta := strings.Fields(entry[:tab])
		if len(meta) < 2 {
			continue
		}
		oids[filepath.ToSlash(entry[tab+1:])] = meta[1]
	}
	return oids, nil
}

// DriftSnapshot holds a fast parallel Git index + status snapshot for O(1) deploy drift scanning.
type DriftSnapshot struct {
	IsRepo         bool
	Branch         string
	IndexOIDs      map[string]string // forward-slash path -> blob SHA-1 OID
	DirtyPaths     map[string]bool   // paths with staged or unstaged modifications/deletions
	UntrackedPaths []string          // untracked files in working tree
}

// CaptureDriftSnapshot runs `git status --porcelain=v1 -b -z -uall` and `git ls-files --stage -z`
// in parallel (~0.5s total for 38k files) so DetectDrift skips reading unchanged files from disk.
func (s *Service) CaptureDriftSnapshot(ctx context.Context, repoPath string) (*DriftSnapshot, error) {
	snap := &DriftSnapshot{
		IndexOIDs:  map[string]string{},
		DirtyPaths: map[string]bool{},
	}
	if strings.TrimSpace(repoPath) == "" {
		return snap, nil
	}
	var (
		stRes   *RepoStatus
		stErr   error
		oids    map[string]string
		oidsErr error
		wg      sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		stRes, stErr = s.Status(ctx, repoPath)
	}()
	go func() {
		defer wg.Done()
		oids, oidsErr = s.ReadIndexOIDs(ctx, repoPath)
	}()
	wg.Wait()

	if stErr != nil || stRes == nil || !stRes.IsRepo {
		return snap, stErr
	}
	snap.IsRepo = true
	snap.Branch = stRes.Branch
	if oidsErr == nil && oids != nil {
		snap.IndexOIDs = oids
	}
	for _, ch := range stRes.Staged {
		snap.DirtyPaths[ch.Path] = true
		if ch.OrigPath != "" {
			snap.DirtyPaths[ch.OrigPath] = true
		}
	}
	for _, ch := range stRes.Unstaged {
		if ch.Untracked {
			snap.UntrackedPaths = append(snap.UntrackedPaths, ch.Path)
		} else {
			snap.DirtyPaths[ch.Path] = true
			if ch.OrigPath != "" {
				snap.DirtyPaths[ch.OrigPath] = true
			}
		}
	}
	return snap, nil
}

// ReadIndexBlobs streams staged file contents for all relPaths using a SINGLE `git cat-file --batch`
// process (avoids spawning thousands of `git show` subprocesses on large repos).
// Calls fn(relPath, data) for each blob found in the Git index.
func (s *Service) ReadIndexBlobs(ctx context.Context, repoPath string, relPaths []string, fn func(relPath string, data []byte)) error {
	return s.readBlobsBatch(ctx, repoPath, ":", relPaths, fn)
}

// ReadHEADBlobs streams HEAD file contents for all relPaths using a SINGLE `git cat-file --batch`
// process (used by Deploy Preview when diffing multiple modified tables against git HEAD).
func (s *Service) ReadHEADBlobs(ctx context.Context, repoPath string, relPaths []string, fn func(relPath string, data []byte)) error {
	return s.readBlobsBatch(ctx, repoPath, "HEAD:", relPaths, fn)
}

// ReadBlobsByOID reads blobs by object id with a single `git cat-file --batch` process. Ids that
// are not in the object database (content never staged or committed) are skipped.
func (s *Service) ReadBlobsByOID(ctx context.Context, repoPath string, oids []string, fn func(oid string, data []byte)) error {
	return s.readBlobsBatch(ctx, repoPath, "", oids, fn)
}

func (s *Service) readBlobsBatch(ctx context.Context, repoPath string, revPrefix string, relPaths []string, fn func(relPath string, data []byte)) error {
	if len(relPaths) == 0 {
		return nil
	}
	var batchPaths []string
	var fallbackPaths []string
	for _, p := range relPaths {
		norm := filepath.ToSlash(p)
		if strings.ContainsAny(norm, "\r\n") {
			fallbackPaths = append(fallbackPaths, norm)
			continue
		}
		batchPaths = append(batchPaths, norm)
	}
	for _, p := range fallbackPaths {
		var (
			out string
			err error
		)
		if revPrefix == "HEAD:" {
			out, err = s.ShowFileAtHEAD(ctx, repoPath, p)
		} else {
			out, err = s.ShowFileAtIndex(ctx, repoPath, p)
		}
		if err == nil {
			fn(p, []byte(out))
		}
	}
	if len(batchPaths) == 0 {
		return nil
	}

	batchCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(batchCtx, "git", "cat-file", "--batch")
	if repoPath != "" {
		cmd.Dir = repoPath
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return err
	}

	// Write queries asynchronously to prevent stdin/stdout pipe deadlocks on thousands of paths.
	go func() {
		bw := bufio.NewWriterSize(stdinPipe, 64*1024)
		for _, p := range batchPaths {
			_, _ = bw.WriteString(revPrefix)
			_, _ = bw.WriteString(p)
			_ = bw.WriteByte('\n')
		}
		_ = bw.Flush()
		_ = stdinPipe.Close()
	}()

	br := bufio.NewReaderSize(stdoutPipe, 64*1024)
	for _, p := range batchPaths {
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			break
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasSuffix(line, " missing") || line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 3 {
			continue
		}
		size, serr := strconv.ParseInt(parts[2], 10, 64)
		if serr != nil || size < 0 {
			continue
		}
		buf := make([]byte, size)
		if _, rerr := io.ReadFull(br, buf); rerr != nil {
			break
		}
		// Consume trailing LF after object content.
		_, _ = br.ReadByte()
		fn(p, buf)
	}

	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git cat-file --batch failed: %s", strings.TrimSpace(stderr.String()))
	}
	return nil
}

func formatNewFileDiff(relPath, content string) string {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("diff --git a/%s b/%s\n", relPath, relPath))
	b.WriteString("new file mode 100644\n")
	b.WriteString("--- /dev/null\n")
	b.WriteString(fmt.Sprintf("+++ b/%s\n", relPath))
	b.WriteString(fmt.Sprintf("@@ -0,0 +1,%d @@\n", len(lines)))
	for _, l := range lines {
		b.WriteByte('+')
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// Stage adds specified paths (or all when paths is empty) in a SINGLE git process
// using --pathspec-from-file=- --pathspec-file-nul (1 index write, no Windows cmdline limit).
func (s *Service) Stage(ctx context.Context, repoPath string, paths []string) error {
	stageCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	if len(paths) == 0 {
		if _, stderr, err := s.run(stageCtx, repoPath, "add", "-A"); err != nil {
			return fmt.Errorf("git add failed: %s", strings.TrimSpace(stderr))
		}
		return nil
	}
	if _, stderr, err := s.runWithStdin(stageCtx, repoPath, nulPathspec(paths), "add", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return fmt.Errorf("git add failed: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// Unstage removes paths from the index (or all staged files when paths is empty) in a SINGLE git process.
func (s *Service) Unstage(ctx context.Context, repoPath string, paths []string) error {
	unstageCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	if len(paths) == 0 {
		// Works both with and without an initial commit.
		if _, stderr, err := s.run(unstageCtx, repoPath, "reset", "-q", "HEAD", "--"); err != nil {
			if _, stderr2, err2 := s.run(unstageCtx, repoPath, "rm", "--cached", "-r", "-q", "--", "."); err2 != nil {
				return fmt.Errorf("git unstage failed: %s (%s)", strings.TrimSpace(stderr), strings.TrimSpace(stderr2))
			}
		}
		return nil
	}
	spec := nulPathspec(paths)
	if _, stderr, err := s.runWithStdin(unstageCtx, repoPath, spec, "reset", "-q", "HEAD", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		if _, stderr2, err2 := s.runWithStdin(unstageCtx, repoPath, spec, "rm", "--cached", "-q", "--pathspec-from-file=-", "--pathspec-file-nul"); err2 != nil {
			return fmt.Errorf("git unstage failed: %s (%s)", strings.TrimSpace(stderr), strings.TrimSpace(stderr2))
		}
	}
	return nil
}

// Discard restores tracked files in a SINGLE git process or removes untracked files directly.
func (s *Service) Discard(ctx context.Context, repoPath string, paths []string, untracked bool) error {
	if len(paths) == 0 {
		return errors.New("paths required for discard")
	}
	if untracked {
		for _, p := range paths {
			if strings.Contains(p, "..") || filepath.IsAbs(p) {
				return fmt.Errorf("unsafe path: %s", p)
			}
			abs := filepath.Join(repoPath, filepath.FromSlash(p))
			if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	discardCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	if _, stderr, err := s.runWithStdin(discardCtx, repoPath, nulPathspec(paths), "checkout", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return fmt.Errorf("git discard failed: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// CurrentBranch returns the current branch name quickly without running a full git status.
func (s *Service) CurrentBranch(ctx context.Context, repoPath string) (string, error) {
	out, stderr, err := s.run(ctx, repoPath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse failed: %s", strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out), nil
}

// Commit commits currently staged changes with message.
// Passes `-c gc.auto=0` and `-q` so giant commits (8,000+ files) never flood stdout or hang
// waiting on background `git gc --auto` pipe handles on Windows.
func (s *Service) Commit(ctx context.Context, repoPath, message string) (string, error) {
	msg := strings.TrimSpace(message)
	if msg == "" {
		return "", errors.New("commit message is required")
	}
	commitCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	_, stderr, err := s.run(commitCtx, repoPath, "-c", "gc.auto=0", "commit", "-q", "-m", msg)
	if err != nil {
		return "", fmt.Errorf("git commit failed: %s", strings.TrimSpace(stderr))
	}
	if sha, _, serr := s.run(ctx, repoPath, "rev-parse", "--short", "HEAD"); serr == nil && strings.TrimSpace(sha) != "" {
		return "Committed " + strings.TrimSpace(sha), nil
	}
	return "Committed successfully", nil
}

// HasHEAD reports whether the repository has at least one commit.
func (s *Service) HasHEAD(ctx context.Context, repoPath string) bool {
	_, _, err := s.run(ctx, repoPath, "rev-parse", "--verify", "-q", "HEAD")
	return err == nil
}

// StagedChanges returns the currently staged paths (and whether HEAD exists) quickly
// without scanning the working tree (`git diff --cached --name-status -z` or `git ls-files`).
func (s *Service) StagedChanges(ctx context.Context, repoPath string) ([]FileChange, bool, error) {
	hasHEAD := s.HasHEAD(ctx, repoPath)
	if !hasHEAD {
		out, stderr, err := s.run(ctx, repoPath, "ls-files", "--cached", "-z")
		if err != nil {
			return nil, false, fmt.Errorf("git ls-files failed: %s", strings.TrimSpace(stderr))
		}
		var staged []FileChange
		for _, p := range strings.Split(out, "\x00") {
			if p == "" {
				continue
			}
			staged = append(staged, FileChange{
				Path:   filepath.ToSlash(p),
				Status: "A",
				Staged: true,
			})
		}
		return staged, false, nil
	}

	out, stderr, err := s.run(ctx, repoPath, "diff", "--cached", "--name-status", "-z")
	if err != nil {
		return nil, true, fmt.Errorf("git diff --cached failed: %s", strings.TrimSpace(stderr))
	}
	tokens := strings.Split(out, "\x00")
	var staged []FileChange
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok == "" {
			continue
		}
		status := string(tok[0])
		if (status == "R" || status == "C") && i+2 < len(tokens) {
			orig := filepath.ToSlash(tokens[i+1])
			dst := filepath.ToSlash(tokens[i+2])
			staged = append(staged, FileChange{
				Path:     dst,
				OrigPath: orig,
				Status:   status,
				Staged:   true,
			})
			i += 2
			continue
		}
		if i+1 < len(tokens) {
			p := filepath.ToSlash(tokens[i+1])
			staged = append(staged, FileChange{
				Path:   p,
				Status: status,
				Staged: true,
			})
			i++
		}
	}
	return staged, true, nil
}

// Push pushes current branch to remote origin (setting upstream when requested or missing).
// Uses fast rev-parse checks (~20ms) instead of a full `git status -uall` scan so large repos never time out before pushing.
func (s *Service) Push(ctx context.Context, repoPath string, setUpstream bool) (string, error) {
	branch, _ := s.CurrentBranch(ctx, repoPath)
	hasUpstream := false
	if _, _, uerr := s.run(ctx, repoPath, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); uerr == nil {
		hasUpstream = true
	}
	args := []string{"push"}
	if setUpstream || (!hasUpstream && branch != "" && branch != "HEAD") {
		args = append(args, "-u", "origin", branch)
	}
	pushCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	out, stderr, err := s.run(pushCtx, repoPath, args...)
	if err != nil {
		return "", fmt.Errorf("git push failed: %s", strings.TrimSpace(stderr+out))
	}
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		msg = strings.TrimSpace(out)
	}
	if msg == "" {
		msg = "Pushed successfully"
	}
	return msg, nil
}

// Pull runs git pull --ff-only (with gc.auto=0 to avoid hanging on background repack pipes).
func (s *Service) Pull(ctx context.Context, repoPath string) (string, error) {
	pullCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, stderr, err := s.run(pullCtx, repoPath, "-c", "gc.auto=0", "pull", "--ff-only")
	if err != nil {
		return "", fmt.Errorf("git pull failed: %s", strings.TrimSpace(stderr+out))
	}
	return strings.TrimSpace(out + stderr), nil
}

// Fetch runs git fetch --prune (with gc.auto=0 to avoid hanging on background repack pipes).
func (s *Service) Fetch(ctx context.Context, repoPath string) (string, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, stderr, err := s.run(fetchCtx, repoPath, "-c", "gc.auto=0", "fetch", "--prune")
	if err != nil {
		return "", fmt.Errorf("git fetch failed: %s", strings.TrimSpace(stderr+out))
	}
	return strings.TrimSpace(out + stderr), nil
}

// Branches returns current, local, and remote branches.
func (s *Service) Branches(ctx context.Context, repoPath string) (*BranchInfo, error) {
	info := &BranchInfo{Local: []string{}, Remote: []string{}}
	cur, _, _ := s.run(ctx, repoPath, "rev-parse", "--abbrev-ref", "HEAD")
	info.Current = strings.TrimSpace(cur)

	locOut, _, err := s.run(ctx, repoPath, "for-each-ref", "--format=%(refname:short)", "refs/heads")
	if err == nil {
		for _, line := range strings.Split(locOut, "\n") {
			b := strings.TrimSpace(line)
			if b != "" {
				info.Local = append(info.Local, b)
			}
		}
	}
	remOut, _, err := s.run(ctx, repoPath, "for-each-ref", "--format=%(refname:short)", "refs/remotes")
	if err == nil {
		for _, line := range strings.Split(remOut, "\n") {
			b := strings.TrimSpace(line)
			if b != "" && !strings.HasSuffix(b, "/HEAD") {
				info.Remote = append(info.Remote, b)
			}
		}
	}
	sort.Strings(info.Local)
	sort.Strings(info.Remote)
	return info, nil
}

// Checkout switches to an existing branch or creates a new one.
func (s *Service) Checkout(ctx context.Context, repoPath, branch string, createNew bool) error {
	b := strings.TrimSpace(branch)
	if b == "" {
		return errors.New("branch name is required")
	}
	args := []string{"checkout"}
	if createNew {
		args = append(args, "-b")
	}
	args = append(args, b)
	if _, stderr, err := s.run(ctx, repoPath, args...); err != nil {
		return fmt.Errorf("git checkout failed: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// Init initializes a new Git repository (creating the folder if missing).
func (s *Service) Init(ctx context.Context, repoPath string) error {
	if err := os.MkdirAll(repoPath, 0o755); err != nil {
		return err
	}
	if _, stderr, err := s.run(ctx, repoPath, "init"); err != nil {
		return fmt.Errorf("git init failed: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// Clone clones a remote Git repository into targetDir.
func (s *Service) Clone(ctx context.Context, remoteURL, targetDir string) error {
	if strings.TrimSpace(remoteURL) == "" || strings.TrimSpace(targetDir) == "" {
		return errors.New("remoteUrl and targetDir are required")
	}
	cloneCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	if _, stderr, err := s.run(cloneCtx, "", "clone", remoteURL, targetDir); err != nil {
		return fmt.Errorf("git clone failed: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// ListRemotes parses `git remote -v` into sorted RemoteInfo entries.
func (s *Service) ListRemotes(ctx context.Context, repoPath string) ([]RemoteInfo, error) {
	if _, _, err := s.run(ctx, repoPath, "rev-parse", "--is-inside-work-tree"); err != nil {
		return []RemoteInfo{}, nil
	}
	out, stderr, err := s.run(ctx, repoPath, "remote", "-v")
	if err != nil {
		return nil, fmt.Errorf("git remote failed: %s", strings.TrimSpace(stderr))
	}
	byName := map[string]*RemoteInfo{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name, url := fields[0], fields[1]
		kind := ""
		if len(fields) >= 3 {
			kind = strings.Trim(fields[2], "()")
		}
		info := byName[name]
		if info == nil {
			info = &RemoteInfo{Name: name}
			byName[name] = info
		}
		if kind == "push" {
			info.PushURL = url
		} else {
			info.FetchURL = url
		}
	}
	res := make([]RemoteInfo, 0, len(byName))
	for _, info := range byName {
		if info.FetchURL == "" && info.PushURL != "" {
			info.FetchURL = info.PushURL
		}
		res = append(res, *info)
	}
	sort.Slice(res, func(i, j int) bool {
		if res[i].Name == "origin" {
			return true
		}
		if res[j].Name == "origin" {
			return false
		}
		return res[i].Name < res[j].Name
	})
	return res, nil
}

// SetRemote adds a remote if missing, or updates its URL if it already exists.
func (s *Service) SetRemote(ctx context.Context, repoPath, name, url string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "origin"
	}
	if err := validateRemoteName(name); err != nil {
		return err
	}
	url = strings.TrimSpace(url)
	if url == "" {
		return errors.New("remote URL is required")
	}
	if strings.HasPrefix(url, "-") {
		return errors.New("invalid remote URL")
	}
	_, _, getErr := s.run(ctx, repoPath, "remote", "get-url", "--", name)
	if getErr == nil {
		if _, stderr, err := s.run(ctx, repoPath, "remote", "set-url", name, url); err != nil {
			return fmt.Errorf("git remote set-url failed: %s", strings.TrimSpace(stderr))
		}
		return nil
	}
	if _, stderr, err := s.run(ctx, repoPath, "remote", "add", name, url); err != nil {
		return fmt.Errorf("git remote add failed: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// RemoveRemote deletes a configured Git remote.
func (s *Service) RemoveRemote(ctx context.Context, repoPath, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "origin"
	}
	if err := validateRemoteName(name); err != nil {
		return err
	}
	if _, stderr, err := s.run(ctx, repoPath, "remote", "remove", name); err != nil {
		return fmt.Errorf("git remote remove failed: %s", strings.TrimSpace(stderr))
	}
	return nil
}

func validateRemoteName(name string) error {
	if strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("invalid remote name: %q", name)
	}
	return nil
}

// SuggestCommitMessage builds a deterministic Conventional Commit message from changed SQL paths.
func SuggestCommitMessage(changes []FileChange) string {
	if len(changes) == 0 {
		return "chore(db): update schema objects"
	}
	// Ignore .dbsync.lock in commit summary when other files are present.
	filtered := make([]FileChange, 0, len(changes))
	hasLock := false
	for _, c := range changes {
		if strings.EqualFold(filepath.ToSlash(strings.TrimSpace(c.Path)), ".dbsync.lock") {
			hasLock = true
			continue
		}
		filtered = append(filtered, c)
	}
	if len(filtered) == 0 {
		if hasLock {
			return "chore(db): update .dbsync.lock"
		}
		return "chore(db): update schema objects"
	}
	changes = filtered
	added, modified, deleted := 0, 0, 0
	var labels []string
	for _, c := range changes {
		switch c.Status {
		case "A", "U":
			added++
		case "D":
			deleted++
		default:
			modified++
		}
		if len(labels) < 3 {
			labels = append(labels, shortObjectLabel(c.Path))
		}
	}

	prefix := "chore(db)"
	action := "update"
	if deleted > 0 && added == 0 && modified == 0 {
		prefix = "refactor(db)"
		action = "drop"
	} else if added > 0 && modified == 0 && deleted == 0 {
		prefix = "feat(db)"
		action = "add"
	} else if modified > 0 && added == 0 && deleted == 0 {
		prefix = "feat(db)"
		action = "update"
	}

	summary := strings.Join(labels, ", ")
	if len(changes) > len(labels) {
		summary = fmt.Sprintf("%s (+%d more)", summary, len(changes)-len(labels))
	}
	return fmt.Sprintf("%s: %s %s", prefix, action, summary)
}

func shortObjectLabel(relPath string) string {
	clean := strings.TrimSuffix(filepath.ToSlash(relPath), ".sql")
	parts := strings.Split(clean, "/")
	if len(parts) >= 3 {
		schema := parts[len(parts)-3]
		objType := singularType(parts[len(parts)-2])
		name := parts[len(parts)-1]
		return fmt.Sprintf("%s %s.%s", objType, schema, name)
	}
	return clean
}

func singularType(folder string) string {
	switch folder {
	case "tables":
		return "table"
	case "views":
		return "view"
	case "materialized_views":
		return "matview"
	case "indexes":
		return "index"
	case "triggers":
		return "trigger"
	case "procedures":
		return "procedure"
	case "functions":
		return "function"
	case "packages":
		return "package"
	case "package_bodies":
		return "package body"
	case "sequences":
		return "sequence"
	case "types":
		return "type"
	default:
		return folder
	}
}
