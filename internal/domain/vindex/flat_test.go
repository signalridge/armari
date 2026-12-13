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

	schemaSQL, err := migrations.FS.ReadFile("0001_init.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := writer.Exec(string(schemaSQL)); err != nil {
		t.Fatalf("apply migration: %v", err)
	}

	reader = openTestSQLite(t, dbPath)

	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	paperID = id.String()
	now := time.Now().UnixMilli()
	if _, err := writer.Exec(
		`INSERT INTO papers (id, seq, title, added_at, updated_at) VALUES (?, 1, 'Test Paper', ?, ?)`,
		paperID, now, now,
	); err != nil {
		t.Fatalf("insert paper: %v", err)
	}
	return dbPath, writer, reader, paperID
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

func insertChunk(t *testing.T, db *sql.DB, paperID string, ordinal int, text string) int64 {
	t.Helper()
	res, err := db.Exec(
		`INSERT INTO chunks (paper_id, kind, section_path, ordinal, text, token_count)
		 VALUES (?, 'text', 'Introduction', ?, ?, 10)`,
		paperID, ordinal, text,
	)
	if err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func upsertEmbeddingTx(t *testing.T, db *sql.DB, chunkID int64, modelID string, vec []int8) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := UpsertEmbedding(context.Background(), tx, chunkID, modelID, "hash", vec); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func deleteEmbeddingTx(t *testing.T, db *sql.DB, chunkID int64, modelID string) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := DeleteEmbedding(context.Background(), tx, chunkID, modelID); err != nil {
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

func (c *countingSource) ScanAll(ctx context.Context, modelID string, fn func(chunkID int64, vec []int8) error) error {
	c.scans++
	return c.inner.ScanAll(ctx, modelID, fn)
}

func TestFlatSQLiteEnsureLoadedAndInProcessMutations(t *testing.T) {
	ctx := context.Background()
	_, writer, reader, paperID := initTestDB(t)

	const modelA = "ollama/qwen3-embedding:0.6b#d=4"
	const modelB = "ollama/other-model#d=4"
	insertModel(t, writer, modelA, 4)
	insertModel(t, writer, modelB, 4)

	c1 := insertChunk(t, writer, paperID, 1, "chunk 1")
	c2 := insertChunk(t, writer, paperID, 2, "chunk 2")
	c3 := insertChunk(t, writer, paperID, 3, "chunk 3")

	upsertEmbeddingTx(t, writer, c1, modelA, []int8{10, 0, 0, 0})
	upsertEmbeddingTx(t, writer, c2, modelA, []int8{5, 0, 0, 0})
	upsertEmbeddingTx(t, writer, c1, modelB, []int8{127, 0, 0, 0})

	src := &countingSource{inner: NewSQLSource(reader)}
	idx := NewFlat(4)
	if err := idx.EnsureLoaded(ctx, src, modelA); err != nil {
		t.Fatalf("initial EnsureLoaded: %v", err)
	}
	if idx.Len() != 2 || idx.LoadedModel() != modelA || src.scans != 1 {
		t.Fatalf("initial load: len=%d model=%q scans=%d, want 2/%q/1", idx.Len(), idx.LoadedModel(), src.scans, modelA)
	}

	// Second EnsureLoaded for the same model must perform zero SQL scans (spec.md §9.3).
	if err := idx.EnsureLoaded(ctx, src, modelA); err != nil {
		t.Fatalf("repeat EnsureLoaded: %v", err)
	}
	if src.scans != 1 {
		t.Fatalf("EnsureLoaded polled SQLite again: scans=%d, want 1", src.scans)
	}

	// Resident daemon updates the in-memory index directly on mutation.
	if err := idx.UpsertForModel(modelA, c3, []int8{20, 0, 0, 0}); err != nil {
		t.Fatalf("UpsertForModel c3: %v", err)
	}
	if err := idx.UpsertForModel(modelA, c2, []int8{30, 0, 0, 0}); err != nil {
		t.Fatalf("UpsertForModel c2: %v", err)
	}
	// Upsert for a non-loaded model is a no-op.
	if err := idx.UpsertForModel(modelB, c1, []int8{100, 0, 0, 0}); err != nil {
		t.Fatalf("UpsertForModel other model: %v", err)
	}
	idx.DeleteBatch([]int64{c1})

	hits, err := idx.Search([]int8{10, 0, 0, 0}, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != c2 || hits[0].Score != 300 || hits[1].ID != c3 || hits[1].Score != 200 {
		t.Fatalf("post-mutation hits = %+v, want [c2(300), c3(200)]", hits)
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

func TestStoreCascadeDeleteHelpers(t *testing.T) {
	ctx := context.Background()
	_, writer, reader, paperID := initTestDB(t)

	const modelA = "ollama/qwen3-embedding:0.6b#d=4"
	const modelB = "ollama/other#d=4"
	insertModel(t, writer, modelA, 4)
	insertModel(t, writer, modelB, 4)

	now := time.Now().UnixMilli()
	attID, docID := "att-1", "doc-1"
	if _, err := writer.Exec(
		`INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		 VALUES (?, ?, 'main', 'managed', 'p/a.pdf', 'application/pdf', 'abc', 10, 10, 'ok', ?)`,
		attID, paperID, now,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(
		`INSERT INTO parsed_docs (id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
		 VALUES (?, ?, 'abc', 'pdftext', '1', 'cfg', 'ok', 1, '/tmp/a', ?)`,
		docID, attID, now,
	); err != nil {
		t.Fatal(err)
	}

	res, err := writer.Exec(
		`INSERT INTO chunks (paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, token_count)
		 VALUES (?, ?, ?, 'text', 'Intro', 1, 'doc chunk', 5)`,
		paperID, attID, docID,
	)
	if err != nil {
		t.Fatal(err)
	}
	cDoc, _ := res.LastInsertId()

	res, err = writer.Exec(
		`INSERT INTO chunks (paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, token_count)
		 VALUES (?, ?, NULL, 'annotation', '', 2, 'att chunk', 5)`,
		paperID, attID,
	)
	if err != nil {
		t.Fatal(err)
	}
	cAtt, _ := res.LastInsertId()
	cStandalone := insertChunk(t, writer, paperID, 3, "abstract chunk")

	upsertEmbeddingTx(t, writer, cDoc, modelA, []int8{1, 0, 0, 0})
	upsertEmbeddingTx(t, writer, cAtt, modelA, []int8{2, 0, 0, 0})
	upsertEmbeddingTx(t, writer, cStandalone, modelA, []int8{3, 0, 0, 0})
	upsertEmbeddingTx(t, writer, cStandalone, modelB, []int8{4, 0, 0, 0})

	// Delete by doc.
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteEmbeddingsByDoc(ctx, tx, docID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM parsed_docs WHERE id = ?`, docID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Delete remaining attachment chunk by attachment.
	tx, err = writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteEmbeddingsByAttachment(ctx, tx, attID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ?`, attID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Delete by chunk removes both modelA and modelB for cStandalone.
	tx, err = writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteEmbeddingsByChunk(ctx, tx, cStandalone); err != nil {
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
	if idxA.Len() != 0 {
		t.Fatalf("idxA.Len() = %d, want 0", idxA.Len())
	}

	// Verify DeleteEmbeddingsByPaper, DeleteEmbeddingsByModel, and nil tx checks.
	upsertEmbeddingTx(t, writer, cStandalone, modelB, []int8{5, 0, 0, 0})
	tx, err = writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteEmbeddingsByPaper(ctx, tx, paperID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	upsertEmbeddingTx(t, writer, cStandalone, modelB, []int8{5, 0, 0, 0})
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
	if err := reader.QueryRowContext(ctx, `SELECT count(*) FROM embeddings`).Scan(&rem); err != nil {
		t.Fatal(err)
	}
	if rem != 0 {
		t.Fatalf("remaining embeddings = %d, want 0", rem)
	}
	if err := UpsertEmbedding(ctx, nil, 1, modelA, "h", []int8{1, 0, 0, 0}); err == nil {
		t.Fatal("expected error for nil tx")
	}
	if err := DeleteEmbedding(ctx, nil, 1, modelA); err == nil {
		t.Fatal("expected error for nil tx")
	}
}

func TestFlatRebuildAndSwitchOnModelVersionAndDimChange(t *testing.T) {
	ctx := context.Background()
	_, writer, reader, paperID := initTestDB(t)

	const modelV1 = "ollama/qwen3-embedding:0.6b#d=4&q=int8&i=deadbeef1234&v=sha256%3A1111"
	const modelV2 = "ollama/qwen3-embedding:0.6b#d=2&q=int8&i=deadbeef1234&v=sha256%3A2222"
	insertModel(t, writer, modelV1, 4)
	insertModel(t, writer, modelV2, 2)

	c1 := insertChunk(t, writer, paperID, 1, "chunk 1")
	c2 := insertChunk(t, writer, paperID, 2, "chunk 2")

	// Old version vectors (dim=4): c1 aligns with [1,0,0,0].
	upsertEmbeddingTx(t, writer, c1, modelV1, []int8{100, 0, 0, 0})
	upsertEmbeddingTx(t, writer, c2, modelV1, []int8{10, 0, 0, 0})

	// New version vectors (dim=2): c2 aligns with [1,0] instead.
	upsertEmbeddingTx(t, writer, c1, modelV2, []int8{5, 0})
	upsertEmbeddingTx(t, writer, c2, modelV2, []int8{120, 0})

	src := NewSQLSource(reader)
	idx := NewFlat(0)
	if err := idx.EnsureLoaded(ctx, src, modelV1); err != nil {
		t.Fatalf("EnsureLoaded v1: %v", err)
	}
	hits, err := idx.Search([]int8{10, 0, 0, 0}, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != c1 {
		t.Fatalf("v1 top hit = %+v, want c1(%d) first", hits, c1)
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
	if len(hits) != 2 || hits[0].ID != c2 || hits[0].Score != 1200 {
		t.Fatalf("v2 hits = %+v, want c2(%d) with score 1200 first", hits, c2)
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
