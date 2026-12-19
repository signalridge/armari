package vindex

import (
	"context"
	"database/sql"
	"fmt"
)

// Source reads stored int8 paper embeddings for a model within a consistent read snapshot.
// Per spec §5.1, the resident daemon maintains the single in-memory vector index
// keyed by papers.seq directly on mutation; SQL is only scanned on initial load or model switch.
type Source interface {
	// ScanAll iterates all int8 paper embeddings for modelID within one snapshot,
	// keyed by papers.seq. Soft-deleted and private papers are intentionally kept
	// in memory so trash restore recovers vectors without reloading; query paths
	// enforce deleted_at IS NULL and private visibility against SQLite.
	// The vec slice passed to fn is reused across calls and must be copied if retained.
	ScanAll(ctx context.Context, modelID string, fn func(paperSeq int64, vec []int8) error) error
}

type sqlSource struct {
	db *sql.DB
}

// NewSQLSource returns a Source backed by a *sql.DB using paper_embeddings joined
// with papers (migrations/0002_paper_index.sql).
func NewSQLSource(db *sql.DB) Source {
	return &sqlSource{db: db}
}

func (s *sqlSource) ScanAll(ctx context.Context, modelID string, fn func(paperSeq int64, vec []int8) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("vindex: begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT p.seq, pe.vec
		FROM paper_embeddings pe
		JOIN papers p ON p.id = pe.paper_id
		WHERE pe.model_id = ?`, modelID)
	if err != nil {
		return fmt.Errorf("vindex: query paper_embeddings: %w", err)
	}
	defer rows.Close()

	var buf []int8
	for rows.Next() {
		var paperSeq int64
		var raw []byte
		if err := rows.Scan(&paperSeq, &raw); err != nil {
			return fmt.Errorf("vindex: scan paper embedding: %w", err)
		}
		buf = decodeInt8Into(buf, raw)
		if err := fn(paperSeq, buf); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("vindex: iterate paper_embeddings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("vindex: commit read tx: %w", err)
	}
	return nil
}
