package sync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
)

type recordingSHAAwareEnqueuer struct {
	calls []struct {
		paperID      string
		attachmentID string
		sha256       string
	}
}

func (r *recordingSHAAwareEnqueuer) EnqueueAttachment(ctx context.Context, tx *sql.Tx, paperID, attachmentID string) error {
	var sha string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(sha256, '') FROM attachments WHERE id = ?`, attachmentID).Scan(&sha); err != nil {
		return err
	}
	r.calls = append(r.calls, struct {
		paperID      string
		attachmentID string
		sha256       string
	}{paperID: paperID, attachmentID: attachmentID, sha256: sha})
	return nil
}

func searchPaperFTSIDs(t *testing.T, ctx context.Context, r *sql.DB, token string) []int64 {
	t.Helper()
	rows, err := r.QueryContext(ctx, `SELECT rowid FROM paper_fts WHERE paper_fts MATCH ?`, token)
	if err != nil {
		t.Fatalf("query paper_fts(%q): %v", token, err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan paper_fts rowid: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

func searchPaperBodyFTSIDs(t *testing.T, ctx context.Context, r *sql.DB, token string) []int64 {
	t.Helper()
	rows, err := r.QueryContext(ctx, `SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ?`, token)
	if err != nil {
		t.Fatalf("query paper_body_fts(%q): %v", token, err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan paper_body_fts rowid: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

func TestImport_NoteAndAnnotationChangesRefreshPaperFTS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDir := openSyncTestDB(t)

	paperID := newUUIDv7(t)
	attID := newUUIDv7(t)
	noteID := newUUIDv7(t)
	annID := newUUIDv7(t)
	now := time.Now().UnixMilli()

	pdfBytes := []byte("%PDF-1.4\nannotation sync test\n")
	sum := sha256.Sum256(pdfBytes)
	shaHex := hex.EncodeToString(sum[:])
	relPath := path.Join("papers", paperID[:2], paperID, "main.pdf")
	absPath := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absPath, pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Note Index Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
		`, attID, paperID, relPath, shaHex, len(pdfBytes), now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at)
			VALUES (?, ?, 'xylophone-secret-note-token', 'user', ?, ?)
		`, noteID, paperID, now, now); err != nil {
			return err
		}
		return ftsindex.ReplacePaper(ctx, tx, 1, ftsindex.PaperDoc{Title: "Note Index Paper", Notes: "xylophone-secret-note-token"})
	}); err != nil {
		t.Fatalf("seed note: %v", err)
	}

	// Step 1: Import snapshot that edits note AND adds an annotation.
	editSnap := &SyncDirSnapshot{
		Meta: ArmariMeta{FormatVersion: SyncFormatVersion},
		Papers: map[string]*SyncPaperBundle{
			paperID: {
				Paper: SyncPaper{
					ID:         paperID,
					Status:     model.StatusOK,
					Type:       "article",
					Title:      "Note Index Paper",
					ReadStatus: model.ReadUnread,
					AddedAt:    now,
					UpdatedAt:  now + 10,
					Attachments: []SyncAttachment{{
						ID:          attID,
						Role:        "main",
						LinkMode:    model.LinkManaged,
						Path:        relPath,
						ContentType: "application/pdf",
						SHA256:      shaHex,
						Size:        int64(len(pdfBytes)),
						AddedAt:     now,
					}},
				},
				Notes: map[string]SyncNote{
					noteID: {ID: noteID, BodyMD: "marimba-edited-note-token", Origin: "user", CreatedAt: now, UpdatedAt: now + 10},
				},
				Annotations: map[string]SyncAnnotation{
					annID: {
						ID:           annID,
						AttachmentID: attID,
						Type:         "highlight",
						Text:         "quartz-annotation-quote",
						Comment:      "quartz-annotation-comment",
						PageIndex:    1,
						Rects:        []model.Rect{{10, 20, 100, 40}},
						SortIndex:    "00001",
						CreatedAt:    now + 10,
						UpdatedAt:    now + 10,
					},
				},
			},
		},
	}
	if _, err := Import(ctx, db.Writer(), editSnap, ImportOptions{LibraryDir: libDir, RemoteID: "r1"}); err != nil {
		t.Fatalf("ImportSnapshot edit: %v", err)
	}
	if hits := searchPaperFTSIDs(t, ctx, db.Reader(), `"xylophone"`); len(hits) != 0 {
		t.Fatalf("old note token still in paper_fts: %v", hits)
	}
	if hits := searchPaperFTSIDs(t, ctx, db.Reader(), `"marimba"`); len(hits) != 1 {
		t.Fatalf("edited note token missing from paper_fts: %v", hits)
	}
	if hits := searchPaperFTSIDs(t, ctx, db.Reader(), `"quartz"`); len(hits) != 1 {
		t.Fatalf("synced annotation text missing from paper_fts: %v", hits)
	}

	// Step 2: Delete both note and annotation via sync snapshot.
	delSnap := &SyncDirSnapshot{
		Meta: ArmariMeta{FormatVersion: SyncFormatVersion},
		Papers: map[string]*SyncPaperBundle{
			paperID: {
				Paper: editSnap.Papers[paperID].Paper,
			},
		},
	}
	delSnap.Papers[paperID].Paper.UpdatedAt = now + 20
	if _, err := Import(ctx, db.Writer(), delSnap, ImportOptions{LibraryDir: libDir, RemoteID: "r1"}); err != nil {
		t.Fatalf("ImportSnapshot delete: %v", err)
	}
	if hits := searchPaperFTSIDs(t, ctx, db.Reader(), `"marimba"`); len(hits) != 0 {
		t.Fatalf("deleted note token still in paper_fts: %v", hits)
	}
	if hits := searchPaperFTSIDs(t, ctx, db.Reader(), `"quartz"`); len(hits) != 0 {
		t.Fatalf("deleted annotation token still in paper_fts: %v", hits)
	}
}

func TestImport_AttachmentSHAChangeDeletesStalePaperDocsAndEnqueuesReparse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDir := openSyncTestDB(t)

	paperID := newUUIDv7(t)
	attID := newUUIDv7(t)
	now := time.Now().UnixMilli()

	oldBytes := []byte("%PDF-1.4\nold content\n")
	oldSum := sha256.Sum256(oldBytes)
	oldSHA := hex.EncodeToString(oldSum[:])

	newBytes := []byte("%PDF-1.4\nnew replaced content\n")
	newSum := sha256.Sum256(newBytes)
	newSHA := hex.EncodeToString(newSum[:])

	relPath := path.Join("papers", paperID[:2], paperID, "main.pdf")
	absPath := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absPath, newBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'PDF Replace Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
		`, attID, paperID, relPath, oldSHA, len(oldBytes), now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO paper_docs (seq, attachment_id, paper_id, attachment_sha256, parser, parser_version, config_hash, status, outline_json, text_z, updated_at)
			VALUES (10, ?, ?, ?, 'builtin', '2.0.0', 'cfg', 'ok', '{}', X'00', ?)
		`, attID, paperID, oldSHA, now); err != nil {
			return err
		}
		return ftsindex.InsertPaperBody(ctx, tx, 10, ftsindex.PaperBodyDoc{
			Headings: "1 Old Section",
			Body:     "obsolete-prior-pdf-passage-zircon",
		})
	}); err != nil {
		t.Fatalf("seed paper_docs: %v", err)
	}

	enq := &recordingSHAAwareEnqueuer{}
	snap := &SyncDirSnapshot{
		Meta: ArmariMeta{FormatVersion: SyncFormatVersion},
		Papers: map[string]*SyncPaperBundle{
			paperID: {
				Paper: SyncPaper{
					ID:         paperID,
					Status:     model.StatusOK,
					Type:       "article",
					Title:      "PDF Replace Paper",
					ReadStatus: model.ReadUnread,
					AddedAt:    now,
					UpdatedAt:  now + 10,
					Attachments: []SyncAttachment{{
						ID:          attID,
						Role:        "main",
						LinkMode:    model.LinkManaged,
						Path:        relPath,
						ContentType: "application/pdf",
						SHA256:      newSHA,
						Size:        int64(len(newBytes)),
						AddedAt:     now,
					}},
				},
			},
		},
	}

	if _, err := Import(ctx, db.Writer(), snap, ImportOptions{
		LibraryDir: libDir,
		RemoteID:   "r1",
		Enqueuer:   enq,
	}); err != nil {
		t.Fatalf("ImportSnapshot sha change: %v", err)
	}

	var docCount int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE attachment_id = ?`, attID).Scan(&docCount); err != nil {
		t.Fatalf("count paper_docs: %v", err)
	}
	if docCount != 0 {
		t.Fatalf("stale paper_docs survived SHA change: count=%d", docCount)
	}
	if hits := searchPaperBodyFTSIDs(t, ctx, db.Reader(), `"zircon"`); len(hits) != 0 {
		t.Fatalf("stale paper_body_fts token survived SHA change: %v", hits)
	}
	if len(enq.calls) != 1 || enq.calls[0].attachmentID != attID || enq.calls[0].sha256 != newSHA {
		t.Fatalf("expected reparse enqueue for new SHA, got %+v", enq.calls)
	}
}
