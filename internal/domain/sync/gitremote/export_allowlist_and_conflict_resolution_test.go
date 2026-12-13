package gitremote

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
	"github.com/signalridge/armari/internal/platform/store"
)

// I14: Resolving a sync conflict with choice="discarded" must write the
// discarded (remote) value back to the entity in SQLite and persist across DB reopen.
func TestI14ResolveConflictWritesDiscardedValue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	eng, err := armsync.NewEngine(armsync.EngineOptions{
		Backends:   testBackends(),
		DB:         db,
		LibraryDir: libDir,
	})
	if err != nil {
		db.Close()
		t.Fatalf("NewEngine: %v", err)
	}

	rem, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     "https://example.org/u/repo.git",
		Branch:  "main",
		Enabled: true,
	}, "")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	paperID := synctest.NewUUIDv7(t)
	noteID := synctest.NewUUIDv7(t)
	now := time.Now().UTC().UnixMilli()
	var conflictID, keptConflictID, noteConflictID int64
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Local Title', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO notes (id, paper_id, body_md, created_at, updated_at)
			VALUES (?, ?, 'Local Note Body', ?, ?)
		`, noteID, paperID, now, now); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'paper', ?, 'title', '"Local Title"', '"Remote Title"', 'other-laptop', ?)
		`, rem.ID, paperID, now)
		if err != nil {
			return err
		}
		conflictID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		res2, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'paper', ?, 'venue', '"Local Venue"', '"Remote Venue"', 'other-laptop', ?)
		`, rem.ID, paperID, now)
		if err != nil {
			return err
		}
		keptConflictID, err = res2.LastInsertId()
		if err != nil {
			return err
		}
		res3, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'note', ?, 'body_md', '"Local Note Body"', '"Remote Note Body"', 'other-laptop', ?)
		`, rem.ID, noteID, now)
		if err != nil {
			return err
		}
		noteConflictID, err = res3.LastInsertId()
		return err
	}); err != nil {
		db.Close()
		t.Fatal(err)
	}

	if err := eng.ResolveConflict(ctx, conflictID, "invalid-choice"); err == nil {
		db.Close()
		t.Fatal("expected error for invalid conflict choice")
	}
	if err := eng.ResolveConflict(ctx, conflictID, "discarded"); err != nil {
		db.Close()
		t.Fatalf("ResolveConflict(discarded): %v", err)
	}
	if err := eng.ResolveConflict(ctx, conflictID, "kept"); err == nil {
		db.Close()
		t.Fatal("expected error when resolving already-resolved conflict")
	}
	if err := eng.ResolveConflict(ctx, keptConflictID, "kept"); err != nil {
		db.Close()
		t.Fatalf("ResolveConflict(kept): %v", err)
	}
	if err := eng.ResolveConflict(ctx, noteConflictID, "discarded"); err != nil {
		db.Close()
		t.Fatalf("ResolveConflict(note discarded): %v", err)
	}
	_ = db.Close()

	// Reopen DB and verify entity values persisted.
	db2, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db2.Close()

	var gotTitle, gotVenue, gotNoteBody string
	if err := db2.Reader().QueryRowContext(ctx, `SELECT title, venue FROM papers WHERE id = ?`, paperID).Scan(&gotTitle, &gotVenue); err != nil {
		t.Fatal(err)
	}
	if gotTitle != "Remote Title" {
		t.Fatalf("paper title after resolving conflict = %q, want %q", gotTitle, "Remote Title")
	}
	if gotVenue != "" {
		t.Fatalf("paper venue after keeping local = %q, want empty", gotVenue)
	}
	if err := db2.Reader().QueryRowContext(ctx, `SELECT body_md FROM notes WHERE id = ?`, noteID).Scan(&gotNoteBody); err != nil {
		t.Fatal(err)
	}
	if gotNoteBody != "Remote Note Body" {
		t.Fatalf("note body after resolving conflict = %q, want %q", gotNoteBody, "Remote Note Body")
	}
	var ftsHits int
	if err := db2.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_fts WHERE paper_fts MATCH '"Remote Title"'`).Scan(&ftsHits); err != nil || ftsHits != 1 {
		t.Fatalf("expected FTS to index updated Remote Title, hits=%d err=%v", ftsHits, err)
	}
	_ = model.StatusOK
}
