package vindex

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/signalridge/armari/migrations"
	_ "modernc.org/sqlite"
)

func buildBenchIndex(n, dim int) (*Flat, []int8, *Bitmap, *Bitmap) {
	rng := rand.New(rand.NewSource(12345))
	idx := NewFlat(dim)
	idx.ids = make([]int64, n)
	idx.vecs = make([]int8, n*dim)
	idx.slotByID = make(map[int64]int, n)

	denseAllow := NewBitmap()
	sparseAllow := NewBitmap()

	for i := 0; i < n; i++ {
		id := int64(i + 1)
		idx.ids[i] = id
		idx.slotByID[id] = i
		off := i * dim
		for d := 0; d < dim; d++ {
			idx.vecs[off+d] = int8(rng.Intn(255) - 127)
		}
		if i%2 == 0 {
			denseAllow.Add(id)
		}
		if i%(n/1000) == 0 {
			sparseAllow.Add(id)
		}
	}

	query := make([]int8, dim)
	for d := range query {
		query[d] = int8(rng.Intn(255) - 127)
	}
	return idx, query, denseAllow, sparseAllow
}

func benchmarkFlatSearch(b *testing.B, n, dim, k int, filterMode string) {
	idx, query, denseAllow, sparseAllow := buildBenchIndex(n, dim)
	var allow *Bitmap
	switch filterMode {
	case "dense50":
		allow = denseAllow
	case "sparse1k":
		allow = sparseAllow
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hits, err := idx.Search(query, k, allow)
		if err != nil {
			b.Fatal(err)
		}
		if len(hits) == 0 {
			b.Fatal("unexpected empty hits")
		}
	}
	b.StopTimer()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	b.ReportMetric(float64(m.HeapAlloc)/(1024*1024), "heap_MB")
}

// BenchmarkFlatMemoryFootprint measures retained live heap memory for 100k and 500k
// 256-dim Flat indices when run with -bench.
func BenchmarkFlatMemoryFootprint(b *testing.B) {
	for _, n := range []int{100_000, 500_000} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			var deltaMB float64
			for i := 0; i < b.N; i++ {
				runtime.GC()
				var before runtime.MemStats
				runtime.ReadMemStats(&before)

				idx := NewFlat(256)
				idx.ids = make([]int64, n)
				idx.vecs = make([]int8, n*256)
				idx.slotByID = make(map[int64]int, n)
				for j := 0; j < n; j++ {
					id := int64(j + 1)
					idx.ids[j] = id
					idx.slotByID[id] = j
				}

				runtime.GC()
				var after runtime.MemStats
				runtime.ReadMemStats(&after)
				runtime.KeepAlive(idx)

				if after.HeapAlloc > before.HeapAlloc {
					deltaMB = float64(after.HeapAlloc-before.HeapAlloc) / (1024 * 1024)
				}
			}
			b.ReportMetric(deltaMB, "live_MB")
		})
	}
}

func BenchmarkFlatSearch100k_256d_Unfiltered(b *testing.B) {
	benchmarkFlatSearch(b, 100_000, 256, 200, "none")
}

func BenchmarkFlatSearch100k_256d_Dense50pct(b *testing.B) {
	benchmarkFlatSearch(b, 100_000, 256, 200, "dense50")
}

func BenchmarkFlatSearch100k_256d_Sparse1k(b *testing.B) {
	benchmarkFlatSearch(b, 100_000, 256, 200, "sparse1k")
}

func BenchmarkFlatSearch500k_256d_Unfiltered(b *testing.B) {
	benchmarkFlatSearch(b, 500_000, 256, 200, "none")
}

func BenchmarkFlatSearch500k_256d_Dense50pct(b *testing.B) {
	benchmarkFlatSearch(b, 500_000, 256, 200, "dense50")
}

func BenchmarkFlatSearch500k_256d_Sparse1k(b *testing.B) {
	benchmarkFlatSearch(b, 500_000, 256, 200, "sparse1k")
}

func BenchmarkSQLiteLoad156k_256d(b *testing.B) {
	benchmarkSQLiteLoad(b, 156_000, 256)
}

func BenchmarkSQLiteLoad400k_256d(b *testing.B) {
	benchmarkSQLiteLoad(b, 400_000, 256)
}

func benchmarkSQLiteLoad(b *testing.B, n, dim int) {
	const modelID = "ollama/qwen3-embedding:0.6b#d=256"

	dbPath := filepath.Join(b.TempDir(), "bench.db")
	db, err := openBenchSQLite(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()

	if err := seedBenchSQLite(db, modelID, n, dim); err != nil {
		b.Fatal(err)
	}

	src := NewSQLSource(db)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := NewFlat(dim)
		start := time.Now()
		if err := idx.Load(ctx, src, modelID); err != nil {
			b.Fatal(err)
		}
		if idx.Len() != n {
			b.Fatalf("loaded %d, want %d", idx.Len(), n)
		}
		b.ReportMetric(float64(time.Since(start).Milliseconds()), "load_ms")
	}
}

func BenchmarkEnsureLoadedAndSearch(b *testing.B) {
	const (
		n       = 1_000
		dim     = 4
		modelID = "ollama/qwen3-embedding:0.6b#d=4"
	)

	dbPath := filepath.Join(b.TempDir(), "bench_loaded.db")
	db, err := openBenchSQLite(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()

	if err := seedBenchSQLite(db, modelID, n, dim); err != nil {
		b.Fatal(err)
	}

	src := NewSQLSource(db)
	ctx := context.Background()
	idx := NewFlat(dim)
	if err := idx.EnsureLoaded(ctx, src, modelID); err != nil {
		b.Fatal(err)
	}

	query := []int8{10, 0, 0, 0}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := idx.EnsureLoaded(ctx, src, modelID); err != nil {
			b.Fatal(err)
		}
		if _, err := idx.Search(query, 10, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func openBenchSQLite(dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	for _, pragma := range []string{
		`PRAGMA journal_mode=WAL;`,
		`PRAGMA foreign_keys=ON;`,
		`PRAGMA busy_timeout=5000;`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return db, nil
}

func seedBenchSQLite(db *sql.DB, modelID string, n, dim int) error {
	for _, migFile := range []string{"0001_init.sql", "0002_paper_index.sql"} {
		schemaSQL, err := migrations.FS.ReadFile(migFile)
		if err != nil {
			return err
		}
		if _, err := db.Exec(string(schemaSQL)); err != nil {
			return fmt.Errorf("apply %s: %w", migFile, err)
		}
	}
	now := time.Now().UnixMilli()
	if _, err := db.Exec(
		`INSERT INTO embedding_models (id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction, active)
		 VALUES (?, 'ollama', 'qwen3-embedding:0.6b', 1024, ?, 1, 'int8', '', 1)`,
		modelID, dim,
	); err != nil {
		return err
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	paperStmt, err := tx.Prepare(`INSERT INTO papers (id, seq, title, added_at, updated_at) VALUES (?, ?, 'Bench Paper', ?, ?)`)
	if err != nil {
		return err
	}
	defer paperStmt.Close()

	embStmt, err := tx.Prepare(`INSERT INTO paper_embeddings (paper_id, model_id, input_hash, vec, updated_at) VALUES (?, ?, 'h', ?, ?)`)
	if err != nil {
		return err
	}
	defer embStmt.Close()

	rng := rand.New(rand.NewSource(7))
	vec := make([]byte, dim)
	for i := 1; i <= n; i++ {
		pid := fmt.Sprintf("bench-paper-%06d", i)
		if _, err := paperStmt.Exec(pid, i, now, now); err != nil {
			return err
		}
		for d := 0; d < dim; d++ {
			vec[d] = byte(int8(rng.Intn(255) - 127))
		}
		if _, err := embStmt.Exec(pid, modelID, vec, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
