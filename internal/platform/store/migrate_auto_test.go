package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestAutoMigrateForwardPreservesDataAndCreatesBackup(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	baseSQL := defaultInitSQL(t)

	// 1. Initialize a v1 database with user data across FK-linked tables.
	v1FS := initSQLWithBody(baseSQL)
	db1, err := Open(ctx, dataDir, Options{Migrations: v1FS})
	if err != nil {
		t.Fatalf("Open v1: %v", err)
	}
	const paperID = "01950000-0000-7000-8000-000000000101"
	const attID = "01950000-0000-7000-8000-000000000201"
	const pdID = "01950000-0000-7000-8000-000000000301"
	for _, stmt := range []string{
		`INSERT INTO papers(id, seq, status, type, title, added_at, updated_at) VALUES ('` + paperID + `', 1, 'ok', 'article', 'Auto Migrate Paper', 1000, 1000)`,
		`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at) VALUES ('` + attID + `', '` + paperID + `', 'main', 'managed', 'p.pdf', 'application/pdf', 'abc', 10, 1000, 1000)`,
		`INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at) VALUES ('` + pdID + `', '` + attID + `', 'abc', 'pdfium', '1', 'cfg', 'ok', 1, 'art', 1000)`,
		`INSERT INTO chunks(paper_id, attachment_id, doc_id, kind, ordinal, text, token_count) VALUES ('` + paperID + `', '` + attID + `', '` + pdID + `', 'text', 0, 'hello chunk', 2)`,
	} {
		if _, err := db1.Writer().ExecContext(ctx, stmt); err != nil {
			_ = db1.Close()
			t.Fatalf("seed v1 (%s): %v", stmt, err)
		}
	}
	v1FP := db1.SchemaFingerprint()
	if err := db1.Close(); err != nil {
		t.Fatalf("Close v1: %v", err)
	}

	// 2. Define v2 (add table) + v3 (rebuild parsed_docs which chunks references with ON DELETE CASCADE).
	v2SQL := `CREATE TABLE auto_mig_notes (id TEXT PRIMARY KEY, body TEXT NOT NULL DEFAULT '');`
	v3SQL := `
CREATE TABLE parsed_docs_rebuild (
  id TEXT NOT NULL PRIMARY KEY,
  attachment_id TEXT NOT NULL REFERENCES attachments(id) ON DELETE CASCADE,
  attachment_sha256 TEXT NOT NULL,
  parser TEXT NOT NULL, parser_version TEXT NOT NULL, config_hash TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('ok','failed','empty')),
  has_sections INTEGER NOT NULL DEFAULT 0, has_coords INTEGER NOT NULL DEFAULT 0,
  has_tables INTEGER NOT NULL DEFAULT 0,   has_equations INTEGER NOT NULL DEFAULT 0,
  text_chars INTEGER NOT NULL DEFAULT 0,   pages_ok INTEGER NOT NULL DEFAULT 0,
  is_current INTEGER NOT NULL DEFAULT 0,
  artifact_dir TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  extra_note TEXT NOT NULL DEFAULT '',
  UNIQUE (attachment_id, attachment_sha256, parser, parser_version, config_hash)
);
INSERT INTO parsed_docs_rebuild (
  id, attachment_id, attachment_sha256, parser, parser_version, config_hash,
  status, has_sections, has_coords, has_tables, has_equations,
  text_chars, pages_ok, is_current, artifact_dir, created_at
)
SELECT
  id, attachment_id, attachment_sha256, parser, parser_version, config_hash,
  status, has_sections, has_coords, has_tables, has_equations,
  text_chars, pages_ok, is_current, artifact_dir, created_at
FROM parsed_docs;
DROP TABLE parsed_docs;
ALTER TABLE parsed_docs_rebuild RENAME TO parsed_docs;
CREATE UNIQUE INDEX parsed_docs_current ON parsed_docs(attachment_id) WHERE is_current = 1;
`
	v3FS := fstest.MapFS{
		"0001_init.sql":         &fstest.MapFile{Data: []byte(baseSQL)},
		"0002_add_notes.sql":    &fstest.MapFile{Data: []byte(v2SQL)},
		"0003_rebuild_docs.sql": &fstest.MapFile{Data: []byte(v3SQL)},
	}

	// 3. OpenExisting on v1 DB with v3 binary must succeed read-only without modifying bytes.
	dbPath := filepath.Join(dataDir, dbFileName)
	beforeBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile before OpenExisting: %v", err)
	}
	roDB, err := OpenExisting(ctx, dataDir, Options{Migrations: v3FS})
	if err != nil {
		t.Fatalf("OpenExisting v1 db with v3 binary: %v", err)
	}
	if roDB.SchemaVersion() != 1 || roDB.SchemaFingerprint() != v1FP {
		_ = roDB.Close()
		t.Fatalf("OpenExisting schema = (v%d, %q), want (v1, %q)", roDB.SchemaVersion(), roDB.SchemaFingerprint(), v1FP)
	}
	if err := roDB.Close(); err != nil {
		t.Fatalf("Close roDB: %v", err)
	}
	afterROBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile after OpenExisting: %v", err)
	}
	if !bytes.Equal(beforeBytes, afterROBytes) {
		t.Fatal("OpenExisting modified database bytes before Open")
	}

	// 4. Open with v3 binary automatically migrates v1 -> v3, preserves chunks, and saves backup.
	db3, err := Open(ctx, dataDir, Options{Migrations: v3FS})
	if err != nil {
		t.Fatalf("Open v3 (auto-migrate): %v", err)
	}
	defer db3.Close()

	if db3.SchemaVersion() != 3 {
		t.Fatalf("SchemaVersion = %d, want 3", db3.SchemaVersion())
	}

	var paperCount, parsedCount, chunkCount int
	if err := db3.Reader().QueryRowContext(ctx,
		`SELECT (SELECT count(*) FROM papers), (SELECT count(*) FROM parsed_docs), (SELECT count(*) FROM chunks)`,
	).Scan(&paperCount, &parsedCount, &chunkCount); err != nil {
		t.Fatalf("count migrated rows: %v", err)
	}
	if paperCount != 1 || parsedCount != 1 || chunkCount != 1 {
		t.Fatalf("migrated counts = (%d, %d, %d), want (1, 1, 1) — table rebuild must not cascade-delete chunks", paperCount, parsedCount, chunkCount)
	}

	// Verify v2 table and v3 column are usable.
	if _, err := db3.Writer().ExecContext(ctx, `INSERT INTO auto_mig_notes(id, body) VALUES ('n1', 'ok')`); err != nil {
		t.Fatalf("insert into v2 table: %v", err)
	}
	if _, err := db3.Writer().ExecContext(ctx, `UPDATE parsed_docs SET extra_note = 'migrated' WHERE id = ?`, pdID); err != nil {
		t.Fatalf("update v3 column: %v", err)
	}

	// Verify pre-migration backup exists and is a valid v1 snapshot.
	bakPath := filepath.Join(dataDir, dbFileName+".pre-v1-to-v3.bak")
	bakState, err := inspectSchema(ctx, bakPath)
	if err != nil {
		t.Fatalf("inspect pre-migration backup: %v", err)
	}
	if !bakState.hasExisting || bakState.version != 1 || bakState.fingerprint != v1FP {
		t.Fatalf("backup schema state = %+v, want v1 / %q", bakState, v1FP)
	}

	// Verify a fresh v3 DB produces the exact same fingerprint as the migrated DB.
	freshDir := t.TempDir()
	freshV3, err := Open(ctx, freshDir, Options{Migrations: v3FS})
	if err != nil {
		t.Fatalf("Open fresh v3: %v", err)
	}
	defer freshV3.Close()
	if freshV3.SchemaFingerprint() != db3.SchemaFingerprint() {
		t.Fatalf("fresh v3 fingerprint %q != migrated v3 fingerprint %q", freshV3.SchemaFingerprint(), db3.SchemaFingerprint())
	}
}

func TestAutoMigrateRollsBackOnErrorAndFKViolation(t *testing.T) {
	ctx := context.Background()
	baseSQL := defaultInitSQL(t)
	v1FS := initSQLWithBody(baseSQL)

	for _, tc := range []struct {
		name    string
		sql2    string
		wantErr string
	}{
		{
			name:    "sql syntax error",
			sql2:    "CREATE TABLE ok_before_boom (id INTEGER PRIMARY KEY); THIS IS NOT VALID SQL;",
			wantErr: "execute migration 0002_broken.sql",
		},
		{
			name:    "foreign key violation caught before commit",
			sql2:    "INSERT INTO notes(id, paper_id, body_md, created_at, updated_at) VALUES ('n-orphan', 'nonexistent-paper', 'b', 1, 1);",
			wantErr: "foreign key violations",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			db1, err := Open(ctx, dataDir, Options{Migrations: v1FS})
			if err != nil {
				t.Fatalf("Open v1: %v", err)
			}
			if _, err := db1.Writer().ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('keep', '"alive"')`); err != nil {
				_ = db1.Close()
				t.Fatalf("seed v1: %v", err)
			}
			v1FP := db1.SchemaFingerprint()
			if err := db1.Close(); err != nil {
				t.Fatalf("Close v1: %v", err)
			}

			brokenV2FS := fstest.MapFS{
				"0001_init.sql":   &fstest.MapFile{Data: []byte(baseSQL)},
				"0002_broken.sql": &fstest.MapFile{Data: []byte(tc.sql2)},
			}
			_, err = Open(ctx, dataDir, Options{Migrations: brokenV2FS})
			if err == nil {
				t.Fatal("expected broken v2 migration to fail")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q should contain %q", err.Error(), tc.wantErr)
			}
			if !strings.Contains(err.Error(), ".pre-v1-to-v2.bak") {
				t.Fatalf("error %q should mention pre-migration backup path", err.Error())
			}
			if _, statErr := os.Stat(filepath.Join(dataDir, dbFileName+".pre-v1-to-v2.bak")); statErr != nil {
				t.Fatalf("pre-migration backup missing on disk: %v", statErr)
			}

			// Original DB must still be intact at v1 and reopenable with v1FS.
			reopened, err := Open(ctx, dataDir, Options{Migrations: v1FS})
			if err != nil {
				t.Fatalf("reopen v1 after failed v2 migration: %v", err)
			}
			defer reopened.Close()
			if reopened.SchemaVersion() != 1 || reopened.SchemaFingerprint() != v1FP {
				t.Fatalf("schema after rollback = (v%d, %q), want (v1, %q)", reopened.SchemaVersion(), reopened.SchemaFingerprint(), v1FP)
			}
			var val string
			if err := reopened.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'keep'`).Scan(&val); err != nil || val != `"alive"` {
				t.Fatalf("setting after rollback = (%q, %v), want %q", val, err, `"alive"`)
			}
		})
	}
}

func TestRejectNewerSchemaVersionWithoutModifyingBytes(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	baseSQL := defaultInitSQL(t)

	v1FS := initSQLWithBody(baseSQL)
	v2FS := fstest.MapFS{
		"0001_init.sql":  &fstest.MapFile{Data: []byte(baseSQL)},
		"0002_extra.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE v2_only (id INTEGER PRIMARY KEY);`)},
	}

	db2, err := Open(ctx, dataDir, Options{Migrations: v2FS})
	if err != nil {
		t.Fatalf("Open v2: %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("Close v2: %v", err)
	}

	dbPath := filepath.Join(dataDir, dbFileName)
	beforeBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile before: %v", err)
	}

	_, err = Open(ctx, dataDir, Options{Migrations: v1FS})
	if !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("Open v2 db with v1 binary: err = %v, want ErrSchemaMismatch", err)
	}
	if !strings.Contains(err.Error(), "newer than supported version") {
		t.Fatalf("expected downgrade message, got %q", err.Error())
	}

	afterBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile after: %v", err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("v1 binary modified v2 database bytes on downgrade rejection")
	}
}

func TestRestoreUpgradesOlderBackupAndRejectsNewerBackup(t *testing.T) {
	ctx := context.Background()
	baseSQL := defaultInitSQL(t)
	v1FS := initSQLWithBody(baseSQL)
	v2FS := fstest.MapFS{
		"0001_init.sql":  &fstest.MapFile{Data: []byte(baseSQL)},
		"0002_extra.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE v2_restored_check (id TEXT PRIMARY KEY);`)},
	}

	// Create a v1 backup.
	srcData := t.TempDir()
	srcLib := t.TempDir()
	db1, err := Open(ctx, srcData, Options{Migrations: v1FS})
	if err != nil {
		t.Fatalf("Open v1: %v", err)
	}
	if _, err := db1.Writer().ExecContext(ctx, `INSERT INTO papers(id, seq, status, type, title, added_at, updated_at) VALUES ('p1', 1, 'ok', 'article', 'Restored Paper', 1000, 1000)`); err != nil {
		_ = db1.Close()
		t.Fatalf("seed paper: %v", err)
	}
	v1BackupDir := filepath.Join(t.TempDir(), "bkp-v1")
	if _, err := db1.Backup(ctx, BackupOptions{DestDir: v1BackupDir, LibraryDir: srcLib}); err != nil {
		_ = db1.Close()
		t.Fatalf("Backup v1: %v", err)
	}
	_ = db1.Close()

	// Restore v1 backup using v2 binary -> succeeds and automatically upgrades to v2.
	restoredData := filepath.Join(t.TempDir(), "restored-v2")
	restoredLib := filepath.Join(t.TempDir(), "restored-v2-lib")
	if err := Restore(ctx, v1BackupDir, restoredData, RestoreOptions{
		LibraryDir: restoredLib,
		Migrations: v2FS,
	}); err != nil {
		t.Fatalf("Restore v1 backup with v2 binary: %v", err)
	}

	db2, err := Open(ctx, restoredData, Options{Migrations: v2FS})
	if err != nil {
		t.Fatalf("Open restored v2 db: %v", err)
	}
	if db2.SchemaVersion() != 2 {
		_ = db2.Close()
		t.Fatalf("restored SchemaVersion = %d, want 2", db2.SchemaVersion())
	}
	var title string
	if err := db2.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = 'p1'`).Scan(&title); err != nil || title != "Restored Paper" {
		_ = db2.Close()
		t.Fatalf("restored paper = (%q, %v), want Restored Paper", title, err)
	}
	if _, err := db2.Writer().ExecContext(ctx, `INSERT INTO v2_restored_check(id) VALUES ('ok')`); err != nil {
		_ = db2.Close()
		t.Fatalf("v2 table missing after restore upgrade: %v", err)
	}

	// Create a v2 backup and verify v1 binary rejects restoring it.
	v2BackupDir := filepath.Join(t.TempDir(), "bkp-v2")
	if _, err := db2.Backup(ctx, BackupOptions{DestDir: v2BackupDir, LibraryDir: restoredLib}); err != nil {
		_ = db2.Close()
		t.Fatalf("Backup v2: %v", err)
	}
	_ = db2.Close()

	err = Restore(ctx, v2BackupDir, filepath.Join(t.TempDir(), "reject-v1"), RestoreOptions{
		LibraryDir: filepath.Join(t.TempDir(), "reject-v1-lib"),
		Migrations: v1FS,
	})
	if !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("Restore v2 backup with v1 binary: err = %v, want ErrSchemaMismatch", err)
	}
}

func TestAutoMigrateRefusesWhileSharedLockHeld(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	baseSQL := defaultInitSQL(t)
	v1FS := initSQLWithBody(baseSQL)
	v2FS := fstest.MapFS{
		"0001_init.sql":  &fstest.MapFile{Data: []byte(baseSQL)},
		"0002_extra.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE v2_lock_test (id INTEGER PRIMARY KEY);`)},
	}

	db1, err := Open(ctx, dataDir, Options{Migrations: v1FS})
	if err != nil {
		t.Fatalf("Open v1: %v", err)
	}
	defer db1.Close()

	// While db1 holds a shared lock, v2 Open must fail with ErrLockBusy instead of mutating.
	_, err = Open(ctx, dataDir, Options{Migrations: v2FS})
	if !errors.Is(err, ErrLockBusy) {
		t.Fatalf("Open v2 while v1 holds shared lock: err = %v, want ErrLockBusy", err)
	}
}
