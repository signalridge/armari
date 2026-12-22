package library_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/library"
)

func TestEmptyTrashExceedsSQLiteBindVariableLimit(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	_, db, _ := openTestLibrary(t, func() time.Time { return now })

	const total = 33000 // Exceeds modernc SQLite MAX_VARIABLE_NUMBER (32766).
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO papers (
				id, seq, status, type, title, abstract, venue, venue_short,
				rating, flagged, private, read_status, extra, field_sources,
				added_at, updated_at, deleted_at
			) VALUES (?, ?, 'ok', 'article', ?, '', '', '', 0, 0, 0, 'unread', '{}', '{}', 1000, 1000, 2000)
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 1; i <= total; i++ {
			id := fmt.Sprintf("01900000-0000-7000-8000-%012d", i)
			if _, err := stmt.ExecContext(ctx, id, i, fmt.Sprintf("Trashed Paper %d", i)); err != nil {
				return err
			}
		}
		for i := 1; i <= 2; i++ {
			pid := fmt.Sprintf("01900000-0000-7000-8000-%012d", i)
			aid := fmt.Sprintf("01900000-0000-7000-9000-%012d", i)
			rel := fmt.Sprintf("papers/%02d/paper-%d.pdf", i, i)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', 'deadbeef', 10, 1000, 'ok', 1000)
			`, aid, pid, rel); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed %d trashed papers: %v", total, err)
	}

	var res library.PurgeResult
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		res, err = library.EmptyTrashTx(ctx, tx, now.UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("EmptyTrashTx(%d papers): %v", total, err)
	}

	if len(res.PurgedPaperIDs) != total {
		t.Fatalf("PurgedPaperIDs = %d, want %d", len(res.PurgedPaperIDs), total)
	}
	if len(res.ManagedAttachments) != 2 {
		t.Fatalf("ManagedAttachments = %d, want 2", len(res.ManagedAttachments))
	}

	var remainingPapers, queuedDeletes int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers`).Scan(&remainingPapers); err != nil {
		t.Fatalf("count papers: %v", err)
	}
	if remainingPapers != 0 {
		t.Fatalf("remaining papers = %d, want 0", remainingPapers)
	}
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_file_deletes`).Scan(&queuedDeletes); err != nil {
		t.Fatalf("count pending_file_deletes: %v", err)
	}
	if queuedDeletes != 2 {
		t.Fatalf("pending_file_deletes = %d, want 2", queuedDeletes)
	}
}

func TestIDInClauseHandlesOver32766IDs(t *testing.T) {
	ctx := context.Background()
	_, db, _ := openTestLibrary(t, nil)

	// Empty slice returns safe predicate matching 0 rows.
	emptyClause, emptyArgs := library.IDInClause("id", nil)
	var cnt int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE `+emptyClause, emptyArgs...).Scan(&cnt); err != nil {
		t.Fatalf("empty IDInClause query failed: %v", err)
	}
	if cnt != 0 {
		t.Fatalf("empty IDInClause count = %d, want 0", cnt)
	}

	const total = 33000
	ids := make([]string, total)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO papers (
				id, seq, status, type, title, abstract, venue, venue_short,
				rating, flagged, private, read_status, extra, field_sources,
				added_at, updated_at
			) VALUES (?, ?, 'ok', 'article', 'P', '', '', '', 0, 0, 0, 'unread', '{}', '{}', 1000, 1000)
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := range total {
			id := fmt.Sprintf("01900000-0000-7000-5000-%012d", i+1)
			ids[i] = id
			if _, err := stmt.ExecContext(ctx, id, i+1); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed papers: %v", err)
	}

	// Small slice uses direct IN (?,...).
	smallClause, smallArgs := library.IDInClause("id", ids[:10])
	if len(smallArgs) != 10 {
		t.Fatalf("small IDInClause args = %d, want 10", len(smallArgs))
	}
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE `+smallClause, smallArgs...).Scan(&cnt); err != nil {
		t.Fatalf("small IDInClause query: %v", err)
	}
	if cnt != 10 {
		t.Fatalf("small IDInClause count = %d, want 10", cnt)
	}

	// Large slice (>32766) switches to json_each(?) with 1 bind parameter.
	largeClause, largeArgs := library.IDInClause("id", ids)
	if len(largeArgs) != 1 {
		t.Fatalf("large IDInClause args = %d, want 1 (json_each)", len(largeArgs))
	}
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE `+largeClause, largeArgs...).Scan(&cnt); err != nil {
		t.Fatalf("large IDInClause(%d) query: %v", total, err)
	}
	if cnt != total {
		t.Fatalf("large IDInClause count = %d, want %d", cnt, total)
	}
}
