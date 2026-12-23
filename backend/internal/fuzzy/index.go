package fuzzy

import (
	"bufio"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// Item represents a searchable database object / local SQL file.
type Item struct {
	Key      string `json:"key"`
	Path     string `json:"path"`     // Git-relative forward-slash path
	Schema   string `json:"schema"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Database string `json:"database,omitempty"`
	lowerAll string // precomputed lowercase haystack for zero-alloc search
}

// Match holds a scored fuzzy result with matched rune indices in Path.
type Match struct {
	Item      Item  `json:"item"`
	Score     int   `json:"score"`
	Positions []int `json:"positions,omitempty"`
}

// ContentHit holds a match from parallel SQL content search.
type ContentHit struct {
	Path       string `json:"path"`
	LineNumber int    `json:"lineNumber"`
	Line       string `json:"line"`
}

// Index is a thread-safe in-memory fuzzy search index (sub-5ms for 10k+ items).
type Index struct {
	mu    sync.RWMutex
	items []Item
}

func NewIndex() *Index {
	return &Index{}
}

// Replace atomically swaps the indexed items.
func (idx *Index) Replace(items []Item) {
	cp := make([]Item, len(items))
	for i, it := range items {
		it.lowerAll = strings.ToLower(it.Path)
		cp[i] = it
	}
	idx.mu.Lock()
	idx.items = cp
	idx.mu.Unlock()
}

// Size returns the number of indexed items.
func (idx *Index) Size() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.items)
}

// TypeCounts returns counts per object type in the index.
func (idx *Index) TypeCounts() map[string]int {
	idx.mu.RLock()
	items := idx.items
	idx.mu.RUnlock()
	counts := make(map[string]int, 12)
	for _, it := range items {
		counts[it.Type]++
	}
	return counts
}

// Search performs multi-token fzf-style subsequence fuzzy matching.
// Example: "hr pro emp" matches "hr/procedures/sp_promote_emp.sql".
func (idx *Index) Search(query string, limit int) []Match {
	return idx.SearchFiltered(query, "", limit)
}

// SearchFiltered performs multi-token fuzzy matching optionally scoped to a single object type.
func (idx *Index) SearchFiltered(query string, typeFilter string, limit int) []Match {
	if limit <= 0 {
		limit = 50
	}
	tf := strings.ToLower(strings.TrimSpace(typeFilter))
	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(query)))

	idx.mu.RLock()
	items := idx.items
	idx.mu.RUnlock()

	if len(tokens) == 0 {
		out := make([]Match, 0, min(len(items), limit))
		for _, it := range items {
			if tf != "" && strings.ToLower(it.Type) != tf {
				continue
			}
			out = append(out, Match{Item: it, Score: 0})
			if len(out) >= limit {
				break
			}
		}
		return out
	}

	results := make([]Match, 0, min(len(items), limit*4))
	for _, it := range items {
		if tf != "" && strings.ToLower(it.Type) != tf {
			continue
		}
		score, positions, ok := scoreTokens(it.lowerAll, tokens)
		if !ok {
			continue
		}
		// Prefer shorter paths slightly on tie.
		score -= len(it.lowerAll) / 8
		results = append(results, Match{
			Item:      it,
			Score:     score,
			Positions: positions,
		})
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		return results[i].Item.Path < results[j].Item.Path
	})
	if len(results) > limit {
		results = results[:limit]
	}
	return results
}

func scoreTokens(text string, tokens []string) (int, []int, bool) {
	total := 0
	var allPos []int
	seen := map[int]struct{}{}
	for _, tok := range tokens {
		s, pos, ok := scoreSingle(text, tok)
		if !ok {
			return 0, nil, false
		}
		total += s
		for _, p := range pos {
			if _, exists := seen[p]; !exists {
				seen[p] = struct{}{}
				allPos = append(allPos, p)
			}
		}
	}
	sort.Ints(allPos)
	return total, allPos, true
}

func scoreSingle(text string, pattern string) (int, []int, bool) {
	if pattern == "" {
		return 0, nil, true
	}
	// Exact substring fast-bonus path (still collects positions cleanly).
	if subIdx := strings.Index(text, pattern); subIdx >= 0 {
		pos := make([]int, len(pattern))
		for i := range pattern {
			pos[i] = subIdx + i
		}
		bonus := 40 + len(pattern)*10
		if subIdx == 0 || isBoundary(text[subIdx-1]) {
			bonus += 20
		}
		return bonus, pos, true
	}

	// Subsequence fuzzy match.
	pos := make([]int, 0, len(pattern))
	score := 0
	prev := -1
	pi := 0
	for ti := 0; ti < len(text) && pi < len(pattern); ti++ {
		if text[ti] != pattern[pi] {
			continue
		}
		pos = append(pos, ti)
		score += 10
		if prev >= 0 && ti == prev+1 {
			score += 15 // consecutive bonus
		}
		if ti == 0 || isBoundary(text[ti-1]) {
			score += 12 // word/path boundary bonus
		}
		prev = ti
		pi++
	}
	if pi != len(pattern) {
		return 0, nil, false
	}
	return score, pos, true
}

func isBoundary(b byte) bool {
	return b == '/' || b == '_' || b == '-' || b == '.' || b == ' '
}

// SearchContent scans .sql files under rootDir in parallel for a case-insensitive substring.
func SearchContent(ctx context.Context, rootDir string, query string, maxHits int) ([]ContentHit, bool, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return []ContentHit{}, false, nil
	}
	if maxHits <= 0 {
		maxHits = 200
	}

	var files []string
	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.EqualFold(filepath.Ext(d.Name()), ".sql") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}

	workers := runtime.NumCPU()
	if workers < 2 {
		workers = 2
	}
	if workers > 8 {
		workers = 8
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan string, workers*4)
	var mu sync.Mutex
	var hits []ContentHit
	truncated := false

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for fpath := range jobs {
				if ctx.Err() != nil {
					return
				}
				fileHits := scanFile(fpath, rootDir, q, maxHits)
				if len(fileHits) == 0 {
					continue
				}
				mu.Lock()
				for _, h := range fileHits {
					if len(hits) >= maxHits {
						truncated = true
						cancel()
						break
					}
					hits = append(hits, h)
				}
				mu.Unlock()
			}
		}()
	}

sendLoop:
	for _, f := range files {
		select {
		case <-ctx.Done():
			break sendLoop
		case jobs <- f:
		}
	}
	close(jobs)
	wg.Wait()

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Path != hits[j].Path {
			return hits[i].Path < hits[j].Path
		}
		return hits[i].LineNumber < hits[j].LineNumber
	})
	return hits, truncated, nil
}

func scanFile(fpath, rootDir, lowerQuery string, maxPerFile int) []ContentHit {
	f, err := os.Open(fpath)
	if err != nil {
		return nil
	}
	defer f.Close()

	rel, err := filepath.Rel(rootDir, fpath)
	if err != nil {
		rel = fpath
	}
	rel = filepath.ToSlash(rel)

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 32*1024), 1024*1024)
	lineNo := 0
	var out []ContentHit
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if strings.Contains(strings.ToLower(line), lowerQuery) {
			trimmed := strings.TrimSpace(line)
			if len(trimmed) > 220 {
				trimmed = trimmed[:220] + "…"
			}
			out = append(out, ContentHit{
				Path:       rel,
				LineNumber: lineNo,
				Line:       trimmed,
			})
			if len(out) >= maxPerFile {
				break
			}
		}
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
