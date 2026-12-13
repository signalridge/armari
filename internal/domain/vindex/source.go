package vindex

import (
	"context"
	"database/sql"
	"fmt"
)

// Source reads stored int8 embeddings for a model within a consistent read snapshot.
// Per spec.md §9.3 and M-A-15, the resident daemon maintains the single in-memory
// vector index directly on mutation; SQL is only scanned on initial load or model switch.
type Source interface {
	// ScanAll iterates all int8 embeddings for modelID within one snapshot.
	// The vec slice passed to fn is reused across calls and must be copied if retained.
	ScanAll(ctx context.Context, modelID string, fn func(chunkID int64, vec []int8) error) error
}

type sqlSource struct {
	db *sql.DB
}

// NewSQLSource returns a Source backed by a *sql.DB using the embeddings table
// from migrations/0001_init.sql.
func NewSQLSource(db *sql.DB) Source {
	return &sqlSource{db: db}
}

func (s *sqlSource) ScanAll(ctx context.Context, modelID string, fn func(chunkID int64, vec []int8) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("vindex: begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT chunk_id, vec FROM embeddings WHERE model_id = ?`, modelID)
	if err != nil {
		return fmt.Errorf("vindex: query embeddings: %w", err)
	}
	defer rows.Close()

	var buf []int8
	for rows.Next() {
		var chunkID int64
		var raw []byte
		if err := rows.Scan(&chunkID, &raw); err != nil {
			return fmt.Errorf("vindex: scan embedding: %w", err)
		}
		buf = decodeInt8Into(buf, raw)
		if err := fn(chunkID, buf); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("vindex: iterate embeddings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("vindex: commit read tx: %w", err)
	}
	return nil
}
