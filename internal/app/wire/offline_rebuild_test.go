package wire_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/migrations"
	"testing/fstest"
)

type fakeOfflineEmbedder struct {
	spec  embed.ModelSpec
	calls int
}

func (f *fakeOfflineEmbedder) Spec() embed.ModelSpec { return f.spec }
func (f *fakeOfflineEmbedder) ModelID() string       { return f.spec.ID }
func (f *fakeOfflineEmbedder) Dim() int              { return f.spec.Dim }

func (f *fakeOfflineEmbedder) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	v := make([]float32, f.spec.Dim)
	v[0] = 1
	return v, nil
}

func (f *fakeOfflineEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	f.calls++
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, f.spec.Dim)
		v[i%f.spec.Dim] = 1
		out[i] = v
	}
	return out, nil
}

func copyOfflineSamplePDF(t *testing.T, dst string) (string, int64) {
	t.Helper()
	src := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read sample pdf: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatalf("mkdir pdf dir: %v", err)
	}
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), int64(len(raw))
}

func TestOfflineRebuild_ParallelParseExcludeVenueSemanticAndDropDerived(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := filepath.Join(dbDir, "files")

	db, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	pdf1Rel := "p1/sample.pdf"
	pdf2Rel := "p2/sample.pdf"
	pdf3Abs := filepath.Join(t.TempDir(), "linked_icassp.pdf")
	sha1, sz1 := copyOfflineSamplePDF(t, filepath.Join(libDir, pdf1Rel))
	sha2, sz2 := copyOfflineSamplePDF(t, filepath.Join(libDir, pdf2Rel))
	sha3, sz3 := copyOfflineSamplePDF(t, pdf3Abs)

	now := int64(1700000000000)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		papers := []struct {
			id, title, abstract, venue, venueShort, attID, mode, path, sha string
			seq, sz                                                        int64
		}{
			{"p1", "Bitwise Autoregressive Synthesis", "Visual synthesis via bitwise tokens.", "NeurIPS 2025", "NeurIPS", "a1", "managed", pdf1Rel, sha1, 1, sz1},
			{"p2", "Residual Speech Modeling", "Multi-scale acoustic codec.", "ICLR 2026", "ICLR", "a2", "managed", pdf2Rel, sha2, 2, sz2},
			{"p3", "IEEE Speech Codec", "ICASSP proceedings paper.", "IEEE ICASSP 2025", "ICASSP", "a3", "linked", pdf3Abs, sha3, 3, sz3},
		}
		for _, p := range papers {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers(id, seq, status, type, title, abstract, year, venue, venue_short, added_at, updated_at)
				VALUES (?, ?, 'ok', 'conference', ?, ?, 2025, ?, ?, ?, ?)
			`, p.id, p.seq, p.title, p.abstract, p.venue, p.venueShort, now, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at)
				VALUES (?, ?, 'main', ?, ?, 'application/pdf', ?, ?, ?, 0, 0, 'ok', ?)
			`, p.attID, p.id, p.mode, p.path, p.sha, p.sz, now, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed papers: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seeded db: %v", err)
	}

	// 1. Offline rebuild with --exclude-venue ICASSP,TASLP and --semantic=false.
	semFalse := false
	rep1, err := wire.RunOfflineRebuild(ctx, wire.OfflineRebuildOptions{
		DBDir:         dbDir,
		LibraryDir:    libDir,
		Workers:       2,
		BatchSize:     1,
		ExcludeVenues: []string{"ICASSP,TASLP"},
		Semantic:      &semFalse,
	})
	if err != nil {
		t.Fatalf("RunOfflineRebuild(1): %v", err)
	}
	if rep1.ParsedOK != 2 || rep1.ParseFailed != 0 || rep1.SkippedExcluded != 1 || rep1.SemanticEnabled {
		t.Fatalf("unexpected rep1: %+v", rep1)
	}

	// Verify zero writes to derived/ directory for builtin parser.
	if _, err := os.Stat(filepath.Join(dbDir, "derived")); !os.IsNotExist(err) {
		t.Fatalf("expected no derived/ directory written by builtin offline rebuild, stat err=%v", err)
	}

	// Verify paper_docs + paper_body_fts searchable & indexing.semantic_enabled=false suppresses degraded reason.
	dbCheck, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	var docCount, embCount int
	_ = dbCheck.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE status = 'ok'`).Scan(&docCount)
	_ = dbCheck.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_embeddings`).Scan(&embCount)
	if docCount != 2 || embCount != 0 {
		t.Fatalf("after rep1: paper_docs=%d paper_embeddings=%d, want 2 and 0", docCount, embCount)
	}
	s, err := search.New(dbCheck.Reader(), search.Options{LibraryDir: libDir})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}
	sr, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "Page two body text", Limit: 10})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	if len(sr.Hits) != 2 {
		t.Fatalf("expected 2 body hits after offline rebuild, got %d", len(sr.Hits))
	}
	if sr.DegradedReason != "" {
		t.Fatalf("expected empty DegradedReason when indexing.semantic_enabled=false, got %q", sr.DegradedReason)
	}
	_ = dbCheck.Close()

	// 2. Second run without --drop-derived must be resumable (all fresh skipped).
	rep2, err := wire.RunOfflineRebuild(ctx, wire.OfflineRebuildOptions{
		DBDir:         dbDir,
		LibraryDir:    libDir,
		Workers:       2,
		ExcludeVenues: []string{"ICASSP"},
	})
	if err != nil {
		t.Fatalf("RunOfflineRebuild(2): %v", err)
	}
	if rep2.ParsedOK != 0 || rep2.SkippedFresh != 2 || rep2.SkippedExcluded != 1 {
		t.Fatalf("expected resumable skip on 2nd run, got %+v", rep2)
	}

	// 3. --drop-derived + --semantic=true with fake embedder clears, vacuums, re-parses all 3, and embeds 1 vector per paper.
	semTrue := true
	fakeEmb := &fakeOfflineEmbedder{
		spec: embed.ModelSpec{
			ID:           "builtin/test-potion#d=8&q=int8",
			Provider:     "builtin",
			Name:         "test-potion",
			NativeDim:    8,
			Dim:          8,
			Quantization: "int8",
		},
	}
	rep3, err := wire.RunOfflineRebuild(ctx, wire.OfflineRebuildOptions{
		DBDir:       dbDir,
		LibraryDir:  libDir,
		Workers:     2,
		DropDerived: true,
		Semantic:    &semTrue,
		Embedder:    fakeEmb,
	})
	if err != nil {
		t.Fatalf("RunOfflineRebuild(3): %v", err)
	}
	if rep3.ParsedOK != 3 || rep3.Embedded != 3 || !rep3.SemanticEnabled || !rep3.DroppedDerived {
		t.Fatalf("unexpected rep3: %+v", rep3)
	}
	if fakeEmb.calls == 0 {
		t.Fatalf("expected fake embedder to be called")
	}

	// 4. Re-running with same embedder skips unchanged papers via input_hash.
	prevCalls := fakeEmb.calls
	rep4, err := wire.RunOfflineRebuild(ctx, wire.OfflineRebuildOptions{
		DBDir:      dbDir,
		LibraryDir: libDir,
		Workers:    2,
		Embedder:   fakeEmb,
	})
	if err != nil {
		t.Fatalf("RunOfflineRebuild(4): %v", err)
	}
	if rep4.SkippedFresh != 3 || rep4.Embedded != 0 || rep4.EmbedSkipped != 3 || fakeEmb.calls != prevCalls {
		t.Fatalf("expected 0 re-embeds via input_hash reuse, got rep4=%+v calls=%d vs %d", rep4, fakeEmb.calls, prevCalls)
	}
}

func TestOrganizedCSVSync_IdempotentAndSHA256Upgrade(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := filepath.Join(dbDir, "files")
	orgRoot := t.TempDir()

	db, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	now := int64(1700000000000)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, year, venue, doi, added_at, updated_at)
			VALUES ('p-doi', 1, 'ok', 'conference', 'Existing Paper One', 2025, 'NeurIPS', '10.1000/test.1', ?, ?)
		`, now, now); err != nil {
			return err
		}
		// Seed a stale/placeholder attachment with empty sha256 and state='missing' to test SHA-256 upgrade.
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at)
			VALUES ('att-old', 'p-doi', 'main', 'linked', '/old/missing.pdf', 'application/pdf', '', 0, 0, 0, 0, 'missing', ?)
		`, now)
		return err
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}
	_ = db.Close()

	pdfA := filepath.Join(orgRoot, "neurips2025", "paper1.pdf")
	pdfB := filepath.Join(orgRoot, "icml2026", "paper2.pdf")
	shaA, _ := copyOfflineSamplePDF(t, pdfA)
	shaB, _ := copyOfflineSamplePDF(t, pdfB)

	csvPath := filepath.Join(orgRoot, "organized-files.csv")
	csvContent := strings.Join([]string{
		"doi,title,year,venue,relative_path",
		"10.1000/test.1,Existing Paper One,2025,NeurIPS,neurips2025/paper1.pdf",
		",Brand New Archive Paper,2026,ICML,icml2026/paper2.pdf",
		",Missing File Paper,2026,ICML,icml2026/does-not-exist.pdf",
	}, "\n") + "\n"
	if err := os.WriteFile(csvPath, []byte(csvContent), 0o644); err != nil {
		t.Fatalf("write csv: %v", err)
	}

	// 1. Dry-run reports planned changes without mutating DB.
	dryRep, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:         dbDir,
		LibraryDir:    libDir,
		CSVPath:       csvPath,
		RootDir:       orgRoot,
		LinkMode:      "linked",
		CreateMissing: true,
		DryRun:        true,
	})
	if err != nil {
		t.Fatalf("RunOrganizedCSVSync dry-run: %v", err)
	}
	if !dryRep.DryRun || dryRep.Updated != 1 || dryRep.Inserted != 1 || dryRep.PapersCreated != 1 || dryRep.SkippedMissingFile != 1 {
		t.Fatalf("unexpected dryRep: %+v", dryRep)
	}

	// 2. Apply sync: upgrades att-old SHA-256/path/state='ok' and inserts paper2 + attachment.
	rep1, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:         dbDir,
		LibraryDir:    libDir,
		CSVPath:       csvPath,
		RootDir:       orgRoot,
		LinkMode:      "linked",
		CreateMissing: true,
	})
	if err != nil {
		t.Fatalf("RunOrganizedCSVSync apply: %v", err)
	}
	if rep1.Updated != 1 || rep1.Inserted != 1 || rep1.PapersCreated != 1 || rep1.SkippedMissingFile != 1 {
		t.Fatalf("unexpected rep1: %+v", rep1)
	}

	// Verify DB state.
	dbCheck, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	var gotSHA, gotState, gotPath string
	if err := dbCheck.Reader().QueryRowContext(ctx, `SELECT sha256, state, path FROM attachments WHERE id = 'att-old'`).Scan(&gotSHA, &gotState, &gotPath); err != nil {
		t.Fatalf("query upgraded attachment: %v", err)
	}
	if gotSHA != shaA || gotState != "ok" || gotPath != pdfA {
		t.Fatalf("upgraded attachment = (%q, %q, %q), want (%q, ok, %q)", gotSHA, gotState, gotPath, shaA, pdfA)
	}
	var newSHA string
	if err := dbCheck.Reader().QueryRowContext(ctx, `SELECT a.sha256 FROM attachments a JOIN papers p ON p.id = a.paper_id WHERE p.title = 'Brand New Archive Paper'`).Scan(&newSHA); err != nil {
		t.Fatalf("query new paper attachment: %v", err)
	}
	if newSHA != shaB {
		t.Fatalf("new paper sha = %q, want %q", newSHA, shaB)
	}
	_ = dbCheck.Close()

	// 3. Re-run unchanged -> 100% idempotent (0 writes, 2 unchanged).
	rep2, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:         dbDir,
		LibraryDir:    libDir,
		CSVPath:       csvPath,
		RootDir:       orgRoot,
		LinkMode:      "linked",
		CreateMissing: true,
	})
	if err != nil {
		t.Fatalf("RunOrganizedCSVSync idempotent: %v", err)
	}
	if rep2.Unchanged != 2 || rep2.Inserted != 0 || rep2.Updated != 0 || rep2.PapersCreated != 0 {
		t.Fatalf("expected idempotent 2nd run, got %+v", rep2)
	}

	// 4. Replace file content on disk -> 3rd run upgrades SHA-256 in place!
	newContent := append([]byte("%PDF-1.4\n%upgraded\n"), fmt.Sprintf("body-%d", now)...)
	if err := os.WriteFile(pdfA, newContent, 0o644); err != nil {
		t.Fatalf("rewrite pdfA: %v", err)
	}
	wantUpgradedSum := sha256.Sum256(newContent)
	wantUpgradedSHA := hex.EncodeToString(wantUpgradedSum[:])

	rep3, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:         dbDir,
		LibraryDir:    libDir,
		CSVPath:       csvPath,
		RootDir:       orgRoot,
		LinkMode:      "linked",
		CreateMissing: true,
	})
	if err != nil {
		t.Fatalf("RunOrganizedCSVSync sha upgrade: %v", err)
	}
	if rep3.Updated != 1 || rep3.Unchanged != 1 {
		t.Fatalf("expected 1 updated + 1 unchanged after file change, got %+v", rep3)
	}
	dbCheck2, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("reopen db2: %v", err)
	}
	defer dbCheck2.Close()
	if err := dbCheck2.Reader().QueryRowContext(ctx, `SELECT sha256 FROM attachments WHERE id = 'att-old'`).Scan(&gotSHA); err != nil {
		t.Fatalf("query re-upgraded sha: %v", err)
	}
	if gotSHA != wantUpgradedSHA {
		t.Fatalf("sha after disk upgrade = %q, want %q", gotSHA, wantUpgradedSHA)
	}
}

func TestOfflineCommandsRefuseWhenStoreLockHeld(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := filepath.Join(dbDir, "files")
	orgRoot := t.TempDir()

	// Hold a shared lock on armari.lock simulating a running daemon/desktop instance
	// (even with a completely different runtime-dir).
	liveDB, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open live: %v", err)
	}
	defer liveDB.Close()

	if _, err := wire.RunOfflineRebuild(ctx, wire.OfflineRebuildOptions{
		DBDir:      dbDir,
		LibraryDir: libDir,
		Workers:    1,
	}); err == nil {
		t.Fatalf("RunOfflineRebuild with live shared lock unexpectedly succeeded")
	} else if ae, ok := errs.As(err); !ok || ae.Code != errs.CodeConflict {
		t.Fatalf("RunOfflineRebuild with live shared lock: err=%v, want CodeConflict", err)
	}

	csvPath := filepath.Join(orgRoot, "empty.csv")
	if err := os.WriteFile(csvPath, []byte("doi,title,relative_path\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:      dbDir,
		LibraryDir: libDir,
		CSVPath:    csvPath,
		RootDir:    orgRoot,
	}); err == nil {
		t.Fatalf("RunOrganizedCSVSync with live shared lock unexpectedly succeeded")
	} else if ae, ok := errs.As(err); !ok || ae.Code != errs.CodeConflict {
		t.Fatalf("RunOrganizedCSVSync with live shared lock: err=%v, want CodeConflict", err)
	}
}

func TestOrganizedCSVSync_BatchDedupNullMetadataAndPathConfinement(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := filepath.Join(dbDir, "files")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orgRoot := t.TempDir()
	outsideDir := t.TempDir()

	pdfA := filepath.Join(orgRoot, "dup_a.pdf")
	pdfB := filepath.Join(orgRoot, "dup_b.pdf")
	outsidePDF := filepath.Join(outsideDir, "escape.pdf")
	copyOfflineSamplePDF(t, pdfA)
	copyOfflineSamplePDF(t, pdfB)
	copyOfflineSamplePDF(t, outsidePDF)

	// Seed an initial DB with a traversal managed attachment and an absolute managed attachment.
	db, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1700000000000)
	relEscape, err := filepath.Rel(libDir, outsidePDF)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, year, added_at, updated_at)
			VALUES ('p-trav', 1, 'ok', 'conference', 'Traversal Test', 2025, ?, ?),
			       ('p-abs',  2, 'ok', 'conference', 'Absolute Managed Test', 2025, ?, ?)
		`, now, now, now, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-trav', 'p-trav', 'main', 'managed', ?, 'application/pdf', 'sha-t', 10, ?, 'ok', ?),
			       ('att-abs',  'p-abs',  'main', 'managed', ?, 'application/pdf', 'sha-a', 10, ?, 'ok', ?)
		`, filepath.ToSlash(relEscape), now, now, outsidePDF, now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 1. Offline rebuild MUST reject managed paths with '..' escape or absolute paths (skipping them as missing).
	rebRep, err := wire.RunOfflineRebuild(ctx, wire.OfflineRebuildOptions{
		DBDir:      dbDir,
		LibraryDir: libDir,
		Workers:    1,
	})
	if err != nil {
		t.Fatalf("RunOfflineRebuild traversal check: %v", err)
	}
	if rebRep.SkippedMissing != 2 || rebRep.ParsedOK != 0 {
		t.Fatalf("expected both escaping managed paths skipped as missing, got %+v", rebRep)
	}

	// 2. CSV with duplicate rows for the same new paper (same citation_key + role=main)
	// AND a second distinct paper colliding on the same linked PDF path MUST NOT abort the batch.
	csvPath := filepath.Join(orgRoot, "dups.csv")
	csvContent := strings.Join([]string{
		"citation_key,title,year,relative_path",
		"smith2026a,Duplicate Batch Paper,2026,dup_a.pdf",
		"smith2026a,Duplicate Batch Paper,2026,dup_b.pdf",
		"jones2026b,Path Collision Paper,2026,dup_b.pdf",
	}, "\n") + "\n"
	if err := os.WriteFile(csvPath, []byte(csvContent), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:         dbDir,
		LibraryDir:    libDir,
		CSVPath:       csvPath,
		RootDir:       orgRoot,
		LinkMode:      "linked",
		CreateMissing: true,
	})
	if err != nil {
		t.Fatalf("RunOrganizedCSVSync with duplicates/collisions failed: %v (rep=%+v)", err, rep)
	}

	// 3. Newly inserted unparsed attachment MUST have NULL page_count and NULL has_text_layer (not 0/0).
	dbCheck, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer dbCheck.Close()
	var pc, htl sql.NullInt64
	if err := dbCheck.Reader().QueryRowContext(ctx, `
		SELECT a.page_count, a.has_text_layer
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE p.citation_key = 'smith2026a'
	`).Scan(&pc, &htl); err != nil {
		t.Fatalf("query inserted attachment metadata: %v", err)
	}
	if pc.Valid || htl.Valid {
		t.Fatalf("unparsed attachment must have NULL page_count and has_text_layer, got page_count=%+v has_text_layer=%+v", pc, htl)
	}
}

func TestOfflineRebuild_DropDerivedPreservesCloudAndChangedStateAndSkipFailed(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := t.TempDir()

	pdfCloud := filepath.Join(libDir, "p-cloud", "main.pdf")
	pdfChanged := filepath.Join(libDir, "p-changed", "main.pdf")
	pdfFailed := filepath.Join(libDir, "p-failed", "main.pdf")
	copyOfflineSamplePDF(t, pdfCloud)
	shaChanged, sizeChanged := copyOfflineSamplePDF(t, pdfChanged)
	shaFailed, sizeFailed := copyOfflineSamplePDF(t, pdfFailed)

	db, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1700000000000)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, year, added_at, updated_at) VALUES
			('p-cloud',   1, 'ok', 'conference', 'Cloud Parsed Paper', 2025, ?, ?),
			('p-changed', 2, 'ok', 'conference', 'Changed State Paper', 2025, ?, ?),
			('p-failed',  3, 'ok', 'conference', 'Previously Failed Paper', 2025, ?, ?)
		`, now, now, now, now, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES
			('att-cloud',   'p-cloud',   'main', 'managed', 'p-cloud/main.pdf',   'application/pdf', 'sha-cloud', 100, ?, 'ok',      ?),
			('att-changed', 'p-changed', 'main', 'managed', 'p-changed/main.pdf', 'application/pdf', ?,           ?,   ?, 'changed', ?),
			('att-failed',  'p-failed',  'main', 'managed', 'p-failed/main.pdf',  'application/pdf', ?,           ?,   ?, 'ok',      ?)
		`, now, now, shaChanged, sizeChanged, now, now, shaFailed, sizeFailed, now, now); err != nil {
			return err
		}
		// Seed a paid MinerU cloud parse + cloud_parse_jobs row that --drop-derived MUST preserve (P2-3).
		cloudDoc := &docjson.Document{
			Parser:           "mineru",
			ParserVersion:    "1.0.0",
			ConfigHash:       "m1",
			AttachmentSHA256: "sha-cloud",
			Pages:            []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
			Blocks:           []docjson.Block{{ID: "b1", Type: docjson.BlockParagraph, Text: "paid_mineru_unique_token_keep", Spans: []docjson.Span{docjson.PageSpan(0)}}},
		}
		prepCloud, err := paperdoc.PrepareFromDoc("p-cloud", "att-cloud", "sha-cloud", cloudDoc, now)
		if err != nil {
			return err
		}
		if _, _, err := paperdoc.UpsertTx(ctx, tx, prepCloud); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO cloud_parse_jobs(engine, file_sha256, remote_id, created_at)
			VALUES ('mineru-cloud:vlm', 'sha-cloud', 'remote-99', ?)
		`, now); err != nil {
			return err
		}
		// Seed a previously failed builtin 2.0.0 row (for P2-4 freshness skip test later).
		failPrep := paperdoc.PrepareFailure("p-failed", "att-failed", shaFailed, parse.BuiltinName, parse.BuiltinVersion, "cfg", paperdoc.StatusFailed, "corrupt pdf", 0, now)
		if _, _, err := paperdoc.UpsertTx(ctx, tx, failPrep); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 1. P2-4: normal resume skips previously failed builtin 2.0.0 doc and parses state='changed' (P2-25).
	rep1, err := wire.RunOfflineRebuild(ctx, wire.OfflineRebuildOptions{
		DBDir:      dbDir,
		LibraryDir: libDir,
		Workers:    1,
	})
	if err != nil {
		t.Fatalf("RunOfflineRebuild resume: %v", err)
	}
	if rep1.ParsedOK != 1 || rep1.SkippedFresh != 2 {
		t.Fatalf("P2-4/P2-25: expected 1 parsed (state=changed) and 2 fresh skipped (cloud + failed), got %+v", rep1)
	}

	// 2. P2-3: --drop-derived preserves MinerU paper_docs + cloud_parse_jobs + cloud FTS!
	repDrop, err := wire.RunOfflineRebuild(ctx, wire.OfflineRebuildOptions{
		DBDir:       dbDir,
		LibraryDir:  libDir,
		Workers:     1,
		DropDerived: true,
	})
	if err != nil {
		t.Fatalf("RunOfflineRebuild drop-derived: %v", err)
	}
	if repDrop.ParsedOK != 2 {
		t.Fatalf("P2-3: expected 2 builtin docs rebuilt while cloud doc stays preserved, got %+v", repDrop)
	}

	dbCheck, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer dbCheck.Close()
	recCloud, err := paperdoc.GetByAttachment(ctx, dbCheck.Reader(), "att-cloud")
	if err != nil || recCloud.Parser != "mineru" {
		t.Fatalf("P2-3: --drop-derived destroyed paid mineru paper_doc! rec=%+v err=%v", recCloud, err)
	}
	var cpjCount, ftsCount int
	_ = dbCheck.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM cloud_parse_jobs WHERE file_sha256 = 'sha-cloud'`).Scan(&cpjCount)
	_ = dbCheck.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'paid_mineru_unique_token_keep'`).Scan(&ftsCount)
	if cpjCount != 1 || ftsCount != 1 {
		t.Fatalf("P2-3: --drop-derived destroyed cloud_parse_jobs (%d) or cloud FTS (%d)", cpjCount, ftsCount)
	}
}

func TestOrganizedCSVSync_SkipsUnchangedHashNormalizesIdentifiersAndSkipsUnreadable(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := t.TempDir()
	orgRoot := t.TempDir()

	pdfExisting := filepath.Join(orgRoot, "existing.pdf")
	pdfNew := filepath.Join(orgRoot, "new_paper.pdf")
	pdfUnreadable := filepath.Join(orgRoot, "unreadable.pdf")
	copyOfflineSamplePDF(t, pdfExisting)
	copyOfflineSamplePDF(t, pdfNew)
	copyOfflineSamplePDF(t, pdfUnreadable)
	if err := os.Chmod(pdfUnreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(pdfUnreadable, 0o644) })

	infoEx, err := os.Stat(pdfExisting)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1700000000000)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, year, doi, added_at, updated_at)
			VALUES ('p-ex', 1, 'ok', 'article', 'Existing Paper', 2024, '10.1145/1234.5678', ?, ?)
		`, now, now); err != nil {
			return err
		}
		// Pre-seed attachment with SAME path, size, mtime and sentinel sha256='precomputed-sha-skip'
		// so if P1-10 skips hashing unchanged files, 'precomputed-sha-skip' stays untouched!
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-ex', 'p-ex', 'main', 'linked', ?, 'application/pdf', 'precomputed-sha-skip', ?, ?, 'ok', ?)
		`, pdfExisting, infoEx.Size(), infoEx.ModTime().UnixMilli(), now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	csvPath := filepath.Join(orgRoot, "manifest.csv")
	csvContent := strings.Join([]string{
		"doi,arxiv_id,title,year,relative_path",
		"https://doi.org/10.1145/1234.5678,,Existing Paper,2024,existing.pdf",
		"HTTPS://DOI.ORG/10.1000/NEW.UPPER,arXiv:2405.01234v2,Normalized Created Paper,2025,new_paper.pdf",
		",,Unreadable Row,2025,unreadable.pdf",
	}, "\n") + "\n"
	if err := os.WriteFile(csvPath, []byte(csvContent), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:         dbDir,
		LibraryDir:    libDir,
		CSVPath:       csvPath,
		RootDir:       orgRoot,
		LinkMode:      "linked",
		CreateMissing: true,
	})
	if err != nil {
		t.Fatalf("P1-10: RunOrganizedCSVSync aborted on unreadable file instead of skipping: %v", err)
	}
	if rep.Unchanged != 1 || rep.PapersCreated != 1 || rep.SkippedMissingFile != 1 {
		t.Fatalf("P1-10: unexpected sync report: %+v (want Unchanged=1 PapersCreated=1 SkippedMissingFile=1)", rep)
	}

	dbCheck, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer dbCheck.Close()
	var exSHA string
	if err := dbCheck.Reader().QueryRowContext(ctx, `SELECT sha256 FROM attachments WHERE id = 'att-ex'`).Scan(&exSHA); err != nil || exSHA != "precomputed-sha-skip" {
		t.Fatalf("P1-10: existing unchanged file was re-hashed instead of skipped: sha=%q err=%v", exSHA, err)
	}
	var gotDOI, gotArXiv, gotCiteKey string
	if err := dbCheck.Reader().QueryRowContext(ctx, `
		SELECT COALESCE(doi,''), COALESCE(arxiv_id,''), COALESCE(citation_key,'')
		FROM papers WHERE title = 'Normalized Created Paper'
	`).Scan(&gotDOI, &gotArXiv, &gotCiteKey); err != nil {
		t.Fatalf("query created paper: %v", err)
	}
	if gotDOI != "10.1000/new.upper" || gotArXiv != "2405.01234" || gotCiteKey == "" {
		t.Fatalf("P1-10: created paper not normalized via CreatePaper: doi=%q arxiv=%q citekey=%q", gotDOI, gotArXiv, gotCiteKey)
	}
}

func openV1LibraryFS(t *testing.T) fstest.MapFS {
	t.Helper()
	raw, err := migrations.FS.ReadFile("0001_init.sql")
	if err != nil {
		t.Fatalf("read 0001_init.sql: %v", err)
	}
	return fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: raw},
	}
}

func TestOrganizedCSVSync_DryRunReadOnlyDoesNotMigrateV1(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := t.TempDir()
	orgRoot := t.TempDir()

	// Create a v1 schema DB.
	db1, err := store.Open(ctx, dbDir, store.Options{Migrations: openV1LibraryFS(t)})
	if err != nil {
		t.Fatalf("open v1 db: %v", err)
	}
	if _, err := db1.Writer().ExecContext(ctx, `
		INSERT INTO papers(id, seq, status, type, title, added_at, updated_at)
		VALUES ('p-v1', 1, 'ok', 'article', 'V1 Paper', 1000, 1000)
	`); err != nil {
		t.Fatal(err)
	}
	_ = db1.Close()

	dbFile := filepath.Join(dbDir, "armari.db")
	beforeBytes, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatal(err)
	}

	pdf := filepath.Join(orgRoot, "p.pdf")
	copyOfflineSamplePDF(t, pdf)
	csvPath := filepath.Join(orgRoot, "manifest.csv")
	if err := os.WriteFile(csvPath, []byte("title,relative_path\nV1 Paper,p.pdf\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:      dbDir,
		LibraryDir: libDir,
		CSVPath:    csvPath,
		RootDir:    orgRoot,
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("DryRun on v1 DB failed: %v", err)
	}
	if !rep.DryRun || rep.Inserted != 1 {
		t.Fatalf("unexpected dry-run report on v1 DB: %+v", rep)
	}

	// Verify armari.db is byte-for-byte unchanged and still at v1 (parsed_docs & chunks intact).
	afterBytes, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBytes) != string(beforeBytes) {
		t.Fatalf("DryRun mutated armari.db bytes on disk (before=%d after=%d)", len(beforeBytes), len(afterBytes))
	}
	dbCheck, err := store.OpenExisting(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("OpenExisting after dry-run: %v", err)
	}
	defer dbCheck.Close()
	if dbCheck.SchemaVersion() != 1 {
		t.Fatalf("DryRun mutated v1 schema to version %d", dbCheck.SchemaVersion())
	}
	var parsedDocsTable int
	if err := dbCheck.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'parsed_docs'`).Scan(&parsedDocsTable); err != nil || parsedDocsTable != 1 {
		t.Fatalf("DryRun dropped parsed_docs table: count=%d err=%v", parsedDocsTable, err)
	}

	// DryRun on an uninitialized directory MUST fail with CodeNotFound and NOT create armari.db.
	emptyDBDir := t.TempDir()
	_, err = wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:      emptyDBDir,
		LibraryDir: libDir,
		CSVPath:    csvPath,
		RootDir:    orgRoot,
		DryRun:     true,
	})
	if ae, ok := errs.As(err); !ok || ae.Code != errs.CodeNotFound {
		t.Fatalf("DryRun on empty DB dir: err=%v, want CodeNotFound", err)
	}
	if _, statErr := os.Stat(filepath.Join(emptyDBDir, "armari.db")); !os.IsNotExist(statErr) {
		t.Fatalf("DryRun created armari.db in empty directory")
	}
}

func TestOrganizedCSVSync_ManagedLayoutRollbackAndStalePaperDocInvalidation(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := t.TempDir()
	orgRoot := t.TempDir()

	srcPDF1 := filepath.Join(orgRoot, "v1.pdf")
	srcPDF2 := filepath.Join(orgRoot, "v2.pdf")
	sha1, size1 := copyOfflineSamplePDF(t, srcPDF1)
	raw1, err := os.ReadFile(srcPDF1)
	if err != nil {
		t.Fatal(err)
	}
	// Make srcPDF2 distinct bytes while still a valid file.
	raw2 := append(append([]byte(nil), raw1...), []byte("\n% version-2-marker\n")...)
	if err := os.WriteFile(srcPDF2, raw2, 0o644); err != nil {
		t.Fatal(err)
	}
	sum2 := sha256.Sum256(raw2)
	sha2 := hex.EncodeToString(sum2[:])

	const paperID = "01950000-0000-7000-8000-000000009001"
	const attID = "01950000-0000-7000-8000-000000009002"
	paperDirRel, err := files.PaperDirRel(paperID)
	if err != nil {
		t.Fatal(err)
	}
	origRel := filepath.ToSlash(filepath.Join(paperDirRel, "v1.pdf"))
	origAbs := filepath.Join(libDir, filepath.FromSlash(origRel))
	if err := os.MkdirAll(filepath.Dir(origAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(origAbs, raw1, 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1700000000000)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, year, doi, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Managed Replacement Paper', 2025, '10.1000/managed.replace', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 7, 1, 'ok', ?)
		`, attID, paperID, origRel, sha1, size1, now, now); err != nil {
			return err
		}
		doc := &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    parse.BuiltinVersion,
			ConfigHash:       "cfg",
			AttachmentSHA256: sha1,
			Pages:            []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
			Blocks:           []docjson.Block{{ID: "b1", Type: docjson.BlockParagraph, Text: "old_version_stale_token_999", Spans: []docjson.Span{docjson.PageSpan(0)}}},
		}
		prep, err := paperdoc.PrepareFromDoc(paperID, attID, sha1, doc, now)
		if err != nil {
			return err
		}
		_, _, err = paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Inject a SQL failure trigger on attachments UPDATE to verify managed copy rollback preserves origAbs.
	if _, err := db.Writer().ExecContext(ctx, `
		CREATE TRIGGER test_abort_att_update BEFORE UPDATE ON attachments BEGIN
			SELECT RAISE(ABORT, 'injected sql failure');
		END;
	`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	csvPath := filepath.Join(orgRoot, "replace.csv")
	if err := os.WriteFile(csvPath, []byte("doi,title,relative_path\n10.1000/managed.replace,Managed Replacement Paper,v2.pdf\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:      dbDir,
		LibraryDir: libDir,
		CSVPath:    csvPath,
		RootDir:    orgRoot,
		LinkMode:   "managed",
	}); err == nil {
		t.Fatalf("expected RunOrganizedCSVSync to fail on injected SQL trigger")
	}

	// Original managed file MUST remain intact with v1 bytes, and no orphan v2 file should be left behind.
	gotOrig, err := os.ReadFile(origAbs)
	if err != nil || string(gotOrig) != string(raw1) {
		t.Fatalf("original managed file corrupted on SQL rollback: err=%v len=%d want=%d", err, len(gotOrig), len(raw1))
	}
	entries, err := os.ReadDir(filepath.Dir(origAbs))
	if err != nil || len(entries) != 1 || entries[0].Name() != "v1.pdf" {
		t.Fatalf("expected rollback to clean staged file, dir entries=%v err=%v", entries, err)
	}

	// Remove the failure trigger and run the replacement for real.
	dbDrop, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dbDrop.Writer().ExecContext(ctx, `DROP TRIGGER test_abort_att_update`); err != nil {
		t.Fatal(err)
	}
	_ = dbDrop.Close()

	rep, err := wire.RunOrganizedCSVSync(ctx, wire.OrganizedSyncOptions{
		DBDir:      dbDir,
		LibraryDir: libDir,
		CSVPath:    csvPath,
		RootDir:    orgRoot,
		LinkMode:   "managed",
	})
	if err != nil {
		t.Fatalf("RunOrganizedCSVSync managed replace: %v", err)
	}
	if rep.Updated != 1 {
		t.Fatalf("expected Updated=1, got %+v", rep)
	}

	dbCheck, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer dbCheck.Close()
	var gotPath, gotSHA string
	var pc, htl sql.NullInt64
	if err := dbCheck.Reader().QueryRowContext(ctx, `
		SELECT path, sha256, page_count, has_text_layer FROM attachments WHERE id = ?
	`, attID).Scan(&gotPath, &gotSHA, &pc, &htl); err != nil {
		t.Fatal(err)
	}
	expectedPrefix := filepath.ToSlash(paperDirRel) + "/"
	if !strings.HasPrefix(gotPath, expectedPrefix) || gotSHA != sha2 {
		t.Fatalf("unexpected managed path/sha: path=%q (want prefix %q) sha=%q want=%q", gotPath, expectedPrefix, gotSHA, sha2)
	}
	if pc.Valid || htl.Valid {
		t.Fatalf("SHA change must reset page_count/has_text_layer to NULL, got pc=%+v htl=%+v", pc, htl)
	}
	var docCount, ftsCount int
	_ = dbCheck.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE attachment_id = ?`, attID).Scan(&docCount)
	_ = dbCheck.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'old_version_stale_token_999'`).Scan(&ftsCount)
	if docCount != 0 || ftsCount != 0 {
		t.Fatalf("stale paper_docs (%d) or paper_body_fts (%d) survived SHA replacement", docCount, ftsCount)
	}
	if _, err := os.Stat(origAbs); !os.IsNotExist(err) {
		t.Fatalf("superseded managed file %s was not removed after commit", origAbs)
	}
}

func TestOfflineRebuild_RefusesMismatchedChangedSHAAndMatchesEmbedHashSpec(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := t.TempDir()

	pdfMismatch := filepath.Join(libDir, "p-mis", "main.pdf")
	pdfGood := filepath.Join(libDir, "p-good", "main.pdf")
	copyOfflineSamplePDF(t, pdfMismatch)
	shaGood, sizeGood := copyOfflineSamplePDF(t, pdfGood)

	db, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1700000000000)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, abstract, year, added_at, updated_at) VALUES
			('p-mis',  1, 'ok', 'article', 'Mismatched Changed SHA', 'Abstract M', 2025, ?, ?),
			('p-good', 2, 'ok', 'article', 'Good Paper', 'Abstract Good', 2025, ?, ?)
		`, now, now, now, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES
			('att-mis',  'p-mis',  'main', 'managed', 'p-mis/main.pdf',  'application/pdf', 'stale-db-sha-does-not-match', 100, ?, 'changed', ?),
			('att-good', 'p-good', 'main', 'managed', 'p-good/main.pdf', 'application/pdf', ?, ?, ?, 'ok', ?)
		`, now, now, shaGood, sizeGood, now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	spec := embed.ModelSpec{
		ID:           "offline-hash-test",
		Provider:     "builtin",
		Name:         "test",
		Dim:          4,
		Quantization: "int8",
	}
	emb := &fakeOfflineEmbedder{spec: spec}

	semTrue := true
	rep, err := wire.RunOfflineRebuild(ctx, wire.OfflineRebuildOptions{
		DBDir:      dbDir,
		LibraryDir: libDir,
		Workers:    1,
		Semantic:   &semTrue,
		Embedder:   emb,
	})
	if err != nil {
		t.Fatalf("RunOfflineRebuild: %v", err)
	}
	// att-mis MUST NOT be committed under stale-db-sha-does-not-match (MF-3B); only att-good succeeds.
	if rep.ParsedOK != 1 {
		t.Fatalf("expected ParsedOK=1 (only SHA-matched att-good), got %+v", rep)
	}

	dbCheck, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer dbCheck.Close()
	if _, err := paperdoc.GetByAttachment(ctx, dbCheck.Reader(), "att-mis"); err == nil {
		t.Fatalf("MF-3B: RunOfflineRebuild published mismatched-SHA attachment under stale DB SHA")
	}
	// Verify paper_embeddings.input_hash matches spec.DocumentInputHash (unified with online embed_sched.go).
	var gotHash string
	if err := dbCheck.Reader().QueryRowContext(ctx, `SELECT input_hash FROM paper_embeddings WHERE paper_id = 'p-good' AND model_id = ?`, spec.ID).Scan(&gotHash); err != nil {
		t.Fatalf("query paper_embeddings: %v", err)
	}
	inGood, err := wire.BuildPaperEmbeddingInput(ctx, dbCheck.Reader(), "p-good")
	if err != nil {
		t.Fatal(err)
	}
	expectedHash := spec.DocumentInputHash(inGood.Text)
	if gotHash != expectedHash {
		t.Fatalf("offline paper_embeddings input_hash=%q != spec.DocumentInputHash=%q", gotHash, expectedHash)
	}
}

func TestMigrationV2_PreservesLegacyExternalParsedDocs(t *testing.T) {
	ctx := context.Background()
	dbDir := t.TempDir()
	libDir := t.TempDir()

	const paperID = "01950000-0000-7000-8000-000000008001"
	const attID = "01950000-0000-7000-8000-000000008002"
	const sha = "sha-mineru-legacy-v1"
	const artDir = "derived/mineru-legacy-01"

	// Write a v1 MinerU doc.json artifact under libDir/derived/...
	legacyDoc := &docjson.Document{
		Parser:           "mineru",
		ParserVersion:    "1.2.0",
		ConfigHash:       "cfg-m1",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "h1", Type: docjson.BlockHeading, Level: 1, SectionPath: []string{"1 Introduction"}, Text: "1 Introduction", Spans: []docjson.Span{docjson.PageSpan(0)}},
			{ID: "p1", Type: docjson.BlockParagraph, SectionPath: []string{"1 Introduction"}, Text: "legacy_mineru_v1_artifact_preserved_xyz", Spans: []docjson.Span{docjson.PageSpan(0)}},
		},
	}
	if err := os.MkdirAll(filepath.Join(libDir, filepath.FromSlash(artDir)), 0o755); err != nil {
		t.Fatal(err)
	}
	rawDoc, err := json.Marshal(legacyDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, filepath.FromSlash(artDir), "doc.json"), rawDoc, 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed v1 database with current MinerU parsed_docs row.
	db1, err := store.Open(ctx, dbDir, store.Options{Migrations: openV1LibraryFS(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db1.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Legacy MinerU Paper', 1000, 1000)
		`, paperID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', 'missing.pdf', 'application/pdf', ?, 100, 1000, 'ok', 1000)
		`, attID, paperID, sha); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
			VALUES ('pd-m1', ?, ?, 'mineru', '1.2.0', 'cfg-m1', 'ok', 1, ?, 1500)
		`, attID, sha, artDir)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = db1.Close()

	// Upgrade to v2 and run ImportLegacyExternalParses (called automatically by Container.Open & RunOfflineRebuild).
	db2, err := store.Open(ctx, dbDir, store.Options{})
	if err != nil {
		t.Fatalf("upgrade to v2: %v", err)
	}
	defer db2.Close()

	imported, missing, err := wire.ImportLegacyExternalParses(ctx, db2, libDir, nil)
	if err != nil {
		t.Fatalf("ImportLegacyExternalParses: %v", err)
	}
	if imported != 1 || missing != 0 {
		t.Fatalf("expected 1 legacy external parse imported (missing=0), got imported=%d missing=%d", imported, missing)
	}

	rec, err := paperdoc.GetByAttachment(ctx, db2.Reader(), attID)
	if err != nil {
		t.Fatalf("GetByAttachment after legacy import: %v", err)
	}
	if rec.Parser != "mineru" || rec.Status != paperdoc.StatusOK {
		t.Fatalf("unexpected imported paper_doc: parser=%q status=%q", rec.Parser, rec.Status)
	}
	var ftsHits int
	if err := db2.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'legacy_mineru_v1_artifact_preserved_xyz'`).Scan(&ftsHits); err != nil || ftsHits != 1 {
		t.Fatalf("expected legacy external parse searchable in paper_body_fts, hits=%d err=%v", ftsHits, err)
	}
	var settingLeft int
	_ = db2.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM settings WHERE key = 'index.legacy_external_parses_v2'`).Scan(&settingLeft)
	if settingLeft != 0 {
		t.Fatalf("expected one-shot legacy external parses setting deleted after import, count=%d", settingLeft)
	}
}
