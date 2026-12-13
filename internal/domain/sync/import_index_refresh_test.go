package sync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/chunk"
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

func searchChunkFTSIDs(t *testing.T, ctx context.Context, r *sql.DB, token string) []int64 {
	t.Helper()
	rows, err := r.QueryContext(ctx, `SELECT rowid FROM chunk_fts WHERE chunk_fts MATCH ?`, token)
	if err != nil {
		t.Fatalf("query chunk_fts(%q): %v", token, err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan chunk_fts rowid: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate chunk_fts: %v", err)
	}
	return ids
}

func TestImport_NoteDeleteAndEditRebuildsChunksAndEvictsVectors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDir := openSyncTestDB(t)

	paperID := newUUIDv7(t)
	noteID := newUUIDv7(t)
	now := time.Now().UnixMilli()

	var initialNoteChunkIDs []int64
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Note Index Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at)
			VALUES (?, ?, 'xylophone-secret-note-token', 'user', ?, ?)
		`, noteID, paperID, now, now); err != nil {
			return err
		}
		ids, err := chunk.ReplacePaperNotesTx(ctx, tx, paperID, []model.Note{{
			ID:        noteID,
			PaperID:   paperID,
			BodyMD:    "xylophone-secret-note-token",
			CreatedAt: now,
			UpdatedAt: now,
		}}, chunk.Options{})
		if err != nil {
			return err
		}
		initialNoteChunkIDs = ids
		return nil
	}); err != nil {
		t.Fatalf("seed note + chunks: %v", err)
	}
	if len(initialNoteChunkIDs) == 0 {
		t.Fatal("expected initial note chunk to be created")
	}

	// Step 1: Import snapshot that edits the note text.
	var evictedOnEdit []int64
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
				},
				Notes: map[string]SyncNote{
					noteID: {
						ID:        noteID,
						Origin:    "user",
						BodyMD:    "marimba-updated-note-token",
						CreatedAt: now,
						UpdatedAt: now + 10,
					},
				},
			},
		},
	}
	if _, err := Import(ctx, db.Writer(), editSnap, ImportOptions{
		LibraryDir:     libDir,
		IncludePrivate: true,
		OnChunksEvicted: func(ids []int64) {
			evictedOnEdit = append(evictedOnEdit, ids...)
		},
	}); err != nil {
		t.Fatalf("Import(note edit): %v", err)
	}

	for _, oldID := range initialNoteChunkIDs {
		if !slices.Contains(evictedOnEdit, oldID) {
			t.Fatalf("expected old note chunk ID %d to be evicted on edit, got %v", oldID, evictedOnEdit)
		}
	}
	oldHits := searchChunkFTSIDs(t, ctx, db.Reader(), "xylophone")
	if len(oldHits) != 0 {
		t.Fatalf("old note token still searchable after edit: %+v", oldHits)
	}
	newHits := searchChunkFTSIDs(t, ctx, db.Reader(), "marimba")
	if len(newHits) != 1 {
		t.Fatalf("updated note token search hits = %d, want 1", len(newHits))
	}
	editedChunkID := newHits[0]

	// Step 2: Import snapshot that deletes the note completely (no attachments on paper).
	var evictedOnDelete []int64
	deleteSnap := &SyncDirSnapshot{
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
					UpdatedAt:  now + 20,
				},
				Notes: map[string]SyncNote{},
			},
		},
	}
	if _, err := Import(ctx, db.Writer(), deleteSnap, ImportOptions{
		LibraryDir:     libDir,
		IncludePrivate: true,
		OnChunksEvicted: func(ids []int64) {
			evictedOnDelete = append(evictedOnDelete, ids...)
		},
	}); err != nil {
		t.Fatalf("Import(note delete): %v", err)
	}

	if !slices.Contains(evictedOnDelete, editedChunkID) {
		t.Fatalf("expected edited note chunk ID %d to be evicted on delete, got %v", editedChunkID, evictedOnDelete)
	}
	var remainingChunks int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE paper_id = ? AND kind = 'note'`, paperID).Scan(&remainingChunks); err != nil {
		t.Fatalf("count note chunks: %v", err)
	}
	if remainingChunks != 0 {
		t.Fatalf("remaining note chunks after sync delete = %d, want 0", remainingChunks)
	}
	afterDeleteHits := searchChunkFTSIDs(t, ctx, db.Reader(), "marimba")
	if len(afterDeleteHits) != 0 {
		t.Fatalf("deleted note token still searchable in chunk_fts: %+v", afterDeleteHits)
	}
}

func TestResolveConflict_NoteAndAnnotationRebuildsChunksAndEvictsVectors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDir := openSyncTestDB(t)

	paperID := newUUIDv7(t)
	attID := newUUIDv7(t)
	annID := newUUIDv7(t)
	noteID := newUUIDv7(t)
	now := time.Now().UnixMilli()

	oldRects := []model.Rect{{10, 20, 100, 40}}
	newRects := []model.Rect{{50, 60, 200, 80}}
	oldRectsJSON, _ := json.Marshal(oldRects)
	newRectsJSON, _ := json.Marshal(newRects)

	var oldAnnChunkIDs, oldNoteChunkIDs []int64
	var annConflictID, noteConflictID int64
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO remotes (id, kind, url, branch, options, enabled, created_at)
			VALUES ('rem-c', 'git', 'file:///tmp/rem-c', 'main', '{}', 1, ?)
		`, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Conflict Chunk Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 10, ?, 'ok', ?)
		`, attID, paperID, path.Join(PaperRelDir(paperID), "paper.pdf"), strings.Repeat("a", 64), now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO annotations (id, attachment_id, type, text, comment, color, page_index, rects, sort_index, created_at, updated_at)
			VALUES (?, ?, 'highlight', 'highlighted-passage-alpha', 'comment-beta', 'yellow', 2, ?, '00002:00001', ?, ?)
		`, annID, attID, string(oldRectsJSON), now, now); err != nil {
			return err
		}
		var err error
		oldAnnChunkIDs, err = chunk.ReplaceAttachmentAnnotationsTx(ctx, tx, attID, []model.Annotation{{
			ID:           annID,
			AttachmentID: attID,
			Type:         "highlight",
			Text:         "highlighted-passage-alpha",
			Comment:      "comment-beta",
			Color:        "yellow",
			PageIndex:    2,
			Rects:        oldRects,
			SortIndex:    "00002:00001",
			CreatedAt:    now,
			UpdatedAt:    now,
		}}, chunk.Options{})
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at)
			VALUES (?, ?, 'conflict-note-ephemeral-token', 'user', ?, ?)
		`, noteID, paperID, now, now); err != nil {
			return err
		}
		oldNoteChunkIDs, err = chunk.ReplacePaperNotesTx(ctx, tx, paperID, []model.Note{{
			ID:        noteID,
			PaperID:   paperID,
			BodyMD:    "conflict-note-ephemeral-token",
			CreatedAt: now,
			UpdatedAt: now,
		}}, chunk.Options{})
		if err != nil {
			return err
		}

		res, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES ('rem-c', 'annotation', ?, 'rects', ?, ?, 'peer-dev', ?)
		`, annID, string(oldRectsJSON), string(newRectsJSON), now)
		if err != nil {
			return err
		}
		annConflictID, err = res.LastInsertId()
		if err != nil {
			return err
		}

		res, err = tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES ('rem-c', 'note', ?, 'deleted', '"modified"', '"deleted"', 'peer-dev', ?)
		`, noteID, now)
		if err != nil {
			return err
		}
		noteConflictID, err = res.LastInsertId()
		return err
	}); err != nil {
		t.Fatalf("seed conflict fixture: %v", err)
	}

	var evicted []int64
	eng, err := NewEngine(EngineOptions{
		DB:         db,
		LibraryDir: libDir,
		OnChunksEvicted: func(ids []int64) {
			evicted = append(evicted, ids...)
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// 1. Resolve annotation.rects conflict with "discarded" -> chunk rects must update and old chunk evicted.
	if err := eng.ResolveConflict(ctx, annConflictID, "discarded"); err != nil {
		t.Fatalf("ResolveConflict(annotation.rects): %v", err)
	}
	for _, oldID := range oldAnnChunkIDs {
		if !slices.Contains(evicted, oldID) {
			t.Fatalf("expected old annotation chunk %d to be evicted, got %v", oldID, evicted)
		}
	}
	var gotChunkRects string
	if err := db.Reader().QueryRowContext(ctx, `SELECT COALESCE(rects, '') FROM chunks WHERE attachment_id = ? AND kind = 'annotation'`, attID).Scan(&gotChunkRects); err != nil {
		t.Fatalf("query updated annotation chunk rects: %v", err)
	}
	if !strings.Contains(gotChunkRects, "200") || strings.Contains(gotChunkRects, "[10,20,100,40]") {
		t.Fatalf("annotation chunk rects were not refreshed after conflict resolution: %s", gotChunkRects)
	}

	// 2. Resolve note.deleted conflict with "discarded" -> note chunk removed and old chunk evicted.
	if err := eng.ResolveConflict(ctx, noteConflictID, "discarded"); err != nil {
		t.Fatalf("ResolveConflict(note.deleted): %v", err)
	}
	for _, oldID := range oldNoteChunkIDs {
		if !slices.Contains(evicted, oldID) {
			t.Fatalf("expected old note chunk %d to be evicted, got %v", oldID, evicted)
		}
	}
	var noteChunkCount int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE paper_id = ? AND kind = 'note'`, paperID).Scan(&noteChunkCount); err != nil {
		t.Fatalf("count note chunks: %v", err)
	}
	if noteChunkCount != 0 {
		t.Fatalf("note chunk count after conflict delete = %d, want 0", noteChunkCount)
	}
	hits := searchChunkFTSIDs(t, ctx, db.Reader(), "ephemeral")
	if len(hits) != 0 {
		t.Fatalf("deleted note still matched in chunk_fts: %+v", hits)
	}
}

func TestImport_ReplacedOKAttachmentClearsStaleParseChunksAndReenqueues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDir := openSyncTestDB(t)

	paperID := newUUIDv7(t)
	attID := newUUIDv7(t)
	parsedDocID := newUUIDv7(t)
	now := time.Now().UnixMilli()

	oldBytes := []byte("%PDF-1.4\nold-pdf-content\n%%EOF\n")
	newBytes := []byte("%PDF-1.4\nnew-replacement-pdf-content\n%%EOF\n")
	sumOld := sha256.Sum256(oldBytes)
	oldSHA := hex.EncodeToString(sumOld[:])
	sumNew := sha256.Sum256(newBytes)
	newSHA := hex.EncodeToString(sumNew[:])

	relPath := path.Join(PaperRelDir(paperID), "paper.pdf")
	stageDir := t.TempDir()
	stagedNew := filepath.Join(stageDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(stagedNew), 0o755); err != nil {
		t.Fatalf("mkdir staged: %v", err)
	}
	if err := os.WriteFile(stagedNew, newBytes, 0o600); err != nil {
		t.Fatalf("write staged replacement: %v", err)
	}

	var derivedChunkID int64
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Replaced PDF Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
		`, attID, paperID, relPath, oldSHA, int64(len(oldBytes)), now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO parsed_docs (id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
			VALUES (?, ?, ?, 'builtin', '1', 'cfg', 'ok', 1, 'art/1', ?)
		`, parsedDocID, attID, oldSHA, now); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO chunks (paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, token_count, chunker_version, content_hash)
			VALUES (?, ?, ?, 'text', 'Intro', 0, 'obsolete-prior-pdf-passage-zircon', 5, 'v1', 'h1')
		`, paperID, attID, parsedDocID)
		if err != nil {
			return err
		}
		derivedChunkID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		return ftsindex.InsertChunk(ctx, tx, derivedChunkID, "obsolete-prior-pdf-passage-zircon")
	}); err != nil {
		t.Fatalf("seed old ok attachment + parsed_doc + chunk: %v", err)
	}

	enq := &recordingSHAAwareEnqueuer{}
	var evicted []int64
	snap := &SyncDirSnapshot{
		Meta: ArmariMeta{FormatVersion: SyncFormatVersion},
		Papers: map[string]*SyncPaperBundle{
			paperID: {
				Paper: SyncPaper{
					ID:         paperID,
					Status:     model.StatusOK,
					Type:       "article",
					Title:      "Replaced PDF Paper",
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

	rep, err := Import(ctx, db.Writer(), snap, ImportOptions{
		LibraryDir:         libDir,
		IncludePrivate:     true,
		Enqueuer:           enq,
		StagedManagedFiles: map[string]string{relPath: stagedNew},
		OnChunksEvicted: func(ids []int64) {
			evicted = append(evicted, ids...)
		},
	})
	if err != nil {
		t.Fatalf("Import(replaced ok attachment): %v", err)
	}
	if rep.EnqueuedFiles != 1 {
		t.Fatalf("ImportReport.EnqueuedFiles = %d, want 1", rep.EnqueuedFiles)
	}
	if len(enq.calls) != 1 || enq.calls[0].attachmentID != attID || enq.calls[0].sha256 != newSHA {
		t.Fatalf("unexpected enqueue calls: %+v (want att=%s sha=%s)", enq.calls, attID, newSHA)
	}

	var isCurrent int
	if err := db.Reader().QueryRowContext(ctx, `SELECT is_current FROM parsed_docs WHERE id = ?`, parsedDocID).Scan(&isCurrent); err != nil {
		t.Fatalf("query old parsed_doc: %v", err)
	}
	if isCurrent != 0 {
		t.Fatalf("old parsed_docs.is_current = %d, want 0", isCurrent)
	}

	var derivedCount int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE attachment_id = ? AND doc_id IS NOT NULL`, attID).Scan(&derivedCount); err != nil {
		t.Fatalf("count derived chunks: %v", err)
	}
	if derivedCount != 0 {
		t.Fatalf("stale derived chunks remaining = %d, want 0", derivedCount)
	}
	hits := searchChunkFTSIDs(t, ctx, db.Reader(), "zircon")
	if len(hits) != 0 {
		t.Fatalf("stale derived PDF passage still searchable: %+v", hits)
	}
	if !slices.Contains(evicted, derivedChunkID) {
		t.Fatalf("expected stale derived chunk %d to be evicted, got %v", derivedChunkID, evicted)
	}
}
