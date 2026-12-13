package wire

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/vindex"
)

func seedLoadedVecIndex(t *testing.T, ctx context.Context, c *Container, chunkIDs []int64) {
	t.Helper()
	const modelID = "test-model-4d"
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO embedding_models (id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction, active)
			VALUES (?, 'test', 'test', 4, 4, 0, 'int8', '', 1)
		`, modelID); err != nil {
			return err
		}
		for _, id := range chunkIDs {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO embeddings (chunk_id, model_id, input_hash, content_hash, vec)
				VALUES (?, ?, 'ih', 'ch', ?)
			`, id, modelID, []byte{100, 0, 0, 0}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed embeddings: %v", err)
	}
	if err := c.vecIndex.Load(ctx, vindex.NewSQLSource(c.DB.Reader()), modelID); err != nil {
		t.Fatalf("vecIndex.Load: %v", err)
	}
}

func TestSyncEngine_ConflictResolutionEvictsVecIndex(t *testing.T) {
	ctx := context.Background()
	c, _, _ := openLocalTestContainer(t, nil)
	now := time.Now().UnixMilli()
	paperID := uuid.Must(uuid.NewV7()).String()
	noteID := uuid.Must(uuid.NewV7()).String()

	var noteChunkIDs []int64
	var conflictID int64
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO remotes (id, kind, url, branch, options, enabled, created_at)
			VALUES ('rem-vec', 'git', 'file:///tmp/rem-vec', 'main', '{}', 1, ?)
		`, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Vec Evict Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at)
			VALUES (?, ?, 'vectorized-note-to-delete', 'user', ?, ?)
		`, noteID, paperID, now, now); err != nil {
			return err
		}
		var err error
		noteChunkIDs, err = chunk.ReplacePaperNotesTx(ctx, tx, paperID, []model.Note{{
			ID:        noteID,
			PaperID:   paperID,
			BodyMD:    "vectorized-note-to-delete",
			CreatedAt: now,
			UpdatedAt: now,
		}}, chunk.Options{})
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES ('rem-vec', 'note', ?, 'deleted', '"modified"', '"deleted"', 'peer-dev', ?)
		`, noteID, now)
		if err != nil {
			return err
		}
		conflictID, err = res.LastInsertId()
		return err
	}); err != nil {
		t.Fatalf("seed note conflict: %v", err)
	}

	if len(noteChunkIDs) == 0 {
		t.Fatal("expected at least one note chunk")
	}
	seedLoadedVecIndex(t, ctx, c, noteChunkIDs)
	if c.vecIndex.Len() != len(noteChunkIDs) {
		t.Fatalf("vecIndex.Len() = %d, want %d", c.vecIndex.Len(), len(noteChunkIDs))
	}

	eng, err := c.SyncEngine(ctx)
	if err != nil {
		t.Fatalf("SyncEngine: %v", err)
	}
	if err := eng.ResolveConflict(ctx, conflictID, "discarded"); err != nil {
		t.Fatalf("ResolveConflict(discarded): %v", err)
	}

	if c.vecIndex.Len() != 0 {
		t.Fatalf("vecIndex.Len() after note conflict delete = %d, want 0", c.vecIndex.Len())
	}
}

func TestWireSyncImport_ReplacedOKAttachmentEnqueuesNewSHAAndEvictsVecIndex(t *testing.T) {
	ctx := context.Background()
	c, _, _ := openLocalTestContainer(t, nil)
	libDir, err := c.LibraryDir(ctx)
	if err != nil {
		t.Fatalf("LibraryDir: %v", err)
	}
	now := time.Now().UnixMilli()
	paperID := uuid.Must(uuid.NewV7()).String()
	attID := uuid.Must(uuid.NewV7()).String()
	parsedDocID := uuid.Must(uuid.NewV7()).String()

	oldBytes := []byte("%PDF-1.4\nold-wire-pdf\n%%EOF\n")
	newBytes := []byte("%PDF-1.4\nnew-wire-replacement-pdf\n%%EOF\n")
	oldSum := sha256.Sum256(oldBytes)
	oldSHA := hex.EncodeToString(oldSum[:])
	newSum := sha256.Sum256(newBytes)
	newSHA := hex.EncodeToString(newSum[:])

	relPath := path.Join(armsync.PaperRelDir(paperID), "paper.pdf")
	stageDir := t.TempDir()
	stagedPath := filepath.Join(stageDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(stagedPath), 0o755); err != nil {
		t.Fatalf("mkdir staged: %v", err)
	}
	if err := os.WriteFile(stagedPath, newBytes, 0o600); err != nil {
		t.Fatalf("write staged pdf: %v", err)
	}

	var derivedChunkID int64
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Wire Replace Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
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
			VALUES (?, ?, ?, 'builtin', '1', 'cfg', 'ok', 1, 'art/old', ?)
		`, parsedDocID, attID, oldSHA, now); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO chunks (paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, token_count, chunker_version, content_hash)
			VALUES (?, ?, ?, 'text', 'Body', 0, 'wire-obsolete-pdf-chunk', 4, 'v1', 'h1')
		`, paperID, attID, parsedDocID)
		if err != nil {
			return err
		}
		derivedChunkID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		return ftsindex.InsertChunk(ctx, tx, derivedChunkID, "wire-obsolete-pdf-chunk")
	}); err != nil {
		t.Fatalf("seed replacement fixture: %v", err)
	}
	seedLoadedVecIndex(t, ctx, c, []int64{derivedChunkID})
	if c.vecIndex.Len() != 1 {
		t.Fatalf("vecIndex.Len() before import = %d, want 1", c.vecIndex.Len())
	}

	snap := &armsync.SyncDirSnapshot{
		Meta: armsync.ArmariMeta{FormatVersion: armsync.SyncFormatVersion},
		Papers: map[string]*armsync.SyncPaperBundle{
			paperID: {
				Paper: armsync.SyncPaper{
					ID:         paperID,
					Status:     model.StatusOK,
					Type:       "article",
					Title:      "Wire Replace Paper",
					ReadStatus: model.ReadUnread,
					AddedAt:    now,
					UpdatedAt:  now + 10,
					Attachments: []armsync.SyncAttachment{{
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

	_, err = armsync.Import(ctx, c.DB.Writer(), snap, armsync.ImportOptions{
		LibraryDir:         libDir,
		IncludePrivate:     true,
		Enqueuer:           wireSyncEnqueuer{c: c},
		StagedManagedFiles: map[string]string{relPath: stagedPath},
		OnChunksEvicted: func(chunkIDs []int64) {
			if c.vecIndex != nil && len(chunkIDs) > 0 {
				c.vecIndex.DeleteBatch(chunkIDs)
			}
		},
	})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}

	if c.vecIndex.Len() != 0 {
		t.Fatalf("vecIndex.Len() after ok->ok SHA replacement = %d, want 0", c.vecIndex.Len())
	}

	var argsJSON string
	err = c.DB.Reader().QueryRowContext(ctx, `
		SELECT args FROM river_job WHERE kind = ? ORDER BY id DESC LIMIT 1
	`, pipeline.KindParseBuiltin).Scan(&argsJSON)
	if err != nil {
		t.Fatalf("query enqueued parse_builtin job: %v", err)
	}
	if !strings.Contains(argsJSON, newSHA) {
		t.Fatalf("enqueued parse_builtin job args = %s, want attachment sha %s", argsJSON, newSHA)
	}
}
