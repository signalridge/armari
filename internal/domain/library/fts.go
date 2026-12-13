package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/signalridge/armari/internal/domain/ftsindex"
)

// RebuildPaperFTS clears paper_fts and rebuilds it from scratch for all
// non-deleted papers using ftsindex.IndexText (spec.md §5.5).
func (s *Store) RebuildPaperFTS(ctx context.Context) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return s.RebuildPaperFTSTx(ctx, tx)
	})
}

// RebuildPaperFTSTx clears paper_fts and rebuilds it inside tx for all
// non-deleted papers (spec.md §5.5).
func (s *Store) RebuildPaperFTSTx(ctx context.Context, tx *sql.Tx) error {
	if tx == nil {
		return errors.New("library: nil tx")
	}
	if err := ftsindex.ClearPapers(ctx, tx); err != nil {
		return err
	}

	rows, err := tx.QueryContext(ctx, `
			SELECT id, seq, title, abstract, venue, venue_short
			FROM papers
			WHERE deleted_at IS NULL
			ORDER BY seq ASC
		`)
	if err != nil {
		return fmt.Errorf("library: scan papers for fts rebuild: %w", err)
	}

	type paperRow struct {
		id         string
		seq        int64
		title      string
		abstract   string
		venue      string
		venueShort string
	}
	var list []paperRow
	for rows.Next() {
		var r paperRow
		if err := rows.Scan(&r.id, &r.seq, &r.title, &r.abstract, &r.venue, &r.venueShort); err != nil {
			_ = rows.Close()
			return fmt.Errorf("library: scan paper fts row: %w", err)
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("library: iterate paper fts rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("library: close paper fts rows: %w", err)
	}

	for _, r := range list {
		doc, err := buildPaperFTSDocTx(ctx, tx, r.id, r.title, r.abstract, r.venue, r.venueShort)
		if err != nil {
			return err
		}
		if err := ftsindex.InsertPaper(ctx, tx, r.seq, doc); err != nil {
			return err
		}
	}
	if err := bumpMetaGenTx(ctx, tx, "paper_fts_gen"); err != nil {
		return fmt.Errorf("library: bump paper_fts_gen: %w", err)
	}
	return nil
}

func bumpMetaGenTx(ctx context.Context, tx *sql.Tx, key string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO meta(key, value) VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(meta.value AS INTEGER) + 1 AS TEXT)
	`, key)
	return err
}

func syncPaperFTSTx(ctx context.Context, tx *sql.Tx, paperID string) error {
	var seq int64
	var title, abstract, venue, venueShort string
	var deletedAt sql.NullInt64
	err := tx.QueryRowContext(ctx,
		`SELECT seq, title, abstract, venue, venue_short, deleted_at FROM papers WHERE id = ?`,
		paperID,
	).Scan(&seq, &title, &abstract, &venue, &venueShort, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("library: load paper %s for fts sync: %w", paperID, err)
	}
	if deletedAt.Valid {
		return ftsindex.DeletePaper(ctx, tx, seq)
	}
	doc, err := buildPaperFTSDocTx(ctx, tx, paperID, title, abstract, venue, venueShort)
	if err != nil {
		return err
	}
	return ftsindex.ReplacePaper(ctx, tx, seq, doc)
}

func buildPaperFTSDocTx(ctx context.Context, tx *sql.Tx, paperID, title, abstract, venue, venueShort string) (ftsindex.PaperDoc, error) {
	creatorsStr, err := loadPaperCreatorsFTSTx(ctx, tx, paperID)
	if err != nil {
		return ftsindex.PaperDoc{}, err
	}
	tagsStr, err := loadPaperTagsFTSTx(ctx, tx, paperID)
	if err != nil {
		return ftsindex.PaperDoc{}, err
	}
	notesStr, err := loadPaperNotesFTSTx(ctx, tx, paperID)
	if err != nil {
		return ftsindex.PaperDoc{}, err
	}

	venueText := venue
	if venueShort != "" && !strings.EqualFold(venueShort, venue) {
		if venueText == "" {
			venueText = venueShort
		} else {
			venueText += " " + venueShort
		}
	}

	return ftsindex.PaperDoc{
		Title:    title,
		Creators: creatorsStr,
		Abstract: abstract,
		Venue:    venueText,
		Tags:     tagsStr,
		Notes:    notesStr,
	}, nil
}

func loadPaperCreatorsFTSTx(ctx context.Context, tx *sql.Tx, paperID string) (string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT c.family, c.given, COALESCE(c.literal, '')
		FROM paper_creators pc
		JOIN creators c ON c.id = pc.creator_id
		WHERE pc.paper_id = ?
		ORDER BY
			CASE pc.role WHEN 'author' THEN 0 WHEN 'editor' THEN 1 WHEN 'translator' THEN 2 ELSE 3 END,
			pc.position ASC
	`, paperID)
	if err != nil {
		return "", fmt.Errorf("library: load fts creators: %w", err)
	}
	defer rows.Close()

	var parts []string
	for rows.Next() {
		var family, given, literal string
		if err := rows.Scan(&family, &given, &literal); err != nil {
			return "", fmt.Errorf("library: scan fts creator: %w", err)
		}
		if literal != "" {
			parts = append(parts, literal)
		}
		if given != "" && family != "" {
			parts = append(parts, given+" "+family)
			// When both family and given contain CJK characters, also emit family+given
			// without space so ftsindex.IndexText generates the cross-boundary bigram.
			if hasCJK(family) && hasCJK(given) {
				parts = append(parts, family+given)
			}
		} else if family != "" {
			parts = append(parts, family)
		} else if given != "" {
			parts = append(parts, given)
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("library: iterate fts creators: %w", err)
	}
	return strings.Join(parts, " "), nil
}

func loadPaperTagsFTSTx(ctx context.Context, tx *sql.Tx, paperID string) (string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT t.name
		FROM paper_tags pt
		JOIN tags t ON t.id = pt.tag_id
		WHERE pt.paper_id = ?
		ORDER BY t.name COLLATE NOCASE ASC
	`, paperID)
	if err != nil {
		return "", fmt.Errorf("library: load fts tags: %w", err)
	}
	defer rows.Close()

	var parts []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", fmt.Errorf("library: scan fts tag: %w", err)
		}
		parts = append(parts, name)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("library: iterate fts tags: %w", err)
	}
	return strings.Join(parts, " "), nil
}

func loadPaperNotesFTSTx(ctx context.Context, tx *sql.Tx, paperID string) (string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT body_md FROM notes WHERE paper_id = ? ORDER BY created_at ASC, id ASC
	`, paperID)
	if err != nil {
		return "", fmt.Errorf("library: load fts notes: %w", err)
	}
	defer rows.Close()

	var parts []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return "", fmt.Errorf("library: scan fts note: %w", err)
		}
		parts = append(parts, body)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("library: iterate fts notes: %w", err)
	}
	return strings.Join(parts, "\n"), nil
}

func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
			return true
		}
	}
	return false
}
