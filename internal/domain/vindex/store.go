package vindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

var errNilTx = errors.New("vindex: nil transaction")

// UpsertEmbedding writes an int8 vector to embeddings within tx (spec.md §9.3).
func UpsertEmbedding(ctx context.Context, tx *sql.Tx, chunkID int64, modelID, inputHash string, vec []int8) error {
	if tx == nil {
		return errNilTx
	}
	if chunkID < 0 {
		return ErrInvalidID
	}
	if strings.TrimSpace(modelID) == "" {
		return errors.New("vindex: model id must not be empty")
	}
	if len(vec) == 0 {
		return ErrEmptyVector
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO embeddings (chunk_id, model_id, input_hash, vec)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(chunk_id, model_id) DO UPDATE SET input_hash = excluded.input_hash, vec = excluded.vec`,
		chunkID, modelID, inputHash, EncodeInt8(vec),
	); err != nil {
		return fmt.Errorf("vindex: upsert embedding (%s, %d): %w", modelID, chunkID, err)
	}
	return nil
}

// DeleteEmbedding deletes a single (chunk_id, model_id) vector from embeddings.
func DeleteEmbedding(ctx context.Context, tx *sql.Tx, chunkID int64, modelID string) error {
	if chunkID < 0 {
		return ErrInvalidID
	}
	if strings.TrimSpace(modelID) == "" {
		return errors.New("vindex: model id must not be empty")
	}
	return deleteEmbeddingsWhere(ctx, tx, `chunk_id = ? AND model_id = ?`, chunkID, modelID)
}

// DeleteEmbeddingsByChunk deletes all embeddings for chunkID.
func DeleteEmbeddingsByChunk(ctx context.Context, tx *sql.Tx, chunkID int64) error {
	if chunkID < 0 {
		return ErrInvalidID
	}
	return deleteEmbeddingsWhere(ctx, tx, `chunk_id = ?`, chunkID)
}

// DeleteEmbeddingsByDoc deletes all embeddings belonging to chunks of parsed docID.
func DeleteEmbeddingsByDoc(ctx context.Context, tx *sql.Tx, docID string) error {
	if strings.TrimSpace(docID) == "" {
		return errors.New("vindex: doc id must not be empty")
	}
	return deleteEmbeddingsWhere(ctx, tx, `chunk_id IN (SELECT id FROM chunks WHERE doc_id = ?)`, docID)
}

// DeleteEmbeddingsByAttachment deletes all embeddings belonging to chunks of attachmentID.
func DeleteEmbeddingsByAttachment(ctx context.Context, tx *sql.Tx, attachmentID string) error {
	if strings.TrimSpace(attachmentID) == "" {
		return errors.New("vindex: attachment id must not be empty")
	}
	return deleteEmbeddingsWhere(
		ctx, tx,
		`chunk_id IN (SELECT id FROM chunks WHERE attachment_id = ? OR doc_id IN (SELECT id FROM parsed_docs WHERE attachment_id = ?))`,
		attachmentID, attachmentID,
	)
}

// DeleteEmbeddingsByPaper deletes all embeddings belonging to chunks of paperID.
func DeleteEmbeddingsByPaper(ctx context.Context, tx *sql.Tx, paperID string) error {
	if strings.TrimSpace(paperID) == "" {
		return errors.New("vindex: paper id must not be empty")
	}
	return deleteEmbeddingsWhere(ctx, tx, `chunk_id IN (SELECT id FROM chunks WHERE paper_id = ?)`, paperID)
}

// DeleteEmbeddingsByModel deletes all embeddings for modelID.
func DeleteEmbeddingsByModel(ctx context.Context, tx *sql.Tx, modelID string) error {
	if strings.TrimSpace(modelID) == "" {
		return errors.New("vindex: model id must not be empty")
	}
	return deleteEmbeddingsWhere(ctx, tx, `model_id = ?`, modelID)
}

func deleteEmbeddingsWhere(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	if tx == nil {
		return errNilTx
	}
	delQuery := `DELETE FROM embeddings WHERE ` + where
	if _, err := tx.ExecContext(ctx, delQuery, args...); err != nil {
		return fmt.Errorf("vindex: delete embeddings: %w", err)
	}
	return nil
}
