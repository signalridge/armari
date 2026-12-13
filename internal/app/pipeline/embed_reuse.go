package pipeline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/sched"
)

type reusedEmbedding struct {
	modelID string
	chunkID int64
	vec     []int8
}

type cachedEmbeddingSnapshot struct {
	byModel     map[string]map[string][]byte // modelID -> inputHash -> vecBlob
	oldChunkIDs []int64
}

// snapshotAttachmentChunkEmbeddingsTx snapshots the exact chunk IDs about to be
// replaced by runChunkStage for (paperID, attID) — paper-level abstract/note
// chunks plus attID's parser-derived and annotation chunks — while leaving
// sibling attachments' chunks and vectors completely untouched.
func snapshotAttachmentChunkEmbeddingsTx(ctx context.Context, tx *sql.Tx, paperID, attID string) (*cachedEmbeddingSnapshot, error) {
	snap := &cachedEmbeddingSnapshot{
		byModel: make(map[string]map[string][]byte),
	}
	crows, err := tx.QueryContext(ctx, `
		SELECT id FROM chunks
		WHERE (paper_id = ? AND kind IN ('abstract', 'note'))
		   OR (attachment_id = ? AND (doc_id IS NOT NULL OR kind = 'annotation'))
	`, paperID, attID)
	if err != nil {
		return nil, fmt.Errorf("chunk: snapshot chunk ids for %s/%s: %w", paperID, attID, err)
	}
	for crows.Next() {
		var cid int64
		if err := crows.Scan(&cid); err != nil {
			crows.Close()
			return nil, fmt.Errorf("chunk: scan chunk id snapshot: %w", err)
		}
		snap.oldChunkIDs = append(snap.oldChunkIDs, cid)
	}
	if err := crows.Err(); err != nil {
		crows.Close()
		return nil, fmt.Errorf("chunk: iterate chunk id snapshot: %w", err)
	}
	crows.Close()

	rows, err := tx.QueryContext(ctx, `
		SELECT e.model_id, e.input_hash, e.vec
		FROM embeddings e
		JOIN chunks c ON c.id = e.chunk_id
		WHERE (c.paper_id = ? AND c.kind IN ('abstract', 'note'))
		   OR (c.attachment_id = ? AND (c.doc_id IS NOT NULL OR c.kind = 'annotation'))
	`, paperID, attID)
	if err != nil {
		return nil, fmt.Errorf("chunk: snapshot embeddings for %s/%s: %w", paperID, attID, err)
	}
	defer rows.Close()

	for rows.Next() {
		var modelID, inputHash string
		var vec []byte
		if err := rows.Scan(&modelID, &inputHash, &vec); err != nil {
			return nil, fmt.Errorf("chunk: scan embedding snapshot: %w", err)
		}
		m, ok := snap.byModel[modelID]
		if !ok {
			m = make(map[string][]byte)
			snap.byModel[modelID] = m
		}
		vecCopy := make([]byte, len(vec))
		copy(vecCopy, vec)
		m[inputHash] = vecCopy
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chunk: iterate embedding snapshot: %w", err)
	}
	return snap, nil
}

func stampAndReuseEmbeddingsTx(
	ctx context.Context,
	tx *sql.Tx,
	paperID, paperTitle, chunkerVersion string,
	chunkIDs []int64,
	snap *cachedEmbeddingSnapshot,
	knownSpecs []embed.ModelSpec,
) ([]reusedEmbedding, error) {
	if len(chunkIDs) == 0 {
		return nil, nil
	}
	if paperID != "" {
		var canceled int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sched_paper_cancels WHERE paper_id = ?)`, paperID).Scan(&canceled); err != nil {
			return nil, fmt.Errorf("chunk: check paper cancel %q: %w", paperID, err)
		}
		if canceled != 0 {
			return nil, fmt.Errorf("%w: paper %s canceled", sched.ErrCanceled, paperID)
		}
	}
	var reused []reusedEmbedding
	for _, cid := range chunkIDs {
		var sectionPath, text string
		if err := tx.QueryRowContext(ctx, `SELECT section_path, text FROM chunks WHERE id = ?`, cid).Scan(&sectionPath, &text); err != nil {
			return nil, fmt.Errorf("chunk: load new chunk %d: %w", cid, err)
		}
		formatted := embed.FormatChunkInput(paperTitle, sectionPath, text)
		sum := sha256.Sum256([]byte(formatted))
		contentHash := hex.EncodeToString(sum[:])

		if _, err := tx.ExecContext(ctx,
			`UPDATE chunks SET chunker_version = ?, content_hash = ? WHERE id = ?`,
			chunkerVersion, contentHash, cid,
		); err != nil {
			return nil, fmt.Errorf("chunk: update metadata on chunk %d: %w", cid, err)
		}

		if snap == nil || len(snap.byModel) == 0 {
			continue
		}
		for _, spec := range knownSpecs {
			modelMap, ok := snap.byModel[spec.ID]
			if !ok {
				continue
			}
			ih := spec.DocumentInputHash(formatted)
			vecBytes, hit := modelMap[ih]
			if !hit {
				continue
			}
			vec := vindex.DecodeInt8(vecBytes)
			if err := vindex.UpsertEmbedding(ctx, tx, cid, spec.ID, ih, vec); err != nil {
				return nil, fmt.Errorf("chunk: reuse embedding (%s, %d): %w", spec.ID, cid, err)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE embeddings SET content_hash = ? WHERE chunk_id = ? AND model_id = ?
			`, contentHash, cid, spec.ID); err != nil {
				return nil, fmt.Errorf("chunk: set reused embedding content_hash (%s, %d): %w", spec.ID, cid, err)
			}
			reused = append(reused, reusedEmbedding{modelID: spec.ID, chunkID: cid, vec: vec})
		}
	}
	return reused, nil
}
