package ftsindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var errNilTx = errors.New("ftsindex: nil transaction")

// PaperDoc holds the raw metadata fields of a paper to be indexed in paper_fts.
type PaperDoc struct {
	Title    string
	Creators string
	Abstract string
	Venue    string
	Tags     string
	Notes    string
}

// PaperBodyDoc holds the headings and non-reference body text of one PDF
// attachment to be indexed in paper_body_fts under rowid = paper_docs.seq.
type PaperBodyDoc struct {
	Headings string
	Body     string
}

// InsertPaperBody indexes an attachment's headings and body into paper_body_fts
// under rowid = docSeq.
func InsertPaperBody(ctx context.Context, tx *sql.Tx, docSeq int64, doc PaperBodyDoc) error {
	if tx == nil {
		return errNilTx
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO paper_body_fts(rowid, headings, body) VALUES (?, ?, ?)`,
		docSeq,
		IndexText(doc.Headings),
		IndexText(doc.Body),
	); err != nil {
		return fmt.Errorf("ftsindex: insert paper body %d: %w", docSeq, err)
	}
	return nil
}

// ReplacePaperBody deletes any existing row for docSeq in contentless
// paper_body_fts before inserting the updated text (preventing silent duplicate
// FTS5 index entries on re-parse).
func ReplacePaperBody(ctx context.Context, tx *sql.Tx, docSeq int64, doc PaperBodyDoc) error {
	if tx == nil {
		return errNilTx
	}
	if err := DeletePaperBody(ctx, tx, docSeq); err != nil {
		return err
	}
	return InsertPaperBody(ctx, tx, docSeq, doc)
}

// DeletePaperBody removes the paper_body_fts entry for rowid = docSeq.
func DeletePaperBody(ctx context.Context, tx *sql.Tx, docSeq int64) error {
	if tx == nil {
		return errNilTx
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM paper_body_fts WHERE rowid = ?`,
		docSeq,
	); err != nil {
		return fmt.Errorf("ftsindex: delete paper body %d: %w", docSeq, err)
	}
	return nil
}

// ClearPaperBodies deletes all rows from paper_body_fts (for full rebuilds).
func ClearPaperBodies(ctx context.Context, tx *sql.Tx) error {
	if tx == nil {
		return errNilTx
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM paper_body_fts`); err != nil {
		return fmt.Errorf("ftsindex: clear paper bodies: %w", err)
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
