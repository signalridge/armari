package vindex

import (
	"context"
	"database/sql"
	"errors"
	"math/rand"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/signalridge/armari/migrations"
	_ "modernc.org/sqlite"
)

var _ VectorIndex = (*Flat)(nil)

func TestFlatBasicAndFilterSemantics(t *testing.T) {
	idx := NewFlat(3)

	// Empty index returns empty.
	hits, err := idx.Search([]int8{1, 0, 0}, 5, nil)
	if err != nil {
		t.Fatalf("Search on empty index: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected 0 hits on empty index, got %d", len(hits))
	}

	if err := idx.Upsert(10, []int8{10, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Upsert(20, []int8{8, 6, 0}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Upsert(30, []int8{10, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Upsert(5, []int8{-10, 5, 0}); err != nil {
		t.Fatal(err)
	}

	// nil allow -> search all, deterministic tie break (10 before 30).
	hits, err = idx.Search([]int8{10, 0, 0}, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 {
		t.Fatalf("got %d hits, want 3", len(hits))
	}
	wantIDs := []int64{10, 30, 20}
	wantScores := []float64{100, 100, 80}
	for i := range hits {
		if hits[i].ID != wantIDs[i] || hits[i].Score != wantScores[i] {
			t.Fatalf("hit[%d] = %+v, want ID=%d Score=%v", i, hits[i], wantIDs[i], wantScores[i])
		}
	}

	// Non-nil empty allow -> must return empty immediately.
	hits, err = idx.Search([]int8{10, 0, 0}, 5, NewBitmap())
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected 0 hits for empty allow bitmap, got %v", hits)
	}

	// Non-empty allow -> only matching IDs.
	hits, err = idx.Search([]int8{10, 0, 0}, 5, NewBitmap(20, 5, 999))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != 20 || hits[1].ID != 5 {
		t.Fatalf("filtered hits = %+v, want [20, 5]", hits)
	}

	// Overwrite existing ID.
	if err := idx.Upsert(20, []int8{12, 0, 0}); err != nil {
		t.Fatal(err)
	}
	hits, err = idx.Search([]int8{10, 0, 0}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != 20 || hits[0].Score != 120 {
		t.Fatalf("after update top hit = %+v, want ID=20 Score=120", hits)
	}

	// Delete middle element (swap-with-last) and absent element.
	if err := idx.Delete(10); err != nil {
		t.Fatal(err)
	}
	if err := idx.Delete(9999); err != nil {
		t.Fatal(err)
	}
	if idx.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", idx.Len())
	}
	hits, err = idx.Search([]int8{10, 0, 0}, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 || hits[0].ID != 20 || hits[1].ID != 30 || hits[2].ID != 5 {
		t.Fatalf("after delete hits = %+v, want [20, 30, 5]", hits)
	}
}

func TestFlatErrors(t *testing.T) {
	idx := NewFlat(4)
	if err := idx.Upsert(-1, []int8{1, 2, 3, 4}); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("Upsert(-1) err = %v, want ErrInvalidID", err)
	}
	if err := idx.Upsert(1, nil); !errors.Is(err, ErrEmptyVector) {
		t.Fatalf("Upsert(empty) err = %v, want ErrEmptyVector", err)
	}
	if err := idx.Upsert(1, []int8{1, 2}); !errors.Is(err, ErrDimMismatch) {
		t.Fatalf("Upsert(wrong dim) err = %v, want ErrDimMismatch", err)
	}
	if err := idx.Upsert(1, []int8{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Search([]int8{1, 2}, 5, nil); !errors.Is(err, ErrDimMismatch) {
		t.Fatalf("Search(wrong dim) err = %v, want ErrDimMismatch", err)
	}
}

func TestFlatParallelMatchesOracle(t *testing.T) {
	const (
		n   = 12000 // > minParallelItems
		dim = 64
		k   = 50
	)
	rng := rand.New(rand.NewSource(42))
	idx := NewFlat(dim)
	vecs := make(map[int64][]int8, n)
	allow := NewBitmap()

	for i := int64(1); i <= n; i++ {
		v := make([]int8, dim)
		for d := range v {
			v[d] = int8(rng.Intn(255) - 127)
		}
		vecs[i] = v
		if err := idx.Upsert(i, v); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			allow.Add(i)
		}
	}

	query := make([]int8, dim)
	for d := range query {
		query[d] = int8(rng.Intn(255) - 127)
	}

	// Single-threaded brute-force oracle for unfiltered and filtered queries.
	oracle := func(filter *Bitmap) []Hit {
		var h hitMinHeap
		for id, v := range vecs {
			if filter != nil && !filter.Contains(id) {
				continue
			}
			var dot int64
			for d := 0; d < dim; d++ {
				dot += int64(query[d]) * int64(v[d])
			}
			h.pushTopK(Hit{ID: id, Score: float64(dot)}, k)
		}
		return drainSortedDesc(h)
	}

	for _, tc := range []struct {
		name  string
		allow *Bitmap
	}{
		{name: "unfiltered", allow: nil},
		{name: "dense_filter", allow: allow},
		{name: "sparse_filter", allow: NewBitmap(3, 99, 1500, 7777, 11999)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := idx.Search(query, k, tc.allow)
			if err != nil {
				t.Fatal(err)
			}
			want := oracle(tc.allow)
			if len(got) != len(want) {
				t.Fatalf("len(got) = %d, want %d", len(got), len(want))
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("hit[%d] = %+v, want %+v", i, got[i], want[i])
				}
			}
		})
	}
}

func TestFlatConcurrency(t *testing.T) {
	idx := NewFlat(16)
	for i := int64(1); i <= 200; i++ {
		v := make([]int8, 16)
		v[0] = int8(i % 100)
		if err := idx.Upsert(i, v); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	query := make([]int8, 16)
	query[0] = 10

	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if _, err := idx.Search(query, 10, nil); err != nil {
					t.Errorf("concurrent Search error: %v", err)
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(1); i <= 100; i++ {
			v := make([]int8, 16)
			v[0] = int8(i % 50)
			if err := idx.Upsert(200+i, v); err != nil {
				t.Errorf("concurrent Upsert error: %v", err)
			}
			if i%5 == 0 {
				if err := idx.Delete(i); err != nil {
					t.Errorf("concurrent Delete error: %v", err)
				}
			}
		}
	}()

	wg.Wait()
}

func openTestSQLite(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	for _, pragma := range []string{
		`PRAGMA journal_mode=WAL;`,
		`PRAGMA foreign_keys=ON;`,
		`PRAGMA busy_timeout=5000;`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			t.Fatalf("exec %s: %v", pragma, err)
		}
	}
	return db
}

func initTestDB(t *testing.T) (dbPath string, writer *sql.DB, reader *sql.DB, paperID string) {
	t.Helper()
	dbPath = filepath.Join(t.TempDir(), "armari.db")
	writer = openTestSQLite(t, dbPath)

	for _, name := range []string{"0001_init.sql", "0002_paper_index.sql"} {
		schemaSQL, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := writer.Exec(string(schemaSQL)); err != nil {
			t.Fatalf("apply migration %s: %v", name, err)
		}
	}

	reader = openTestSQLite(t, dbPath)

	paperID = insertPaper(t, writer, 1, "Test Paper 1", false)
	return dbPath, writer, reader, paperID
}

func insertPaper(t *testing.T, db *sql.DB, seq int64, title string, deleted bool) string {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	var delAt any
	if deleted {
		delAt = now
	}
	if _, err := db.Exec(
		`INSERT INTO papers (id, seq, title, added_at, updated_at, deleted_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id.String(), seq, title, now, now, delAt,
	); err != nil {
		t.Fatalf("insert paper seq=%d: %v", seq, err)
	}
	return id.String()
}

func insertModel(t *testing.T, db *sql.DB, modelID string, dim int) {
	t.Helper()
	if _, err := db.Exec(
		`INSERT INTO embedding_models (id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction, active)
		 VALUES (?, 'ollama', 'qwen3-embedding:0.6b', 1024, ?, 1, 'int8', '', 1)`,
		modelID, dim,
	); err != nil {
		t.Fatalf("insert embedding_model: %v", err)
	}
}

func upsertEmbeddingTx(t *testing.T, db *sql.DB, paperID, modelID string, vec []int8) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := UpsertPaperEmbedding(context.Background(), tx, paperID, modelID, "hash", vec, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

type countingSource struct {
	inner Source
	scans int
}

func (c *countingSource) ScanAll(ctx context.Context, modelID string, fn func(paperSeq int64, vec []int8) error) error {
	c.scans++
	return c.inner.ScanAll(ctx, modelID, fn)
}

func TestFlatSQLiteEnsureLoadedAndInProcessMutations(t *testing.T) {
	ctx := context.Background()
	_, writer, reader, p1 := initTestDB(t)
	p2 := insertPaper(t, writer, 2, "Test Paper 2", false)
	p3 := insertPaper(t, writer, 3, "Test Paper 3", false)
	pDeleted := insertPaper(t, writer, 4, "Deleted Paper", true)
	_ = p3

	const modelA = "ollama/qwen3-embedding:0.6b#d=4"
	const modelB = "ollama/other-model#d=4"
	insertModel(t, writer, modelA, 4)
	insertModel(t, writer, modelB, 4)

	upsertEmbeddingTx(t, writer, p1, modelA, []int8{10, 0, 0, 0})
	upsertEmbeddingTx(t, writer, p2, modelA, []int8{5, 0, 0, 0})
	upsertEmbeddingTx(t, writer, pDeleted, modelA, []int8{120, 0, 0, 0})
	// Hard-deleting a paper cascades its paper_embeddings row via FK ON DELETE CASCADE.
	if _, err := writer.Exec(`DELETE FROM papers WHERE id = ?`, pDeleted); err != nil {
		t.Fatal(err)
	}
	upsertEmbeddingTx(t, writer, p1, modelB, []int8{127, 0, 0, 0})

	src := &countingSource{inner: NewSQLSource(reader)}
	idx := NewFlat(4)
	if err := idx.EnsureLoaded(ctx, src, modelA); err != nil {
		t.Fatalf("initial EnsureLoaded: %v", err)
	}
	if idx.Len() != 2 || idx.LoadedModel() != modelA || src.scans != 1 {
		t.Fatalf("initial load: len=%d model=%q scans=%d, want 2/%q/1", idx.Len(), idx.LoadedModel(), src.scans, modelA)
	}

	// Second EnsureLoaded for the same model must perform zero SQL scans.
	if err := idx.EnsureLoaded(ctx, src, modelA); err != nil {
		t.Fatalf("repeat EnsureLoaded: %v", err)
	}
	if src.scans != 1 {
		t.Fatalf("EnsureLoaded polled SQLite again: scans=%d, want 1", src.scans)
	}

	// Resident daemon updates the in-memory index directly by paper.seq on mutation.
	if err := idx.UpsertForModel(modelA, 3, []int8{20, 0, 0, 0}); err != nil {
		t.Fatalf("UpsertForModel seq=3: %v", err)
	}
	if err := idx.UpsertForModel(modelA, 2, []int8{30, 0, 0, 0}); err != nil {
		t.Fatalf("UpsertForModel seq=2: %v", err)
	}
	// Upsert for a non-loaded model is a no-op.
	if err := idx.UpsertForModel(modelB, 1, []int8{100, 0, 0, 0}); err != nil {
		t.Fatalf("UpsertForModel other model: %v", err)
	}
	idx.DeleteBatch([]int64{1})

	hits, err := idx.Search([]int8{10, 0, 0, 0}, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != 2 || hits[0].Score != 300 || hits[1].ID != 3 || hits[1].Score != 200 {
		t.Fatalf("post-mutation hits = %+v, want [seq=2(300), seq=3(200)]", hits)
	}

	// Reset unloads the index so the next EnsureLoaded scans SQLite again.
	idx.Reset()
	if idx.LoadedModel() != "" || idx.Len() != 0 {
		t.Fatalf("after Reset: model=%q len=%d, want \"\"/0", idx.LoadedModel(), idx.Len())
	}
	if err := idx.EnsureLoaded(ctx, src, modelA); err != nil {
		t.Fatalf("EnsureLoaded after Reset: %v", err)
	}
	if src.scans != 2 || idx.Len() != 2 {
		t.Fatalf("after Reset reload: scans=%d len=%d, want 2/2", src.scans, idx.Len())
	}
}

func TestStorePaperEmbeddingHelpers(t *testing.T) {
	ctx := context.Background()
	_, writer, reader, p1 := initTestDB(t)
	p2 := insertPaper(t, writer, 2, "Test Paper 2", false)

	const modelA = "ollama/qwen3-embedding:0.6b#d=4"
	const modelB = "ollama/other#d=4"
	insertModel(t, writer, modelA, 4)
	insertModel(t, writer, modelB, 4)

	upsertEmbeddingTx(t, writer, p1, modelA, []int8{1, 0, 0, 0})
	upsertEmbeddingTx(t, writer, p1, modelB, []int8{2, 0, 0, 0})
	upsertEmbeddingTx(t, writer, p2, modelA, []int8{3, 0, 0, 0})
	upsertEmbeddingTx(t, writer, p2, modelB, []int8{4, 0, 0, 0})

	// Delete single (paper_id, model_id).
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeletePaperEmbedding(ctx, tx, p1, modelA); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	src := NewSQLSource(reader)
	idxA := NewFlat(4)
	if err := idxA.Load(ctx, src, modelA); err != nil {
		t.Fatal(err)
	}
	if idxA.Len() != 1 {
		t.Fatalf("idxA.Len() = %d, want 1", idxA.Len())
	}

	// DeleteEmbeddingsByPaper removes remaining rows for p2.
	tx, err = writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteEmbeddingsByPaper(ctx, tx, p2); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// DeleteEmbeddingsByModel removes remaining modelB rows.
	tx, err = writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteEmbeddingsByModel(ctx, tx, modelB); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var rem int
	if err := reader.QueryRowContext(ctx, `SELECT count(*) FROM paper_embeddings`).Scan(&rem); err != nil {
		t.Fatal(err)
	}
	if rem != 0 {
		t.Fatalf("remaining paper_embeddings = %d, want 0", rem)
	}
	if err := UpsertPaperEmbedding(ctx, nil, p1, modelA, "h", []int8{1, 0, 0, 0}, 1); err == nil {
		t.Fatal("expected error for nil tx")
	}
	if err := DeletePaperEmbedding(ctx, nil, p1, modelA); err == nil {
		t.Fatal("expected error for nil tx")
	}
}

func TestFlatRebuildAndSwitchOnModelVersionAndDimChange(t *testing.T) {
	ctx := context.Background()
	_, writer, reader, p1 := initTestDB(t)
	p2 := insertPaper(t, writer, 2, "Test Paper 2", false)

	const modelV1 = "ollama/qwen3-embedding:0.6b#d=4&q=int8&i=deadbeef1234&v=sha256%3A1111"
	const modelV2 = "ollama/qwen3-embedding:0.6b#d=2&q=int8&i=deadbeef1234&v=sha256%3A2222"
	insertModel(t, writer, modelV1, 4)
	insertModel(t, writer, modelV2, 2)

	// Old version vectors (dim=4): p1(seq=1) aligns with [1,0,0,0].
	upsertEmbeddingTx(t, writer, p1, modelV1, []int8{100, 0, 0, 0})
	upsertEmbeddingTx(t, writer, p2, modelV1, []int8{10, 0, 0, 0})

	// New version vectors (dim=2): p2(seq=2) aligns with [1,0] instead.
	upsertEmbeddingTx(t, writer, p1, modelV2, []int8{5, 0})
	upsertEmbeddingTx(t, writer, p2, modelV2, []int8{120, 0})

	src := NewSQLSource(reader)
	idx := NewFlat(0)
	if err := idx.EnsureLoaded(ctx, src, modelV1); err != nil {
		t.Fatalf("EnsureLoaded v1: %v", err)
	}
	hits, err := idx.Search([]int8{10, 0, 0, 0}, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != 1 {
		t.Fatalf("v1 top hit = %+v, want seq=1 first", hits)
	}

	// Switching to v2 triggers full reload with new dimension and uses v2 vectors.
	if err := idx.EnsureLoaded(ctx, src, modelV2); err != nil {
		t.Fatalf("EnsureLoaded v2: %v", err)
	}
	if idx.ModelID() != modelV2 || idx.Dim() != 2 {
		t.Fatalf("ModelID=%q Dim=%d, want %q / 2", idx.ModelID(), idx.Dim(), modelV2)
	}
	hits, err = idx.Search([]int8{10, 0}, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != 2 || hits[0].Score != 1200 {
		t.Fatalf("v2 hits = %+v, want seq=2 with score 1200 first", hits)
	}
}

type blockingSource struct {
	items   map[int64][]int8
	entered chan struct{}
	release chan struct{}
}

func (s *blockingSource) ScanAll(_ context.Context, _ string, fn func(chunkID int64, vec []int8) error) error {
	for id, vec := range s.items {
		if err := fn(id, append([]int8(nil), vec...)); err != nil {
			return err
		}
	}
	close(s.entered)
	<-s.release
	return nil
}

func TestFlatLoadPreservesConcurrentUpsertAndDelete(t *testing.T) {
	ctx := context.Background()
	const modelID = "test-model"
	idx := NewFlat(0)

	// Case 1: Initial EnsureLoaded while concurrent UpsertForModel + DeleteBatch happen mid-scan.
	src1 := &blockingSource{
		items:   map[int64][]int8{1: {10, 0}},
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	done1 := make(chan error, 1)
	go func() {
		done1 <- idx.EnsureLoaded(ctx, src1, modelID)
	}()
	<-src1.entered

	if err := idx.UpsertForModel(modelID, 2, []int8{50, 0}); err != nil {
		t.Fatal(err)
	}
	if err := idx.UpsertForModel(modelID, 3, []int8{60, 0}); err != nil {
		t.Fatal(err)
	}
	idx.DeleteBatch([]int64{1, 3})
	close(src1.release)
	if err := <-done1; err != nil {
		t.Fatalf("EnsureLoaded: %v", err)
	}

	hits, err := idx.Search([]int8{1, 0}, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != 2 || hits[0].Score != 50 {
		t.Fatalf("after EnsureLoaded with concurrent deltas hits = %+v, want only ID=2 Score=50", hits)
	}

	// Case 2: Reload via Load while concurrent DeleteBatch + UpsertForModel happen mid-scan.
	src2 := &blockingSource{
		items:   map[int64][]int8{2: {50, 0}, 4: {70, 0}},
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	done2 := make(chan error, 1)
	go func() {
		done2 <- idx.Load(ctx, src2, modelID)
	}()
	<-src2.entered

	idx.DeleteBatch([]int64{4})
	if err := idx.UpsertForModel(modelID, 5, []int8{80, 0}); err != nil {
		t.Fatal(err)
	}
	close(src2.release)
	if err := <-done2; err != nil {
		t.Fatalf("Load: %v", err)
	}

	hits, err = idx.Search([]int8{1, 0}, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != 5 || hits[1].ID != 2 {
		t.Fatalf("after Load with concurrent deltas hits = %+v, want [ID=5, ID=2] (ID=4 must stay deleted)", hits)
	}
}
