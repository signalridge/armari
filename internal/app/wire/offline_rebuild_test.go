package wire_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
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
