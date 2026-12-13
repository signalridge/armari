package library

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/signalridge/armari/internal/domain/model"
)

// metaKeyCreatorsNormalized records that the stored creators were passed
// through model.NormalizeCreator once. Bump the suffix when NormalizeCreator
// gains rules that existing rows should pick up.
const metaKeyCreatorsNormalized = "maint:creators_normalized:v1"

// NormalizeStoredCreatorsResult reports what NormalizeStoredCreators changed.
type NormalizeStoredCreatorsResult struct {
	// Creators is the number of creator rows renamed.
	Creators int
	// Papers is the number of papers whose author list changed (their search
	// documents are refreshed).
	Papers int
	// PaperIDs lists those papers (sorted) so callers can publish change events.
	PaperIDs []string
}

// NormalizeStoredCreators re-applies model.NormalizeCreator to every stored
// creator row, so libraries ingested before the normaliser existed get the
// same ALL-CAPS and organisation repairs as new ingests. Rows are only renamed
// in place: ids and paper_creators links never change and rows are never
// merged. Sync identifies a paper's creators by id, so folding rows would pick
// different ids on devices that hold different rows and duplicate authors in a
// merge; renaming gives every device identical (id, name) pairs. Citation keys
// are stored on papers and are never regenerated here. It is idempotent: a
// second run changes nothing.
func (s *Store) NormalizeStoredCreators(ctx context.Context) (NormalizeStoredCreatorsResult, error) {
	var res NormalizeStoredCreatorsResult
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		res, err = normalizeStoredCreatorsTx(ctx, tx)
		return err
	})
	return res, err
}

// NormalizeStoredCreatorsOnce runs NormalizeStoredCreators the first time it is
// called for a library and records that in meta, so later opens skip the scan.
func (s *Store) NormalizeStoredCreatorsOnce(ctx context.Context) (NormalizeStoredCreatorsResult, error) {
	var res NormalizeStoredCreatorsResult
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var done string
		switch err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyCreatorsNormalized).Scan(&done); err {
		case nil:
			return nil
		case sql.ErrNoRows:
		default:
			return fmt.Errorf("library: read creators-normalized marker: %w", err)
		}
		var err error
		if res, err = normalizeStoredCreatorsTx(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO meta(key, value) VALUES (?, '1') ON CONFLICT(key) DO UPDATE SET value = '1'`,
			metaKeyCreatorsNormalized); err != nil {
			return fmt.Errorf("library: record creators-normalized marker: %w", err)
		}
		return nil
	})
	return res, err
}

type storedCreator struct {
	id, family, given, literal, orcid string
}

func (c storedCreator) model() model.Creator {
	return model.Creator{Family: c.family, Given: c.given, Literal: c.literal, ORCID: c.orcid}
}

func normalizeStoredCreatorsTx(ctx context.Context, tx *sql.Tx) (NormalizeStoredCreatorsResult, error) {
	var res NormalizeStoredCreatorsResult
	rows, err := tx.QueryContext(ctx, `SELECT id, family, given, COALESCE(literal, ''), COALESCE(orcid, '') FROM creators ORDER BY id`)
	if err != nil {
		return res, fmt.Errorf("library: scan creators for normalisation: %w", err)
	}
	var all []storedCreator
	for rows.Next() {
		var c storedCreator
		if err := rows.Scan(&c.id, &c.family, &c.given, &c.literal, &c.orcid); err != nil {
			_ = rows.Close()
			return res, fmt.Errorf("library: scan creator: %w", err)
		}
		all = append(all, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return res, fmt.Errorf("library: iterate creators: %w", err)
	}
	_ = rows.Close()

	affected := map[string]bool{}
	for _, c := range all {
		n := model.NormalizeCreator(c.model())
		if n.Family == c.family && n.Given == c.given && n.Literal == c.literal {
			continue
		}
		res.Creators++
		prows, err := tx.QueryContext(ctx, `SELECT DISTINCT paper_id FROM paper_creators WHERE creator_id = ?`, c.id)
		if err != nil {
			return res, fmt.Errorf("library: list papers of creator %s: %w", c.id, err)
		}
		for prows.Next() {
			var pid string
			if err := prows.Scan(&pid); err != nil {
				_ = prows.Close()
				return res, fmt.Errorf("library: scan creator paper: %w", err)
			}
			affected[pid] = true
		}
		if err := prows.Err(); err != nil {
			_ = prows.Close()
			return res, err
		}
		_ = prows.Close()

		if _, err := tx.ExecContext(ctx, `UPDATE creators SET family = ?, given = ?, literal = ? WHERE id = ?`,
			n.Family, n.Given, nullString(n.Literal), c.id); err != nil {
			return res, fmt.Errorf("library: update creator %s: %w", c.id, err)
		}
	}

	ids := make([]string, 0, len(affected))
	for pid := range affected {
		ids = append(ids, pid)
	}
	sort.Strings(ids)
	for _, pid := range ids {
		if err := syncPaperFTSTx(ctx, tx, pid); err != nil {
			return res, err
		}
	}
	res.Papers = len(ids)
	res.PaperIDs = ids
	return res, nil
}
