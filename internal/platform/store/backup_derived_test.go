package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackupClearsDerivedDataAndRestoreMarksRebuild(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	paperID := "0193a7c2-0000-7000-8000-000000000051"
	relPath := "papers/51/" + paperID + "/paper.pdf"
	absPath := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	pdfBytes := []byte("%PDF-1.4\nimportant-3-doc\n")
	if err := os.WriteFile(absPath, pdfBytes, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	sum := sha256.Sum256(pdfBytes)
	sha := hex.EncodeToString(sum[:])

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		stmts := []struct {
			q    string
			args []any
		}{
			// §5.2 user data
			{`INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, 1, 'User Paper', 1000, 1000)`, []any{paperID}},
			{`INSERT INTO creators(id, family, given) VALUES ('c1', 'Doe', 'Jane')`, nil},
			{`INSERT INTO paper_creators(paper_id, creator_id, role, position) VALUES (?, 'c1', 'author', 0)`, []any{paperID}},
			{`INSERT INTO tags(id, name) VALUES ('t1', 'ml')`, nil},
			{`INSERT INTO paper_tags(paper_id, tag_id, source) VALUES (?, 't1', 'user')`, []any{paperID}},
			{`INSERT INTO collections(id, name, position) VALUES ('col1', 'Reading', 0)`, nil},
			{`INSERT INTO collection_papers(collection_id, paper_id) VALUES ('col1', ?)`, []any{paperID}},
			{`INSERT INTO smart_filters(id, name, query) VALUES ('sf1', 'Unread', 'read:unread')`, nil},
			{`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES ('att-1', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)`, []any{paperID, relPath, sha, len(pdfBytes)}},
			{`INSERT INTO notes(id, paper_id, body_md, created_at, updated_at) VALUES ('n1', ?, 'My important note', 1000, 1000)`, []any{paperID}},
			{`INSERT INTO annotations(id, attachment_id, type, text, comment, page_index, rects, sort_index, created_at, updated_at) VALUES ('a1', 'att-1', 'highlight', 'quote', 'My annotation', 0, '[{"x":1,"y":2}]', '001', 1000, 1000)`, nil},
			{`INSERT INTO extraction_schemas(id, name, version, json_schema, instructions, builtin) VALUES ('card', 'Paper Card', 1, '{}', 'extract', 1)`, nil},
			{`INSERT INTO extraction_edits(paper_id, schema_id, path, op, value, schema_version, updated_at) VALUES (?, 'card', 'summary', 'set', '"user edited summary"', 1, 1000)`, []any{paperID}},
			{`INSERT INTO settings(key, value) VALUES ('ui.theme', 'light')`, nil},
			// §5.3 derived data
			{`INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at) VALUES ('pd1', 'att-1', ?, 'pdftext', '1.0', 'h1', 'ok', 1, 'derived/missing-in-backup', 1000)`, []any{sha}},
			{`INSERT INTO refs(id, paper_id, ordinal, raw) VALUES ('r1', ?, 1, 'Ref 1')`, []any{paperID}},
			{`INSERT INTO chunks(id, paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, token_count) VALUES (1, ?, 'att-1', 'pd1', 'text', 'Intro', 0, 'hello derived chunk', 3)`, []any{paperID}},
			{`INSERT INTO chunk_fts(rowid, text) VALUES (1, 'hello derived chunk')`, nil},
			{`INSERT INTO paper_fts(rowid, title, creators, abstract, venue, tags, notes) VALUES (1, 'User Paper', 'Doe', '', '', 'ml', 'My important note')`, nil},
			{`INSERT INTO embedding_models(id, provider, name, native_dim, dim, quantization, active) VALUES ('m1', 'ollama', 'nomic', 768, 768, 'float32', 1)`, nil},
			{`INSERT INTO embeddings(chunk_id, model_id, input_hash, vec) VALUES (1, 'm1', 'ih1', X'01020304')`, nil},
			{`INSERT INTO extractions(id, paper_id, schema_id, schema_version, model, input_hash, data, evidence, created_at) VALUES ('ex1', ?, 'card', 1, 'gpt', 'ih', '{}', '[]', 1000)`, []any{paperID}},
			{`INSERT INTO remotes(id, kind, url, branch, options, enabled, revision, last_sync_at, last_sync_rev, created_at) VALUES ('r-other-machine', 'git', 'file:///x', 'main', '{}', 1, 1, 1000, 'rev-synced', 1000)`, nil},
			{`INSERT INTO meta(key, value) VALUES ('sync:git_imported_rev:r-other-machine', 'rev-synced')`, nil},
			{`INSERT INTO sync_materialization_journal(remote_id, revision, stage_dir, plan_json, created_at) VALUES ('r-other-machine', 'rev1', '/other/machine/stage', '{}', 1000)`, nil},
			{`INSERT INTO sched_jobs(river_job_id, kind, doc_key, paper_id, dedupe_key, created_at, updated_at) VALUES (1, 'parse.builtin', ?, ?, 'dk1', 1000, 1000)`, []any{paperID, paperID}},
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s.q, s.args...); err != nil {
				return fmt.Errorf("%s: %w", s.q, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	backupDir := filepath.Join(t.TempDir(), "backup")
	manifest, err := db.Backup(ctx, BackupOptions{DestDir: backupDir, LibraryDir: libDir})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if !manifest.Verification.OK {
		t.Fatalf("manifest verification not OK: %+v", manifest.Verification)
	}

	derivedTables := []string{
		"parsed_docs", "refs", "chunks", "chunk_fts", "paper_fts",
		"embedding_models", "embeddings", "extractions", "sched_jobs", "cloud_parse_jobs",
		"sync_materialization_journal",
	}
	checkTables := func(label string, qdb *sql.DB) {
		t.Helper()
		var rev sql.NullString
		if err := qdb.QueryRowContext(ctx, "SELECT last_sync_rev FROM remotes WHERE id = 'r-other-machine'").Scan(&rev); err != nil || rev.Valid {
			t.Fatalf("%s remote sync cursor = %v (err %v), want NULL", label, rev, err)
		}
		var n int
		if err := qdb.QueryRowContext(ctx, "SELECT count(*) FROM meta WHERE key LIKE 'sync:git_imported_rev%'").Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s git import marker rows = %d (err %v), want 0", label, n, err)
		}
		for _, tbl := range derivedTables {
			var cnt int
			if err := qdb.QueryRowContext(ctx, "SELECT count(*) FROM "+tbl).Scan(&cnt); err != nil {
				t.Fatalf("%s count %s: %v", label, tbl, err)
			}
			if cnt != 0 {
				t.Fatalf("%s derived table %s has %d rows, want 0", label, tbl, cnt)
			}
		}
		for _, check := range []struct {
			table string
			want  int
		}{
			{"papers", 1}, {"creators", 1}, {"paper_creators", 1},
			{"tags", 1}, {"paper_tags", 1}, {"collections", 1}, {"collection_papers", 1},
			{"smart_filters", 1}, {"attachments", 1}, {"notes", 1}, {"annotations", 1},
			{"extraction_schemas", 1}, {"extraction_edits", 1},
		} {
			var cnt int
			if err := qdb.QueryRowContext(ctx, "SELECT count(*) FROM "+check.table).Scan(&cnt); err != nil {
				t.Fatalf("%s count %s: %v", label, check.table, err)
			}
			if cnt != check.want {
				t.Fatalf("%s user table %s has %d rows, want %d", label, check.table, cnt, check.want)
			}
		}
	}

	// Verify backup snapshot DB has cleared derived tables and preserved user tables.
	snapDB, err := sql.Open("sqlite", buildDSN(filepath.Join(backupDir, dbFileName), dsnModeReadOnlyRaw))
	if err != nil {
		t.Fatalf("open backup snapDB: %v", err)
	}
	checkTables("backup", snapDB)
	_ = snapDB.Close()

	// Restore and verify restored DB has cleared derived tables, preserved user tables, and rebuild marker.
	restoredData := filepath.Join(t.TempDir(), "restored-data")
	restoredLib := filepath.Join(t.TempDir(), "restored-lib")
	if err := Restore(ctx, backupDir, restoredData, RestoreOptions{LibraryDir: restoredLib}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	rdb, err := Open(ctx, restoredData, Options{})
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	defer rdb.Close()
	checkTables("restored", rdb.Reader())

	var noteBody, annComment, editVal, themeVal, rebuildVal string
	if err := rdb.Reader().QueryRowContext(ctx, "SELECT body_md FROM notes WHERE id = 'n1'").Scan(&noteBody); err != nil {
		t.Fatalf("read note: %v", err)
	}
	if noteBody != "My important note" {
		t.Fatalf("note = %q, want My important note", noteBody)
	}
	if err := rdb.Reader().QueryRowContext(ctx, "SELECT comment FROM annotations WHERE id = 'a1'").Scan(&annComment); err != nil {
		t.Fatalf("read annotation: %v", err)
	}
	if annComment != "My annotation" {
		t.Fatalf("annotation = %q, want My annotation", annComment)
	}
	if err := rdb.Reader().QueryRowContext(ctx, "SELECT value FROM extraction_edits WHERE paper_id = ?", paperID).Scan(&editVal); err != nil {
		t.Fatalf("read extraction_edit: %v", err)
	}
	if editVal != `"user edited summary"` {
		t.Fatalf("extraction_edit = %q", editVal)
	}
	if err := rdb.Reader().QueryRowContext(ctx, "SELECT value FROM settings WHERE key = 'ui.theme'").Scan(&themeVal); err != nil {
		t.Fatalf("read ui.theme: %v", err)
	}
	if themeVal != "light" {
		t.Fatalf("ui.theme = %q, want light", themeVal)
	}
	if err := rdb.Reader().QueryRowContext(ctx, "SELECT value FROM settings WHERE key = 'restore.needs_rebuild'").Scan(&rebuildVal); err != nil {
		t.Fatalf("read restore.needs_rebuild: %v", err)
	}
	if rebuildVal != "1" {
		t.Fatalf("restore.needs_rebuild = %q, want 1", rebuildVal)
	}

	// Verify idempotent rebuild flag consumption (failure keeps '1', success clears to '0', repeat is a no-op).
	needs, err := rdb.NeedsRebuild(ctx)
	if err != nil || !needs {
		t.Fatalf("NeedsRebuild = (%v, %v), want (true, nil)", needs, err)
	}
	consumed, err := rdb.ConsumeRebuildFlag(ctx, func(tx *sql.Tx) error {
		return errors.New("transient enqueue error")
	})
	if err == nil || consumed {
		t.Fatalf("expected ConsumeRebuildFlag error on callback failure, got consumed=%v err=%v", consumed, err)
	}
	needs, err = rdb.NeedsRebuild(ctx)
	if err != nil || !needs {
		t.Fatalf("NeedsRebuild after failed consume = (%v, %v), want (true, nil)", needs, err)
	}
	calls := 0
	consumed, err = rdb.ConsumeRebuildFlag(ctx, func(tx *sql.Tx) error {
		calls++
		return nil
	})
	if err != nil || !consumed || calls != 1 {
		t.Fatalf("ConsumeRebuildFlag = (%v, %v) calls=%d, want (true, nil) calls=1", consumed, err, calls)
	}
	consumed2, err := rdb.ConsumeRebuildFlag(ctx, func(tx *sql.Tx) error {
		calls++
		return nil
	})
	if err != nil || consumed2 || calls != 1 {
		t.Fatalf("second ConsumeRebuildFlag = (%v, %v) calls=%d, want (false, nil) calls=1", consumed2, err, calls)
	}
}

func TestSpec132CrossProcessBackupAndRestore(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Seed an initial paper with note, annotation, extraction_edit, and derived state.
	p0 := "0193a7c2-0000-7000-8000-000000000100"
	rel0 := "papers/00/" + p0 + "/p0.pdf"
	abs0 := filepath.Join(libDir, filepath.FromSlash(rel0))
	if err := os.MkdirAll(filepath.Dir(abs0), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	b0 := []byte("%PDF-1.4\np0-with-annotations-and-notes\n")
	if err := os.WriteFile(abs0, b0, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	s0 := sha256.Sum256(b0)
	sha0 := hex.EncodeToString(s0[:])

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'Initial Paper', 1000, 1000)
		`, p0); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-0', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 1000, 'ok', 1000)
		`, p0, rel0, sha0, len(b0)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO notes(id, paper_id, body_md, created_at, updated_at)
			VALUES ('note-0', ?, 'Initial note', 1000, 1000)
		`, p0); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO annotations(id, attachment_id, type, text, comment, page_index, rects, sort_index, created_at, updated_at)
			VALUES ('ann-0', 'att-0', 'highlight', 'abstract', 'Initial annotation', 0, '[{"x":1,"y":1}]', '00001', 1000, 1000)
		`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO extraction_edits(paper_id, schema_id, path, op, value, schema_version, updated_at)
			VALUES (?, 'paper_card', 'venue', 'set', '"ICML"', 1, 1000)
		`, p0); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
			VALUES ('pd-0', 'att-0', ?, 'pdftext', '1.0', 'cfg', 'ok', 1, 'derived/p0', 1000)
		`, sha0); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed p0: %v", err)
	}

	// Start concurrent import writes while taking Backup 1 mid-import.
	var seq atomic.Int64
	seq.Store(1)
	stopWrite := make(chan struct{})
	batchReady := make(chan struct{})
	var writerErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopWrite:
				return
			default:
			}
			n := seq.Add(1)
			pid := fmt.Sprintf("0193a7c2-0000-7000-8000-%012x", n)
			aid := fmt.Sprintf("att-imp-%d", n)
			rel := fmt.Sprintf("papers/%s/%s/p-%d.pdf", paperShard(pid), pid, n)
			abs := filepath.Join(libDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				writerErr = err
				return
			}
			data := []byte(fmt.Sprintf("%%PDF-1.4\nimport-%d\n", n))
			if err := os.WriteFile(abs, data, 0o644); err != nil {
				writerErr = err
				return
			}
			sum := sha256.Sum256(data)
			sha := hex.EncodeToString(sum[:])
			if err := db.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO papers(id, seq, title, added_at, updated_at)
					VALUES (?, ?, ?, 2000, 2000)
				`, pid, n, fmt.Sprintf("Imported %d", n)); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `
					INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
					VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 2000, 'ok', 2000)
				`, aid, pid, rel, sha, len(data))
				return err
			}); err != nil {
				writerErr = err
				return
			}
			if n == 6 {
				close(batchReady)
			}
		}
	}()

	<-batchReady
	backupDir1 := filepath.Join(t.TempDir(), "backup-1")
	m1, err := db.Backup(ctx, BackupOptions{DestDir: backupDir1, LibraryDir: libDir})
	time.Sleep(20 * time.Millisecond)
	close(stopWrite)
	wg.Wait()
	if writerErr != nil {
		t.Fatalf("concurrent writer: %v", writerErr)
	}
	if err != nil || !m1.Verification.OK {
		t.Fatalf("Backup 1 failed: err=%v ver=%+v", err, m1.Verification)
	}

	// Second OS process opens the same store (shared lock) and commits another paper + note + annotation + edit.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		envLockHelperMode+"=commit-paper",
		envLockHelperDir+"="+dataDir,
		envLockHelperLib+"="+libDir,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child commit-paper failed: %v (%s)", err, out)
	}

	// Take Backup 2 after second process committed.
	backupDir2 := filepath.Join(t.TempDir(), "backup-2")
	m2, err := db.Backup(ctx, BackupOptions{DestDir: backupDir2, LibraryDir: libDir})
	if err != nil || !m2.Verification.OK {
		t.Fatalf("Backup 2 failed: err=%v ver=%+v", err, m2.Verification)
	}

	// Restore both backups to separate empty directories and verify contents, hashes, notes, annotations, rebuild marker.
	verifyRestored := func(bDir string, expectProc2 bool) {
		t.Helper()
		rData := filepath.Join(t.TempDir(), "r-data")
		rLib := filepath.Join(t.TempDir(), "r-lib")
		if err := Restore(ctx, bDir, rData, RestoreOptions{LibraryDir: rLib}); err != nil {
			t.Fatalf("Restore(%s): %v", bDir, err)
		}
		rdb, err := Open(ctx, rData, Options{})
		if err != nil {
			t.Fatalf("Open(%s): %v", rData, err)
		}
		defer rdb.Close()

		// All attachments exist on disk and match SHA-256.
		rows, err := rdb.Reader().QueryContext(ctx, "SELECT id, path, sha256 FROM attachments WHERE link_mode = 'managed'")
		if err != nil {
			t.Fatalf("query attachments: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, rel, wantSHA string
			if err := rows.Scan(&id, &rel, &wantSHA); err != nil {
				t.Fatalf("scan attachment: %v", err)
			}
			gotSHA, _, err := fileSHA256AndSize(filepath.Join(rLib, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatalf("read restored attachment %s: %v", id, err)
			}
			if gotSHA != wantSHA {
				t.Fatalf("attachment %s sha = %s, want %s", id, gotSHA, wantSHA)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}

		// Notes and annotations from initial paper are readable.
		var n0, a0 string
		if err := rdb.Reader().QueryRowContext(ctx, "SELECT body_md FROM notes WHERE id = 'note-0'").Scan(&n0); err != nil || n0 != "Initial note" {
			t.Fatalf("note-0 = %q, err=%v", n0, err)
		}
		if err := rdb.Reader().QueryRowContext(ctx, "SELECT comment FROM annotations WHERE id = 'ann-0'").Scan(&a0); err != nil || a0 != "Initial annotation" {
			t.Fatalf("ann-0 = %q, err=%v", a0, err)
		}

		var proc2Notes int
		if err := rdb.Reader().QueryRowContext(ctx, "SELECT count(*) FROM notes WHERE id = 'note-proc2'").Scan(&proc2Notes); err != nil {
			t.Fatalf("count note-proc2: %v", err)
		}
		if expectProc2 && proc2Notes != 1 {
			t.Fatalf("Backup 2 restored DB missing Process 2 note")
		}
		if !expectProc2 && proc2Notes != 0 {
			t.Fatalf("Backup 1 restored DB unexpectedly has Process 2 note")
		}
		if expectProc2 {
			var p2Ann, p2Edit string
			if err := rdb.Reader().QueryRowContext(ctx, "SELECT comment FROM annotations WHERE id = 'ann-proc2'").Scan(&p2Ann); err != nil || p2Ann != "Process 2 annotation comment" {
				t.Fatalf("ann-proc2 = %q, err=%v", p2Ann, err)
			}
			if err := rdb.Reader().QueryRowContext(ctx, "SELECT value FROM extraction_edits WHERE paper_id = '0193a7c2-0000-7000-9000-000000000200'").Scan(&p2Edit); err != nil || p2Edit != `"Edited by Proc 2"` {
				t.Fatalf("edit-proc2 = %q, err=%v", p2Edit, err)
			}
		}

		var pdCount int
		if err := rdb.Reader().QueryRowContext(ctx, "SELECT count(*) FROM parsed_docs").Scan(&pdCount); err != nil {
			t.Fatalf("count parsed_docs: %v", err)
		}
		if pdCount != 0 {
			t.Fatalf("parsed_docs count = %d, want 0", pdCount)
		}
		var rebuild string
		if err := rdb.Reader().QueryRowContext(ctx, "SELECT value FROM settings WHERE key = 'restore.needs_rebuild'").Scan(&rebuild); err != nil || rebuild != "1" {
			t.Fatalf("restore.needs_rebuild = %q, err=%v", rebuild, err)
		}
	}

	verifyRestored(backupDir1, false)
	verifyRestored(backupDir2, true)
}
