package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ngods/dbsync-dbx/internal/config"
	"github.com/ngods/dbsync-dbx/internal/ddl"
	"github.com/ngods/dbsync-dbx/internal/state"
)

// Large-repo benchmarks (38k objects, the size of the biggest real workspace).
// They only use APIs that are stable across versions so an old and a new test binary
// can be run alternately on the same machine:
//
//	go test -c -o new.exe ./internal/sync
//	new.exe -test.run ^$ -test.bench 38k -test.benchtime 5x -test.count 3
const bench38kObjects = 38000

var bench38kMix = []struct {
	typ   ddl.ObjectType
	share int // percent
}{
	{ddl.TypeTable, 28}, {ddl.TypeProcedure, 27}, {ddl.TypeFunction, 10}, {ddl.TypeIndex, 14},
	{ddl.TypeView, 6}, {ddl.TypeSequence, 10}, {ddl.TypeTrigger, 3}, {ddl.TypeType, 2},
}

func bench38kDDL(typ ddl.ObjectType, name string, rev int) string {
	switch typ {
	case ddl.TypeTable:
		var b strings.Builder
		fmt.Fprintf(&b, "CREATE TABLE app.%s (\n", name)
		for c := 0; c < 24; c++ {
			fmt.Fprintf(&b, "    column_number_%d character varying(%d) DEFAULT 'x'::character varying NOT NULL,\n", c, 10+c+rev)
		}
		fmt.Fprintf(&b, "    CONSTRAINT %s_pk PRIMARY KEY (column_number_0)\n);\n", name)
		return b.String()
	case ddl.TypeProcedure, ddl.TypeFunction:
		return fmt.Sprintf("CREATE OR REPLACE FUNCTION app.%s(a integer)\nAS $$\nBEGIN\n", name) +
			strings.Repeat("    UPDATE app.stock SET qty = qty - 1 WHERE id = a AND status = 'ACTIVE';\n", 45) +
			fmt.Sprintf("    -- rev %d\nEND;\n$$;\n", rev)
	default:
		return fmt.Sprintf("CREATE VIEW app.%s AS\n SELECT a.id, a.name, b.total, %d AS rev\n   FROM app.a a\n     JOIN app.b b ON b.id = a.id\n  WHERE a.status = 1;\n", name, rev)
	}
}

func bench38kObjs(n, rev int) []ddl.SchemaObject {
	out := make([]ddl.SchemaObject, 0, n)
	for _, m := range bench38kMix {
		for i := 0; i < n*m.share/100; i++ {
			name := fmt.Sprintf("%s_%05d", strings.TrimSuffix(string(m.typ), "s"), i)
			sig := ""
			switch m.typ {
			case ddl.TypeProcedure, ddl.TypeFunction:
				sig = "a integer"
			case ddl.TypeTrigger:
				sig = fmt.Sprintf("table_%05d", i)
			}
			out = append(out, buildSchemaObject("db", "app", m.typ, name, sig, bench38kDDL(m.typ, name, rev), fmt.Sprintf("%032x", i*10+rev)))
		}
	}
	return out
}

func bench38kEngine(b *testing.B) (*Engine, config.WorkspaceMapping, config.TeamConfig) {
	b.Helper()
	store, err := state.NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	ws := config.WorkspaceMapping{ID: "bench", Dialect: config.DialectPostgres, RepoPath: b.TempDir(), DefaultDatabase: "db"}
	return NewEngine(store, nil), ws, config.DefaultTeamConfig(config.DialectPostgres)
}

var bench38kSeedOnce = sync.OnceValue(func() []state.TrackedObject {
	cfg := config.DefaultTeamConfig(config.DialectPostgres)
	objs := bench38kObjs(bench38kObjects, 1)
	out := make([]state.TrackedObject, len(objs))
	for i, o := range objs {
		out[i] = state.TrackedObject{
			Key: o.Ref.Key(), Ref: o.Ref, Fingerprint: o.Fingerprint,
			RelativePath: ddl.RelativePath(o.Ref, cfg.BaseDir, false, false, true),
			ContentHash:  ddl.HashDDL(o.DDL), GitBlobSHA1: ddl.GitBlobSHA1(o.DDL),
		}
	}
	return out
})

// bench38kSeed tracks all objects in state without touching the repo on disk.
func bench38kSeed(b *testing.B, e *Engine, ws config.WorkspaceMapping) []state.TrackedObject {
	b.Helper()
	st, err := e.store.LoadState(ws.ID)
	if err != nil {
		b.Fatal(err)
	}
	seed := bench38kSeedOnce()
	for _, o := range seed {
		st.Objects[o.Key] = o
	}
	return seed
}

func bench38kApply(b *testing.B, e *Engine, ws config.WorkspaceMapping, cfg config.TeamConfig, objs []ddl.SchemaObject) {
	b.Helper()
	const chunk = 150 // about one 180 KB bridge payload
	for s := 0; s < len(objs); s += chunk {
		end := min(s+chunk, len(objs))
		if _, err := e.ApplySnapshot(ws, cfg, objs[s:end], false, true, true, true); err != nil {
			b.Fatal(err)
		}
	}
}

// bench38kDrain pauses the timer until the virus scanner has caught up with earlier writes;
// otherwise one iteration pays for the files of the previous one.
func bench38kDrain(b *testing.B) {
	b.StopTimer()
	time.Sleep(2500 * time.Millisecond)
	b.StartTimer()
}

func bench38kFPRows(objs []state.TrackedObject) [][]any {
	rows := make([][]any, len(objs))
	for i, o := range objs {
		rows[i] = []any{o.Ref.Schema, string(o.Ref.Type), o.Ref.Name, o.Ref.Signature, o.Fingerprint}
	}
	return rows
}

// Sync Now with nothing changed: fingerprints -> diff -> finalize.
func Benchmark38kSyncNoChange(b *testing.B) {
	e, ws, cfg := bench38kEngine(b)
	objs := bench38kSeed(b, e, ws)
	rows := bench38kFPRows(objs)
	p := &PostgresPlanner{}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		e.BeginSession(ws.ID, "db")
		e.ResetFingerprintBuffer(ws.ID, "db")
		for s := 0; s < len(rows); s += 1500 {
			fps, err := p.ParseFingerprints("db", QueryResult{StepID: "pg_fp", Rows: rows[s:min(s+1500, len(rows))]})
			if err != nil {
				b.Fatal(err)
			}
			e.PushFingerprints(ws.ID, "db", fps)
		}
		changed, _, err := e.ComputeFingerprintDiff(ws.ID, "db", cfg, true)
		if err != nil || len(changed) != 0 {
			b.Fatalf("changed=%d err=%v", len(changed), err)
		}
		rep, err := e.FinalizeSession(ws, cfg, "db", true)
		if err != nil || len(rep.Deleted) != 0 || rep.SkippedDelete {
			b.Fatalf("finalize: %+v err=%v", rep, err)
		}
	}
}

// Usual delta sync: overwrite 500 files that were written by an earlier sync and have been read
// since, so the virus scanner is done with them. Every iteration uses its own 500 files.
func Benchmark38kSyncOverwriteSettled500(b *testing.B) {
	e, ws, cfg := bench38kEngine(b)
	bench38kSeed(b, e, ws)
	batch := func(n, rev int) []ddl.SchemaObject {
		objs := bench38kObjs(500, rev)
		for i := range objs {
			objs[i].Ref.Name = fmt.Sprintf("old%d_%s", n, objs[i].Ref.Name)
		}
		return objs
	}
	next := make([][]ddl.SchemaObject, b.N)
	for n := range next {
		bench38kApply(b, e, ws, cfg, batch(n, 1))
		next[n] = batch(n, 2)
	}
	for pass := 0; pass < 2; pass++ {
		err := filepath.WalkDir(ws.RepoPath, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				_, err = os.ReadFile(p)
			}
			return err
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		bench38kDrain(b)
		e.BeginSession(ws.ID, "db")
		bench38kApply(b, e, ws, cfg, next[n])
		if _, err := e.FinalizeSession(ws, cfg, "db", false); err != nil {
			b.Fatal(err)
		}
	}
}

// Worst case: overwrite 500 files that were replaced a moment ago (virus scanner still busy).
func Benchmark38kSyncOverwriteFresh500(b *testing.B) {
	e, ws, cfg := bench38kEngine(b)
	bench38kSeed(b, e, ws)
	revs := [][]ddl.SchemaObject{bench38kObjs(500, 1), bench38kObjs(500, 2)}
	bench38kApply(b, e, ws, cfg, revs[0])
	b.ResetTimer()
	for n := 1; n <= b.N; n++ {
		bench38kDrain(b)
		e.BeginSession(ws.ID, "db")
		bench38kApply(b, e, ws, cfg, revs[n%2])
		if _, err := e.FinalizeSession(ws, cfg, "db", false); err != nil {
			b.Fatal(err)
		}
	}
}

// First-time write of 1000 new files on top of 38k tracked objects (initial sync path).
func Benchmark38kSyncCreate1000(b *testing.B) {
	e, ws, cfg := bench38kEngine(b)
	bench38kSeed(b, e, ws)
	batches := make([][]ddl.SchemaObject, b.N)
	for n := range batches {
		batches[n] = bench38kObjs(1000, 1)
		for i := range batches[n] {
			batches[n][i].Ref.Name = fmt.Sprintf("new%d_%s", n, batches[n][i].Ref.Name)
		}
	}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		bench38kDrain(b)
		e.BeginSession(ws.ID, "db")
		bench38kApply(b, e, ws, cfg, batches[n])
		if _, err := e.FinalizeSession(ws, cfg, "db", false); err != nil {
			b.Fatal(err)
		}
	}
}

// Pure CPU cost of normalization: 3800 objects, a tenth of the 38k workload.
func Benchmark38kNormalizeTenth(b *testing.B) {
	objs := bench38kObjs(bench38kObjects/10, 1)
	for _, d := range []string{config.DialectPostgres, config.DialectOracle} {
		cfg := config.DefaultTeamConfig(d)
		b.Run(d, func(b *testing.B) {
			for n := 0; n < b.N; n++ {
				for _, o := range objs {
					ddl.NormalizeDDL(o.DDL, d, o.Ref.Type, cfg.Normalization)
				}
			}
		})
	}
}
