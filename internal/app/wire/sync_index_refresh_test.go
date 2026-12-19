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
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/vindex"
)

func seedLoadedVecIndex(t *testing.T, ctx context.Context, c *Container, paperIDs []string) {
	t.Helper()
	const modelID = "test-model-4d"
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO embedding_models (id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction, active)
			VALUES (?, 'test', 'test', 4, 4, 0, 'int8', '', 1)
		`, modelID); err != nil {
			return err
		}
		for _, pid := range paperIDs {
			if err := vindex.UpsertPaperEmbedding(ctx, tx, pid, modelID, "ih-"+pid, []int8{100, 0, 0, 0}, time.Now().UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed paper_embeddings: %v", err)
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
		res, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES ('rem-vec', 'paper', ?, 'deleted', '"modified"', '"deleted"', 'peer-dev', ?)
		`, paperID, now)
		if err != nil {
			return err
		}
		conflictID, err = res.LastInsertId()
		return err
	}); err != nil {
		t.Fatalf("seed paper conflict: %v", err)
	}

	seedLoadedVecIndex(t, ctx, c, []string{paperID})
	if c.vecIndex.Len() != 1 {
		t.Fatalf("vecIndex.Len() = %d, want 1", c.vecIndex.Len())
	}

	eng, err := c.SyncEngine(ctx)
	if err != nil {
		t.Fatalf("SyncEngine: %v", err)
	}
	if err := eng.ResolveConflict(ctx, conflictID, "discarded"); err != nil {
		t.Fatalf("ResolveConflict(discarded): %v", err)
	}

	if c.vecIndex.Len() != 0 {
		t.Fatalf("vecIndex.Len() after paper conflict delete = %d, want 0", c.vecIndex.Len())
	}
}

func TestWireSyncImport_ReplacedOKAttachmentEnqueuesNewSHAAndEvictsPaperDoc(t *testing.T) {
	ctx := context.Background()
	c, _, _ := openLocalTestContainer(t, nil)
	libDir, err := c.LibraryDir(ctx)
	if err != nil {
		t.Fatalf("LibraryDir: %v", err)
	}
	now := time.Now().UnixMilli()
	paperID := uuid.Must(uuid.NewV7()).String()
	attID := uuid.Must(uuid.NewV7()).String()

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
		doc := &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "2.0.0",
			ConfigHash:       "cfg",
			AttachmentSHA256: oldSHA,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks: []docjson.Block{
				{ID: "p1", Type: docjson.BlockParagraph, Text: "wire-obsolete-pdf-document text content long enough to index"},
			},
		}
		prep, prepErr := paperdoc.PrepareFromDoc(paperID, attID, oldSHA, doc, now)
		if prepErr != nil {
			return prepErr
		}
		_, _, err := paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatalf("seed replacement fixture: %v", err)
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
		OnChunksEvicted: func(paperSeqs []int64) {
			if c.vecIndex != nil && len(paperSeqs) > 0 {
				c.vecIndex.DeleteBatch(paperSeqs)
			}
		},
	})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}

	var docCount, ftsCount int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE attachment_id = ?`, attID).Scan(&docCount)
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'obsolete'`).Scan(&ftsCount)
	if docCount != 0 || ftsCount != 0 {
		t.Fatalf("after ok->ok SHA replacement: paper_docs=%d fts=%d, want 0/0", docCount, ftsCount)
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
