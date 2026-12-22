package fuzzy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFuzzyMultiTokenAndPositions(t *testing.T) {
	idx := NewIndex()
	idx.Replace([]Item{
		{Key: "1", Path: "hr/procedures/sp_promote_emp.sql", Schema: "hr", Type: "procedures", Name: "sp_promote_emp"},
		{Key: "2", Path: "hr/package_bodies/emp_pkg.sql", Schema: "hr", Type: "package_bodies", Name: "emp_pkg"},
		{Key: "3", Path: "public/tables/orders.sql", Schema: "public", Type: "tables", Name: "orders"},
	})

	matches := idx.Search("hr pro emp", 10)
	if len(matches) != 1 || matches[0].Item.Path != "hr/procedures/sp_promote_emp.sql" {
		t.Fatalf("unexpected fuzzy matches: %+v", matches)
	}
	if len(matches[0].Positions) == 0 {
		t.Fatalf("expected highlight positions")
	}
}

func TestFuzzySpeed10kObjects(t *testing.T) {
	items := make([]Item, 10000)
	for i := range items {
		items[i] = Item{
			Key:    fmt.Sprintf("k-%d", i),
			Path:   fmt.Sprintf("schema_%d/procedures/sp_process_order_batch_%d.sql", i%20, i),
			Schema: fmt.Sprintf("schema_%d", i%20),
			Type:   "procedures",
			Name:   fmt.Sprintf("sp_process_order_batch_%d", i),
		}
	}
	idx := NewIndex()
	idx.Replace(items)

	start := time.Now()
	res := idx.Search("s5 proc ord 425", 20)
	elapsed := time.Since(start)
	if len(res) == 0 {
		t.Fatalf("expected matches from 10k items")
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("fuzzy search too slow on 10k items: %v", elapsed)
	}
}

func TestSearchContent(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "hr", "procedures")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "sp_calc.sql"), []byte("CREATE PROCEDURE sp_calc AS\n  SELECT total_amount FROM billing_invoices;\nEND;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hits, truncated, err := SearchContent(context.Background(), dir, "billing_invoices", 50)
	if err != nil {
		t.Fatalf("SearchContent failed: %v", err)
	}
	if truncated || len(hits) != 1 {
		t.Fatalf("unexpected hits=%+v truncated=%v", hits, truncated)
	}
	if hits[0].LineNumber != 2 || hits[0].Path != "hr/procedures/sp_calc.sql" {
		t.Fatalf("unexpected hit: %+v", hits[0])
	}
}
