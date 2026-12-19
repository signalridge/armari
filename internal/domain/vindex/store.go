package vindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var errNilTx = errors.New("vindex: nil transaction")

// UpsertPaperEmbedding writes a paper-level int8 vector to paper_embeddings within tx.
func UpsertPaperEmbedding(ctx context.Context, tx *sql.Tx, paperID, modelID, inputHash string, vec []int8, updatedAt int64) error {
	if tx == nil {
		return errNilTx
	}
	if strings.TrimSpace(paperID) == "" {
		return errors.New("vindex: paper id must not be empty")
	}
	if strings.TrimSpace(modelID) == "" {
		return errors.New("vindex: model id must not be empty")
	}
	if len(vec) == 0 {
		return ErrEmptyVector
	}
	if updatedAt <= 0 {
		updatedAt = time.Now().UnixMilli()
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO paper_embeddings (paper_id, model_id, input_hash, vec, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(paper_id, model_id) DO UPDATE SET
		   input_hash = excluded.input_hash,
		   vec = excluded.vec,
		   updated_at = excluded.updated_at`,
		paperID, modelID, inputHash, EncodeInt8(vec), updatedAt,
	); err != nil {
		return fmt.Errorf("vindex: upsert paper embedding (%s, %s): %w", modelID, paperID, err)
	}
	return nil
}

// DeletePaperEmbedding deletes a single (paper_id, model_id) vector from paper_embeddings.
func DeletePaperEmbedding(ctx context.Context, tx *sql.Tx, paperID, modelID string) error {
	if strings.TrimSpace(paperID) == "" {
		return errors.New("vindex: paper id must not be empty")
	}
	if strings.TrimSpace(modelID) == "" {
		return errors.New("vindex: model id must not be empty")
	}
	return deleteEmbeddingsWhere(ctx, tx, `paper_id = ? AND model_id = ?`, paperID, modelID)
}

// DeleteEmbeddingsByPaper deletes all paper embeddings for paperID.
func DeleteEmbeddingsByPaper(ctx context.Context, tx *sql.Tx, paperID string) error {
	if strings.TrimSpace(paperID) == "" {
		return errors.New("vindex: paper id must not be empty")
	}
	return deleteEmbeddingsWhere(ctx, tx, `paper_id = ?`, paperID)
}

// DeleteEmbeddingsByModel deletes all paper embeddings for modelID.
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
	delQuery := `DELETE FROM paper_embeddings WHERE ` + where
	if _, err := tx.ExecContext(ctx, delQuery, args...); err != nil {
		return fmt.Errorf("vindex: delete paper embeddings: %w", err)
	}
	return nil
}
