package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/signalridge/armari/migrations"
)

func cloneBackupManifest(t *testing.T, srcBackup string, mutate func(*Manifest)) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "cloned-backup")
	if err := os.CopyFS(dst, os.DirFS(srcBackup)); err != nil {
		t.Fatalf("CopyFS: %v", err)
	}
	manifestPath := filepath.Join(dst, manifestFileName)
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	mutate(&m)
	updated, err := json.MarshalIndent(&m, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := os.WriteFile(manifestPath, updated, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return dst
}

func initSQLWithBody(body string) fs.FS {
	return fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: []byte(body)},
	}
}

func defaultInitSQL(t *testing.T) string {
	t.Helper()
	raw, err := fs.ReadFile(migrations.FS, "0001_init.sql")
	if err != nil {
		t.Fatalf("read 0001_init.sql: %v", err)
	}
	return string(raw)
}

func TestNewDatabaseWritesFingerprintAndMergedSchema(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open fresh db: %v", err)
	}
	defer db.Close()

	var fp string
	if err := db.Reader().QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'schema_fingerprint'").Scan(&fp); err != nil {
		t.Fatalf("read meta.schema_fingerprint: %v", err)
	}
	if len(fp) != 64 {
		t.Fatalf("meta.schema_fingerprint = %q (len=%d), want 64-char sha256 hex", fp, len(fp))
	}
	if db.SchemaFingerprint() != fp {
		t.Fatalf("db.SchemaFingerprint() = %q, want %q", db.SchemaFingerprint(), fp)
	}

	// Verify tables and indexes merged from former 0002-0005 exist.
	for _, wantName := range []string{
		"remotes",
		"sync_conflicts",
		"pending_file_deletes",
		"attachments_paper_type",
		"paper_docs_paper",
		"paper_docs_ok_seq",
		"paper_body_fts",
		"paper_body_vocab",
		"paper_embeddings",
		"sched_jobs",
		"sched_jobs_paper",
		"sched_embed_dispositions",
		"sched_paper_cancels",
	} {
		var count int
		if err := db.Reader().QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name = ?", wantName).Scan(&count); err != nil {
			t.Fatalf("check sqlite_master for %s: %v", wantName, err)
		}
		if count != 1 {
			t.Fatalf("expected %s in sqlite_master, count = %d", wantName, count)
		}
	}

	// Re-opening the same DB with default migrations succeeds.
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db2, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("re-open db: %v", err)
	}
	_ = db2.Close()
}

func TestCommentAndWhitespaceChangesDoNotTriggerMismatch(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	baseSQL := defaultInitSQL(t)
	db, err := Open(ctx, dataDir, Options{Migrations: initSQLWithBody(baseSQL)})
	if err != nil {
		t.Fatalf("Open base: %v", err)
	}
	baseFP := db.SchemaFingerprint()
	if err := db.Close(); err != nil {
		t.Fatalf("Close base: %v", err)
	}

	commentedSQL := "-- leading comment\n\n/* block\n   comment\n   with -- inside */\n" +
		strings.Replace(baseSQL, "CREATE TABLE papers (", "CREATE   TABLE\t/* inline */ papers (", 1) +
		"\n-- trailing comment\n"

	db2, err := Open(ctx, dataDir, Options{Migrations: initSQLWithBody(commentedSQL)})
	if err != nil {
		t.Fatalf("Open with comments/whitespace changes failed: %v", err)
	}
	defer db2.Close()
	if db2.SchemaFingerprint() != baseFP {
		t.Fatalf("fingerprint changed on comment-only edit: got %q, want %q", db2.SchemaFingerprint(), baseFP)
	}
}

func TestRejectOldOrMismatchedSchemaWithoutModifyingBytes(t *testing.T) {
	ctx := context.Background()

	t.Run("mismatched fingerprint", func(t *testing.T) {
		dataDir := t.TempDir()
		baseSQL := defaultInitSQL(t)
		db, err := Open(ctx, dataDir, Options{Migrations: initSQLWithBody(baseSQL)})
		if err != nil {
			t.Fatalf("Open base: %v", err)
		}
		if _, err := db.Writer().ExecContext(ctx, "INSERT INTO settings(key, value) VALUES ('keep', '\"yes\"')"); err != nil {
			t.Fatalf("insert setting: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		dbPath := filepath.Join(dataDir, dbFileName)
		beforeBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile before: %v", err)
		}
		beforeEntries, err := os.ReadDir(dataDir)
		if err != nil {
			t.Fatalf("ReadDir before: %v", err)
		}

		changedSQL := baseSQL + "\nCREATE TABLE extra_dev_table (id INTEGER PRIMARY KEY);\n"
		_, err = Open(ctx, dataDir, Options{Migrations: initSQLWithBody(changedSQL)})
		if !errors.Is(err, ErrSchemaMismatch) {
			t.Fatalf("Open with changed schema: err = %v, want ErrSchemaMismatch", err)
		}
		if !strings.Contains(err.Error(), dataDir) {
			t.Fatalf("ErrSchemaMismatch error %q should mention dataDir %q", err.Error(), dataDir)
		}

		if _, err := OpenExisting(ctx, dataDir, Options{Migrations: initSQLWithBody(changedSQL)}); !errors.Is(err, ErrSchemaMismatch) {
			t.Fatalf("OpenExisting with changed schema: err = %v, want ErrSchemaMismatch", err)
		}

		afterBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile after: %v", err)
		}
		if !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatalf("database bytes changed after ErrSchemaMismatch (before=%d after=%d)", len(beforeBytes), len(afterBytes))
		}
		afterEntries, err := os.ReadDir(dataDir)
		if err != nil {
			t.Fatalf("ReadDir after: %v", err)
		}
		beforeNames := make(map[string]struct{}, len(beforeEntries))
		for _, e := range beforeEntries {
			beforeNames[e.Name()] = struct{}{}
		}
		for _, e := range afterEntries {
			if _, existed := beforeNames[e.Name()]; existed {
				continue
			}
			// Regular read-only SQLite open on a WAL-mode database may create
			// empty coordination sidecars (-wal/-shm) without writing data.
			if e.Name() == dbFileName+"-shm" {
				continue
			}
			if e.Name() == dbFileName+"-wal" {
				if info, iErr := e.Info(); iErr == nil && info.Size() == 0 {
					continue
				}
			}
			t.Fatalf("unexpected file created in dataDir: %s", e.Name())
		}
	})

	t.Run("legacy dev database without schema_fingerprint", func(t *testing.T) {
		dataDir := t.TempDir()
		dbPath := filepath.Join(dataDir, dbFileName)

		rawDB, err := sql.Open("sqlite", buildDSN(dbPath, dsnModeRestoreStaging))
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, defaultInitSQL(t)); err != nil {
			_ = rawDB.Close()
			t.Fatalf("exec init sql: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES ('schema_version', '1')"); err != nil {
			_ = rawDB.Close()
			t.Fatalf("insert schema_version: %v", err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("close rawDB: %v", err)
		}

		beforeBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile before: %v", err)
		}

		_, err = Open(ctx, dataDir, Options{})
		if !errors.Is(err, ErrSchemaMismatch) {
			t.Fatalf("Open legacy db without fingerprint: err = %v, want ErrSchemaMismatch", err)
		}
		if !strings.Contains(err.Error(), dataDir) {
			t.Fatalf("ErrSchemaMismatch error %q should mention dataDir %q", err.Error(), dataDir)
		}

		afterBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile after: %v", err)
		}
		if !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatalf("legacy database bytes modified on rejected Open")
		}
	})
}

func TestRestoreRejectsFingerprintMismatchWithoutModifyingEitherSide(t *testing.T) {
	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backup")

	baseSQL := defaultInitSQL(t)
	db, err := Open(ctx, srcData, Options{Migrations: initSQLWithBody(baseSQL)})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	manifest, err := db.Backup(ctx, BackupOptions{DestDir: backupDir, LibraryDir: srcLib})
	if err != nil {
		_ = db.Close()
		t.Fatalf("Backup: %v", err)
	}
	_ = db.Close()
	if manifest.SchemaFingerprint == "" {
		t.Fatal("manifest.SchemaFingerprint is empty")
	}

	manifestPath := filepath.Join(backupDir, manifestFileName)
	backupManifestBefore, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read backup manifest before: %v", err)
	}
	backupDBBefore, err := os.ReadFile(filepath.Join(backupDir, dbFileName))
	if err != nil {
		t.Fatalf("read backup db before: %v", err)
	}

	// 1. Target binary has a different schema fingerprint -> Restore rejects without creating target dirs.
	changedSQL := baseSQL + "\nCREATE TABLE newer_table (id INTEGER PRIMARY KEY);\n"
	targetParent := t.TempDir()
	newDataDir := filepath.Join(targetParent, "restored-data")
	newLibDir := filepath.Join(targetParent, "restored-lib")
	err = Restore(ctx, backupDir, newDataDir, RestoreOptions{
		LibraryDir: newLibDir,
		Migrations: initSQLWithBody(changedSQL),
	})
	if !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("Restore mismatched schema: err = %v, want ErrSchemaMismatch", err)
	}
	if _, statErr := os.Stat(newDataDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("newDataDir should not exist after rejected restore, stat err = %v", statErr)
	}
	if _, statErr := os.Stat(newLibDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("newLibDir should not exist after rejected restore, stat err = %v", statErr)
	}

	backupManifestAfter, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read backup manifest after: %v", err)
	}
	if !bytes.Equal(backupManifestBefore, backupManifestAfter) {
		t.Fatal("backup manifest was modified on rejected restore")
	}
	backupDBAfter, err := os.ReadFile(filepath.Join(backupDir, dbFileName))
	if err != nil {
		t.Fatalf("read backup db after: %v", err)
	}
	if !bytes.Equal(backupDBBefore, backupDBAfter) {
		t.Fatal("backup db was modified on rejected restore")
	}

	// 2. Spoofed manifest fingerprint (mismatch with snapshot DB) -> rejected.
	spoofedDir := cloneBackupManifest(t, backupDir, func(m *Manifest) {
		m.SchemaFingerprint = strings.Repeat("0", 64)
	})
	err = Restore(ctx, spoofedDir, filepath.Join(t.TempDir(), "d-spoof"), RestoreOptions{
		LibraryDir: filepath.Join(t.TempDir(), "l-spoof"),
		Migrations: initSQLWithBody(baseSQL),
	})
	if !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("Restore spoofed manifest fingerprint: err = %v, want ErrSchemaMismatch", err)
	}

	// 3. Missing manifest fingerprint (legacy backup) -> rejected.
	missingFPDir := cloneBackupManifest(t, backupDir, func(m *Manifest) {
		m.SchemaFingerprint = ""
	})
	err = Restore(ctx, missingFPDir, filepath.Join(t.TempDir(), "d-missing"), RestoreOptions{
		LibraryDir: filepath.Join(t.TempDir(), "l-missing"),
		Migrations: initSQLWithBody(baseSQL),
	})
	if !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("Restore missing manifest fingerprint: err = %v, want ErrSchemaMismatch", err)
	}
}

func TestLoadMigrationsAcceptsContiguousAndRejectsGaps(t *testing.T) {
	ctx := context.Background()
	fsValid := fstest.MapFS{
		"0001_init.sql":  &fstest.MapFile{Data: []byte(defaultInitSQL(t))},
		"0002_extra.sql": &fstest.MapFile{Data: []byte("CREATE TABLE extra (id INTEGER PRIMARY KEY);")},
	}
	db, err := Open(ctx, t.TempDir(), Options{Migrations: fsValid})
	if err != nil {
		t.Fatalf("expected Open to accept contiguous migration 0002_extra.sql, got %v", err)
	}
	if db.SchemaVersion() != 2 {
		_ = db.Close()
		t.Fatalf("SchemaVersion = %d, want 2", db.SchemaVersion())
	}
	_ = db.Close()

	fsGap := fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: []byte(defaultInitSQL(t))},
		"0003_gap.sql":  &fstest.MapFile{Data: []byte("CREATE TABLE gap (id INTEGER PRIMARY KEY);")},
	}
	if _, err := Open(ctx, t.TempDir(), Options{Migrations: fsGap}); err == nil {
		t.Fatal("expected Open to reject non-contiguous migration file 0003_gap.sql")
	}
}

func TestNormalizeSchemaSQLPreservesQuotedLiterals(t *testing.T) {
	sqlA := `CREATE TABLE demo (id TEXT PRIMARY KEY DEFAULT '-- not a comment /* keep */', note TEXT DEFAULT 'a  b'); -- strip`
	sqlB := `
		/* block comment */
		CREATE   TABLE   demo (
			id TEXT PRIMARY KEY DEFAULT '-- not a comment /* keep */',
			note TEXT DEFAULT 'a  b'
		);
	`
	if gotA, gotB := schemaFingerprint(sqlA), schemaFingerprint(sqlB); gotA != gotB {
		t.Fatalf("expected identical fingerprint despite comment/whitespace edits: %q != %q", gotA, gotB)
	}

	sqlChangedLiteral := `CREATE TABLE demo (id TEXT PRIMARY KEY DEFAULT '-- changed', note TEXT DEFAULT 'a  b');`
	if schemaFingerprint(sqlA) == schemaFingerprint(sqlChangedLiteral) {
		t.Fatal("changing text inside quoted string literal must change fingerprint")
	}
}

func TestInspectSchemaReadsActiveWALWithoutImmutable(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	dbPath := filepath.Join(dataDir, dbFileName)
	wantFP := db.SchemaFingerprint()
	wantVer := db.SchemaVersion()
	state, err := inspectSchema(ctx, dbPath)
	if err != nil {
		t.Fatalf("inspectSchema with active DB: %v", err)
	}
	if !state.hasExisting || state.fingerprint != wantFP || state.version != wantVer {
		t.Fatalf("inspectSchema = %+v, want (hasExisting=true, version=%d, fp=%q)", state, wantVer, wantFP)
	}
}
