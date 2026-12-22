package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMigrateV1ToV2_PreservesUserDataSetsFlagsAndCascadeCleansFTS(t *testing.T) {
	ctx := context.Background()
	baseSQL := defaultInitSQL(t)
	v1FS := initSQLWithBody(baseSQL)

	// Case A: Personal library with embeddings + annotations -> semantic_enabled='true' and annotations backfill flag='true'.
	dirA := t.TempDir()
	dbA1, err := Open(ctx, dirA, Options{Migrations: v1FS})
	if err != nil {
		t.Fatalf("Open v1 personal: %v", err)
	}
	const pID = "01950000-0000-7000-8000-000000000001"
	const attMain = "01950000-0000-7000-8000-000000000011"
	const attSupp = "01950000-0000-7000-8000-000000000012"
	for _, stmt := range []string{
		`INSERT INTO papers(id, seq, status, type, title, added_at, updated_at) VALUES ('` + pID + `', 1, 'ok', 'article', 'Personal Paper', 1000, 1000)`,
		`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at) VALUES ('` + attMain + `', '` + pID + `', 'main', 'managed', 'main.pdf', 'application/pdf', 'sha-main', 100, 1000, 1000)`,
		`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at) VALUES ('` + attSupp + `', '` + pID + `', 'supplement', 'managed', 'supp.pdf', 'application/pdf', 'sha-supp', 50, 1000, 1000)`,
		`INSERT INTO notes(id, paper_id, body_md, created_at, updated_at) VALUES ('n1', '` + pID + `', 'Important note', 1000, 1000)`,
		`INSERT INTO annotations(id, attachment_id, type, text, comment, page_index, rects, sort_index, created_at, updated_at) VALUES ('a1', '` + attMain + `', 'highlight', 'quoted text', 'insightful highlight', 0, '[]', '001', 1000, 1000)`,
		`INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at) VALUES ('pd1', '` + attMain + `', 'sha-main', 'builtin', '1.1.0', 'cfg', 'ok', 1, 'derived/x', 1000)`,
		`INSERT INTO chunks(id, paper_id, attachment_id, doc_id, kind, ordinal, text, token_count) VALUES (1, '` + pID + `', '` + attMain + `', 'pd1', 'text', 0, 'legacy chunk', 2)`,
		`INSERT INTO chunk_fts(rowid, text) VALUES (1, 'legacy chunk')`,
		`INSERT INTO paper_fts(rowid, title, creators, abstract, venue, tags, notes) VALUES (1, 'Personal Paper', '', '', '', '', 'Important note')`,
		`INSERT INTO embedding_models(id, provider, name, native_dim, dim, quantization, active) VALUES ('m1', 'builtin', 'potion', 256, 256, 'int8', 1)`,
		`INSERT INTO embeddings(chunk_id, model_id, input_hash, vec) VALUES (1, 'm1', 'ih', X'01020304')`,
	} {
		if _, err := dbA1.Writer().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v1 personal (%s): %v", stmt, err)
		}
	}
	if err := dbA1.Close(); err != nil {
		t.Fatalf("Close v1 personal: %v", err)
	}

	// Auto-migrate from v1 using real embedded migrations.FS.
	dbA2, err := Open(ctx, dirA, Options{})
	if err != nil {
		t.Fatalf("Open v2 personal (auto-migrate): %v", err)
	}
	defer dbA2.Close()

	if dbA2.SchemaVersion() < 2 {
		t.Fatalf("SchemaVersion = %d, want >= 2", dbA2.SchemaVersion())
	}

	// Dropped tables must be gone.
	for _, dropped := range []string{"chunks", "chunk_fts", "embeddings", "parsed_docs"} {
		var cnt int
		if err := dbA2.Reader().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name = ?`, dropped).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("expected %s to be dropped, count=%d err=%v", dropped, cnt, err)
		}
	}

	// Pre-migration settings flags must be recorded accurately.
	var semVal, annFlag string
	if err := dbA2.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'indexing.semantic_enabled'`).Scan(&semVal); err != nil || semVal != "true" {
		t.Fatalf("indexing.semantic_enabled = %q (err=%v), want true", semVal, err)
	}
	if err := dbA2.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'index.annotations_fts_backfill_v2'`).Scan(&annFlag); err != nil || annFlag != "true" {
		t.Fatalf("index.annotations_fts_backfill_v2 = %q (err=%v), want true", annFlag, err)
	}

	// Verify FK cascade + AFTER DELETE triggers remove both paper_fts and paper_body_fts rows with zero orphans.
	if _, err := dbA2.Writer().ExecContext(ctx, `
		INSERT INTO paper_docs(attachment_id, paper_id, attachment_sha256, parser, parser_version, config_hash, status, outline_json, text_z, updated_at)
		VALUES (?, ?, 'sha-main', 'builtin', '2.0.0', 'cfg', 'ok', '{}', X'00', 2000)
	`, attMain, pID); err != nil {
		t.Fatalf("insert paper_docs: %v", err)
	}
	var docSeq int64
	if err := dbA2.Reader().QueryRowContext(ctx, `SELECT seq FROM paper_docs WHERE attachment_id = ?`, attMain).Scan(&docSeq); err != nil {
		t.Fatalf("read paper_docs.seq: %v", err)
	}
	if _, err := dbA2.Writer().ExecContext(ctx, `
		INSERT INTO paper_body_fts(rowid, headings, body) VALUES (?, 'Secret Section', 'confidential secret token xyzzy99')
	`, docSeq); err != nil {
		t.Fatalf("insert paper_body_fts: %v", err)
	}

	// Hard-delete paper -> CASCADE deletes attachments -> CASCADE deletes paper_docs -> triggers delete both FTS tables.
	if _, err := dbA2.Writer().ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, pID); err != nil {
		t.Fatalf("delete paper: %v", err)
	}
	var bodyHits, metaHits int
	if err := dbA2.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'xyzzy99'`).Scan(&bodyHits); err != nil || bodyHits != 0 {
		t.Fatalf("paper_body_fts orphan leak: hits=%d err=%v", bodyHits, err)
	}
	if err := dbA2.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_fts WHERE paper_fts MATCH 'Personal'`).Scan(&metaHits); err != nil || metaHits != 0 {
		t.Fatalf("paper_fts orphan leak: hits=%d err=%v", metaHits, err)
	}

	// Case B: Large corpus v1 with papers and 0 embeddings -> semantic_enabled='false', no annotation backfill flag.
	dirB := t.TempDir()
	dbB1, err := Open(ctx, dirB, Options{Migrations: v1FS})
	if err != nil {
		t.Fatalf("Open v1 corpus: %v", err)
	}
	if _, err := dbB1.Writer().ExecContext(ctx, `INSERT INTO papers(id, seq, status, type, title, added_at, updated_at) VALUES ('p-corpus', 1, 'ok', 'article', 'Corpus Paper', 1000, 1000)`); err != nil {
		t.Fatalf("seed v1 corpus: %v", err)
	}
	_ = dbB1.Close()

	dbB2, err := Open(ctx, dirB, Options{})
	if err != nil {
		t.Fatalf("Open v2 corpus: %v", err)
	}
	defer dbB2.Close()

	var corpusSem string
	if err := dbB2.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'indexing.semantic_enabled'`).Scan(&corpusSem); err != nil || corpusSem != "false" {
		t.Fatalf("large-corpus indexing.semantic_enabled = %q (err=%v), want false", corpusSem, err)
	}
	var annRows int
	if err := dbB2.Reader().QueryRowContext(ctx, `SELECT count(*) FROM settings WHERE key = 'index.annotations_fts_backfill_v2'`).Scan(&annRows); err != nil || annRows != 0 {
		t.Fatalf("expected no annotation backfill flag on corpus without annotations, count=%d err=%v", annRows, err)
	}
}

func TestRestoreV1BackupDoesNotDisableSemanticSearch(t *testing.T) {
	ctx := context.Background()
	baseSQL := defaultInitSQL(t)
	v1FS := initSQLWithBody(baseSQL)

	srcData := t.TempDir()
	srcLib := t.TempDir()
	db1, err := Open(ctx, srcData, Options{Migrations: v1FS})
	if err != nil {
		t.Fatalf("Open v1: %v", err)
	}
	if _, err := db1.Writer().ExecContext(ctx, `
		INSERT INTO papers(id, seq, status, type, title, added_at, updated_at)
		VALUES ('p-v1-bkp', 1, 'ok', 'article', 'Backed Up Paper', 1000, 1000)
	`); err != nil {
		_ = db1.Close()
		t.Fatal(err)
	}
	bkpDir := filepath.Join(t.TempDir(), "bkp-v1")
	if _, err := db1.Backup(ctx, BackupOptions{DestDir: bkpDir, LibraryDir: srcLib}); err != nil {
		_ = db1.Close()
		t.Fatalf("Backup v1: %v", err)
	}
	_ = db1.Close()

	// Restore v1 backup with v2 binary (0002 migration sees 0 embeddings because Backup cleared derived tables).
	restoredData := filepath.Join(t.TempDir(), "restored")
	restoredLib := filepath.Join(t.TempDir(), "restored-lib")
	if err := Restore(ctx, bkpDir, restoredData, RestoreOptions{LibraryDir: restoredLib}); err != nil {
		t.Fatalf("Restore v1 backup: %v", err)
	}

	db2, err := Open(ctx, restoredData, Options{})
	if err != nil {
		t.Fatalf("Open restored v2: %v", err)
	}
	defer db2.Close()

	var semVal string
	err = db2.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'indexing.semantic_enabled'`).Scan(&semVal)
	if err == nil && semVal == "false" {
		t.Fatalf("P1-11: restoring v1 backup silently set indexing.semantic_enabled='false'")
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("query indexing.semantic_enabled: %v", err)
	}
}

func TestCleanupStalePreMigrationBackupAfterSevenDays(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(ctx, dir, Options{})
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	dbPath := db.DBPath()
	_ = db.Close()

	oldBak := dbPath + ".pre-v1-to-v2.bak"
	freshBak := dbPath + ".pre-v2-to-v3.bak"
	if err := os.WriteFile(oldBak, []byte("old-backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshBak, []byte("fresh-backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	eightDaysAgo := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(oldBak, eightDaysAgo, eightDaysAgo); err != nil {
		t.Fatal(err)
	}

	db2, err := Open(ctx, dir, Options{})
	if err != nil {
		t.Fatalf("Open second: %v", err)
	}
	defer db2.Close()

	if _, err := os.Stat(oldBak); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("P2-20: expected >7-day pre-migration backup %s to be cleaned up, stat err=%v", oldBak, err)
	}
	if _, err := os.Stat(freshBak); err != nil {
		t.Fatalf("P2-20: expected fresh (<7-day) pre-migration backup %s to be preserved, stat err=%v", freshBak, err)
	}
}

func TestMigrateToV3_SeedsPaperNextSeqAndCreatesChildIndexes(t *testing.T) {
	ctx := context.Background()
	v1FS := initSQLWithBody(defaultInitSQL(t))

	dir := t.TempDir()
	db1, err := Open(ctx, dir, Options{Migrations: v1FS})
	if err != nil {
		t.Fatalf("Open v1: %v", err)
	}
	if _, err := db1.Writer().ExecContext(ctx, `
		INSERT INTO papers(id, seq, status, type, title, added_at, updated_at)
		VALUES ('p-5', 5, 'ok', 'article', 'Seq Five', 1000, 1000)
	`); err != nil {
		_ = db1.Close()
		t.Fatalf("seed paper: %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("Close v1: %v", err)
	}

	db3, err := Open(ctx, dir, Options{})
	if err != nil {
		t.Fatalf("Open auto-migrate to v3: %v", err)
	}
	defer db3.Close()

	if db3.SchemaVersion() != 3 {
		t.Fatalf("SchemaVersion = %d, want 3", db3.SchemaVersion())
	}

	var nextSeq string
	if err := db3.Reader().QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'papers.next_seq'`).Scan(&nextSeq); err != nil {
		t.Fatalf("read meta papers.next_seq: %v", err)
	}
	if nextSeq != "6" {
		t.Fatalf("meta papers.next_seq = %q, want %q", nextSeq, "6")
	}

	for _, idx := range []string{
		"notes_paper",
		"annotations_attachment",
		"paper_tags_tag",
		"collection_papers_paper",
		"feed_entries_paper",
		"papers_trashed",
	} {
		var cnt int
		if err := db3.Reader().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("expected index %s to exist, count=%d err=%v", idx, cnt, err)
		}
	}
}
