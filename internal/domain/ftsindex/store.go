package ftsindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var errNilTx = errors.New("ftsindex: nil transaction")

// PaperDoc holds the raw fields of a paper to be indexed in paper_fts.
type PaperDoc struct {
	Title    string
	Creators string
	Abstract string
	Venue    string
	Tags     string
	Notes    string
}

// InsertChunk indexes a chunk's text into chunk_fts under rowid = chunkID.
func InsertChunk(ctx context.Context, tx *sql.Tx, chunkID int64, text string) error {
	if tx == nil {
		return errNilTx
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO chunk_fts(rowid, text) VALUES (?, ?)`,
		chunkID, IndexText(text),
	); err != nil {
		return fmt.Errorf("ftsindex: insert chunk %d: %w", chunkID, err)
	}
	return nil
}

// ReplaceChunk replaces the chunk_fts entry for rowid = chunkID.
func ReplaceChunk(ctx context.Context, tx *sql.Tx, chunkID int64, text string) error {
	if tx == nil {
		return errNilTx
	}
	if err := DeleteChunk(ctx, tx, chunkID); err != nil {
		return err
	}
	return InsertChunk(ctx, tx, chunkID, text)
}

// DeleteChunk removes the chunk_fts entry for rowid = chunkID.
func DeleteChunk(ctx context.Context, tx *sql.Tx, chunkID int64) error {
	if tx == nil {
		return errNilTx
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM chunk_fts WHERE rowid = ?`,
		chunkID,
	); err != nil {
		return fmt.Errorf("ftsindex: delete chunk %d: %w", chunkID, err)
	}
	return nil
}

// ClearChunks deletes all rows from chunk_fts (for full rebuilds).
func ClearChunks(ctx context.Context, tx *sql.Tx) error {
	if tx == nil {
		return errNilTx
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_fts`); err != nil {
		return fmt.Errorf("ftsindex: clear chunks: %w", err)
	}
	return nil
}

// InsertPaper indexes a paper's fields into paper_fts under rowid = paperSeq.
func InsertPaper(ctx context.Context, tx *sql.Tx, paperSeq int64, doc PaperDoc) error {
	if tx == nil {
		return errNilTx
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO paper_fts(rowid, title, creators, abstract, venue, tags, notes) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		paperSeq,
		IndexText(doc.Title),
		IndexText(doc.Creators),
		IndexText(doc.Abstract),
		IndexText(doc.Venue),
		IndexText(doc.Tags),
		IndexText(doc.Notes),
	); err != nil {
		return fmt.Errorf("ftsindex: insert paper %d: %w", paperSeq, err)
	}
	return nil
}

// ReplacePaper replaces the paper_fts entry for rowid = paperSeq.
func ReplacePaper(ctx context.Context, tx *sql.Tx, paperSeq int64, doc PaperDoc) error {
	if tx == nil {
		return errNilTx
	}
	if err := DeletePaper(ctx, tx, paperSeq); err != nil {
		return err
	}
	return InsertPaper(ctx, tx, paperSeq, doc)
}

// DeletePaper removes the paper_fts entry for rowid = paperSeq.
func DeletePaper(ctx context.Context, tx *sql.Tx, paperSeq int64) error {
	if tx == nil {
		return errNilTx
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM paper_fts WHERE rowid = ?`,
		paperSeq,
	); err != nil {
		return fmt.Errorf("ftsindex: delete paper %d: %w", paperSeq, err)
	}
	return nil
}

// ClearPapers deletes all rows from paper_fts (for full rebuilds).
func ClearPapers(ctx context.Context, tx *sql.Tx) error {
	if tx == nil {
		return errNilTx
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM paper_fts`); err != nil {
		return fmt.Errorf("ftsindex: clear papers: %w", err)
	}
	return nil
}
