package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/domain/ident"
)

// RefMatchStats summarizes a reference matching or rematching pass.
type RefMatchStats struct {
	Total     int `json:"total"`
	Matched   int `json:"matched"`
	Ambiguous int `json:"ambiguous"`
	Updated   int `json:"updated"`
}

// ParsedRef describes a parsed bibliography reference to be persisted and matched.
type ParsedRef struct {
	Ordinal int
	Raw     string
	Title   string
	Authors string
	Year    *int
	DOI     string
}

// RematchOptions configures title normalization and ambiguity notifications during reference matching.
type RematchOptions struct {
	NormalizeTitle func(string) string
	OnAmbiguous    func(paperID string, ordinal int, title, reason string, candCount int)
}

func (o RematchOptions) normTitle(s string) string {
	if o.NormalizeTitle != nil {
		return o.NormalizeTitle(s)
	}
	return NormalizeTitle(s)
}

type refPaperEntry struct {
	id        string
	title     string
	normDOI   string
	normArXiv string
	normTitle string
	year      *int
	private   bool
}

type refPaperIndex struct {
	byDOI     map[string][]refPaperEntry
	byArXiv   map[string][]refPaperEntry
	byTitle   map[string][]refPaperEntry
	normTitle func(string) string
}

// AmbiguousRefCandidate describes a visible active library paper that matches an
// unmatched ambiguous reference.
type AmbiguousRefCandidate struct {
	PaperID string `json:"paperId"`
	Title   string `json:"title"`
	Year    *int   `json:"year,omitempty"`
	DOI     string `json:"doi,omitempty"`
	ArXivID string `json:"arxivId,omitempty"`
}

// AmbiguousRef describes an unmatched reference on a paper that collided across
// multiple candidate library papers and was therefore left unlinked.
type AmbiguousRef struct {
	RefID      string                  `json:"refId"`
	PaperID    string                  `json:"paperId"`
	Ordinal    int                     `json:"ordinal"`
	Raw        string                  `json:"raw"`
	Title      string                  `json:"title,omitempty"`
	Authors    string                  `json:"authors,omitempty"`
	Year       *int                    `json:"year,omitempty"`
	DOI        string                  `json:"doi,omitempty"`
	Reason     string                  `json:"reason"`
	Candidates []AmbiguousRefCandidate `json:"candidates"`
}

// RefDiffUpdate describes a single refs.matched_paper_id transition produced by
// ComputeRefRematchDiffsQuery and applied by ApplyRefDiffsTx.
type RefDiffUpdate struct {
	ID    string
	NewID string
}

func buildRefPaperIndexQuery(ctx context.Context, q rowsQueryer, normFn func(string) string) (*refPaperIndex, error) {
	if normFn == nil {
		normFn = NormalizeTitle
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id, COALESCE(doi, ''), COALESCE(arxiv_id, ''), title, year, private
		FROM papers
		WHERE deleted_at IS NULL
		ORDER BY added_at ASC, id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("library: query active papers for ref index: %w", err)
	}
	defer rows.Close()

	idx := &refPaperIndex{
		byDOI:     make(map[string][]refPaperEntry),
		byArXiv:   make(map[string][]refPaperEntry),
		byTitle:   make(map[string][]refPaperEntry),
		normTitle: normFn,
	}
	for rows.Next() {
		var id, rawDOI, rawArXiv, title string
		var yearNull sql.NullInt64
		var privInt int
		if err := rows.Scan(&id, &rawDOI, &rawArXiv, &title, &yearNull, &privInt); err != nil {
			return nil, fmt.Errorf("library: scan paper for ref index: %w", err)
		}

		normDOI, hasDOI := ident.NormalizeDOI(rawDOI)
		normArXiv, _, hasArXiv := ident.NormalizeArXiv(rawArXiv)
		if !hasArXiv && hasDOI && ident.IsArXivDOI(normDOI) {
			if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
				normArXiv = aid
				hasArXiv = true
			}
		}
		normTitle := normFn(title)
		var yearPtr *int
		if yearNull.Valid && yearNull.Int64 > 0 {
			y := int(yearNull.Int64)
			yearPtr = &y
		}

		entry := refPaperEntry{
			id:        id,
			title:     title,
			normDOI:   normDOI,
			normArXiv: normArXiv,
			normTitle: normTitle,
			year:      yearPtr,
			private:   privInt != 0,
		}
		if hasDOI {
			idx.byDOI[normDOI] = append(idx.byDOI[normDOI], entry)
		}
		if hasArXiv {
			idx.byArXiv[normArXiv] = append(idx.byArXiv[normArXiv], entry)
		}
		if normTitle != "" {
			idx.byTitle[normTitle] = append(idx.byTitle[normTitle], entry)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate papers for ref index: %w", err)
	}
	return idx, nil
}

func refYearCompatible(refYear, paperYear *int, normTitleRunes int) bool {
	if refYear != nil && *refYear > 0 && paperYear != nil && *paperYear > 0 {
		diff := *refYear - *paperYear
		if diff < 0 {
			diff = -diff
		}
		return diff <= 1
	}
	return normTitleRunes >= 12
}

func hasCJKRune(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

// match resolves a reference against active library papers. Duplicate DOIs or
// arXiv IDs are treated as ambiguous and left unlinked rather than silently
// picking the oldest paper (spec B-10).
func (idx *refPaperIndex) match(citingPaperID string, ordinal int, raw, title string, year *int, rawDOI string) (matchedID string, reason string, ambiguous bool, candCount int) {
	matchedID, reason, ambiguous, cands := idx.matchCandidates(citingPaperID, ordinal, raw, title, year, rawDOI)
	return matchedID, reason, ambiguous, len(cands)
}

func (idx *refPaperIndex) matchCandidates(citingPaperID string, _ int, raw, title string, year *int, rawDOI string) (matchedID string, reason string, ambiguous bool, candidates []refPaperEntry) {
	refDOI, hasRefDOI := ident.NormalizeDOI(rawDOI)
	if !hasRefDOI && raw != "" {
		if dois := ident.FindDOIs(raw); len(dois) == 1 {
			refDOI = dois[0]
			hasRefDOI = true
		}
	}

	var refArXiv string
	if hasRefDOI && ident.IsArXivDOI(refDOI) {
		if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(refDOI, "10.48550/arxiv.")); ok {
			refArXiv = aid
		}
	}
	if refArXiv == "" && raw != "" {
		if arxs := ident.FindArXivIDs(raw); len(arxs) == 1 {
			refArXiv = arxs[0].ID
		}
	}

	// 1. Exact normalized DOI match; multiple matches are ambiguous.
	if hasRefDOI {
		var doiMatches []refPaperEntry
		for _, cand := range idx.byDOI[refDOI] {
			if cand.id != citingPaperID {
				doiMatches = append(doiMatches, cand)
			}
		}
		if len(doiMatches) == 1 {
			return doiMatches[0].id, "doi", false, doiMatches
		}
		if len(doiMatches) > 1 {
			return "", "ambiguous_doi", true, doiMatches
		}
	}

	// 2. Exact normalized arXiv ID match (excluding formal DOI conflicts); multiple matches are ambiguous.
	if refArXiv != "" {
		var arxivMatches []refPaperEntry
		for _, cand := range idx.byArXiv[refArXiv] {
			if cand.id == citingPaperID {
				continue
			}
			if hasRefDOI && !ident.IsArXivDOI(refDOI) && cand.normDOI != "" && !ident.IsArXivDOI(cand.normDOI) && refDOI != cand.normDOI {
				continue
			}
			arxivMatches = append(arxivMatches, cand)
		}
		if len(arxivMatches) == 1 {
			return arxivMatches[0].id, "arxiv", false, arxivMatches
		}
		if len(arxivMatches) > 1 {
			return "", "ambiguous_arxiv", true, arxivMatches
		}
	}

	// 3. Normalized title + year (±1 year), guarding against short venue titles,
	// identifier conflicts, and ambiguous multi-paper collisions.
	normTitle := idx.normTitle(title)
	if normTitle == "" {
		return "", "", false, nil
	}
	runeCount := utf8.RuneCountInString(normTitle)
	wordCount := len(strings.Fields(normTitle))
	if wordCount < 2 && runeCount < 12 && !(year != nil && *year > 0 && hasCJKRune(normTitle) && runeCount >= 3) {
		return "", "", false, nil
	}

	var matches []refPaperEntry
	for _, cand := range idx.byTitle[normTitle] {
		if cand.id == citingPaperID {
			continue
		}
		if hasRefDOI && cand.normDOI != "" && refDOI != cand.normDOI {
			continue
		}
		if refArXiv != "" && cand.normArXiv != "" && refArXiv != cand.normArXiv {
			continue
		}
		if refYearCompatible(year, cand.year, runeCount) {
			matches = append(matches, cand)
		}
	}
	if len(matches) == 1 {
		return matches[0].id, "title", false, matches
	}
	if len(matches) > 1 {
		return "", "ambiguous_title", true, matches
	}
	return "", "", false, nil
}

// SaveParsedRefsTx replaces paperID's refs inside tx and matches them against
// active papers in the library.
func SaveParsedRefsTx(ctx context.Context, tx *sql.Tx, paperID string, refs []ParsedRef, opts RematchOptions) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM refs WHERE paper_id = ?`, paperID); err != nil {
		return fmt.Errorf("library: delete old refs for %s: %w", paperID, err)
	}
	idx, err := buildRefPaperIndexQuery(ctx, tx, opts.normTitle)
	if err != nil {
		return err
	}
	for _, r := range refs {
		idObj, err := uuid.NewV7()
		if err != nil {
			return fmt.Errorf("library: generate ref uuidv7: %w", err)
		}
		matchedID, reason, ambiguous, candCount := idx.match(paperID, r.Ordinal, r.Raw, r.Title, r.Year, r.DOI)
		if ambiguous && opts.OnAmbiguous != nil {
			opts.OnAmbiguous(paperID, r.Ordinal, r.Title, reason, candCount)
		}
		var matched sql.NullString
		if matchedID != "" {
			matched = sql.NullString{String: matchedID, Valid: true}
		}
		var yearVal sql.NullInt64
		if r.Year != nil && *r.Year > 0 {
			yearVal = sql.NullInt64{Int64: int64(*r.Year), Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO refs (id, paper_id, ordinal, raw, title, authors, year, doi, matched_paper_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, idObj.String(), paperID, r.Ordinal, r.Raw,
			nullString(r.Title), nullString(r.Authors), yearVal, nullString(r.DOI), matched); err != nil {
			return fmt.Errorf("library: insert ref %d for %s: %w", r.Ordinal, paperID, err)
		}
	}
	return nil
}

// ComputeRefRematchDiffsQuery evaluates matched_paper_id across all stored refs
// using a read-only queryer and returns the summary stats plus minimal diff
// updates to apply inside a short write transaction via ApplyRefDiffsTx.
func ComputeRefRematchDiffsQuery(ctx context.Context, q interface {
	rowQueryer
	rowsQueryer
}, opts RematchOptions) (RefMatchStats, []RefDiffUpdate, error) {
	var hasRefs int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM refs LIMIT 1)`).Scan(&hasRefs); err != nil {
		return RefMatchStats{}, nil, fmt.Errorf("library: check refs existence: %w", err)
	}
	if hasRefs == 0 {
		return RefMatchStats{}, nil, nil
	}

	idx, err := buildRefPaperIndexQuery(ctx, q, opts.normTitle)
	if err != nil {
		return RefMatchStats{}, nil, err
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id, paper_id, ordinal, raw, COALESCE(title, ''), year, COALESCE(doi, ''), matched_paper_id
		FROM refs
		ORDER BY paper_id ASC, ordinal ASC
	`)
	if err != nil {
		return RefMatchStats{}, nil, fmt.Errorf("library: query refs for rematch: %w", err)
	}
	defer rows.Close()

	var (
		stats RefMatchStats
		diffs []RefDiffUpdate
	)
	for rows.Next() {
		var (
			id, paperID, raw, title, doi, curID string
			ordinal                             int
			yearNull                            sql.NullInt64
			curNull                             sql.NullString
		)
		if err := rows.Scan(&id, &paperID, &ordinal, &raw, &title, &yearNull, &doi, &curNull); err != nil {
			return RefMatchStats{}, nil, fmt.Errorf("library: scan ref for rematch: %w", err)
		}
		var yearPtr *int
		if yearNull.Valid && yearNull.Int64 > 0 {
			y := int(yearNull.Int64)
			yearPtr = &y
		}
		if curNull.Valid {
			curID = curNull.String
		}

		stats.Total++
		newID, reason, ambiguous, candCount := idx.match(paperID, ordinal, raw, title, yearPtr, doi)
		if ambiguous {
			stats.Ambiguous++
			if opts.OnAmbiguous != nil && (curID != "" || newID != curID) {
				opts.OnAmbiguous(paperID, ordinal, title, reason, candCount)
			}
		}
		if newID != "" {
			stats.Matched++
		}
		if newID != curID {
			diffs = append(diffs, RefDiffUpdate{ID: id, NewID: newID})
			stats.Updated++
		}
	}
	if err := rows.Err(); err != nil {
		return RefMatchStats{}, nil, fmt.Errorf("library: iterate refs for rematch: %w", err)
	}
	return stats, diffs, nil
}

// ApplyRefDiffsTx persists matched_paper_id updates computed by ComputeRefRematchDiffsQuery.
func ApplyRefDiffsTx(ctx context.Context, tx *sql.Tx, diffs []RefDiffUpdate) error {
	for _, d := range diffs {
		var val sql.NullString
		if d.NewID != "" {
			val = sql.NullString{String: d.NewID, Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE refs SET matched_paper_id = ? WHERE id = ?`, val, d.ID); err != nil {
			return fmt.Errorf("library: update matched_paper_id on ref %s: %w", d.ID, err)
		}
	}
	return nil
}

// RematchRefsTx re-evaluates matched_paper_id across all stored refs inside tx
// against the current set of active library papers, leaving ambiguous DOI,
// arXiv, or title matches unlinked.
func RematchRefsTx(ctx context.Context, tx *sql.Tx, opts RematchOptions) (RefMatchStats, error) {
	stats, diffs, err := ComputeRefRematchDiffsQuery(ctx, tx, opts)
	if err != nil || len(diffs) == 0 {
		return stats, err
	}
	if err := ApplyRefDiffsTx(ctx, tx, diffs); err != nil {
		return RefMatchStats{}, err
	}
	return stats, nil
}

func isNilQueryer(q any) bool {
	if q == nil {
		return true
	}
	v := reflect.ValueOf(q)
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Func:
		return v.IsNil()
	default:
		return false
	}
}

// ListAmbiguousRefCandidates returns unmatched references for paperID that
// collide across multiple active library papers, along with their visible
// candidate papers. When allowPrivate is false, private candidate papers are
// excluded (omitting 1-candidate collisions so hidden private duplicates are not
// revealed) and querying a private paper returns ErrNotFound.
func (s *Store) ListAmbiguousRefCandidates(ctx context.Context, paperID string, allowPrivate bool, opts RematchOptions) ([]AmbiguousRef, error) {
	if s == nil || s.db == nil || s.db.Reader() == nil {
		return nil, fmt.Errorf("%w: database queryer is required", ErrInvalidInput)
	}
	return ListAmbiguousRefCandidates(ctx, s.db.Reader(), paperID, allowPrivate, opts)
}

// ListAmbiguousRefCandidates queries unmatched references for paperID using q
// and returns those that collide across multiple active library papers along with
// their visible candidate papers.
func ListAmbiguousRefCandidates(ctx context.Context, q interface {
	rowQueryer
	rowsQueryer
}, paperID string, allowPrivate bool, opts RematchOptions) ([]AmbiguousRef, error) {
	if isNilQueryer(q) {
		return nil, fmt.Errorf("%w: database queryer is required", ErrInvalidInput)
	}
	pid := strings.TrimSpace(paperID)
	if pid == "" {
		return nil, fmt.Errorf("%w: paperId is required", ErrInvalidInput)
	}

	var privInt int
	var deletedAt sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT private, deleted_at FROM papers WHERE id = ?`, pid).Scan(&privInt, &deletedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("library: lookup paper %q: %w", pid, err)
	}
	if deletedAt.Valid || (!allowPrivate && privInt != 0) {
		return nil, ErrNotFound
	}

	rows, err := q.QueryContext(ctx, `
		SELECT id, ordinal, raw, COALESCE(title, ''), COALESCE(authors, ''), year, COALESCE(doi, '')
		FROM refs
		WHERE paper_id = ? AND matched_paper_id IS NULL
		ORDER BY ordinal ASC, id ASC
	`, pid)
	if err != nil {
		return nil, fmt.Errorf("library: query unmatched refs for %s: %w", pid, err)
	}
	defer rows.Close()

	type unmatchedRef struct {
		id      string
		ordinal int
		raw     string
		title   string
		authors string
		year    *int
		doi     string
	}
	var unmatched []unmatchedRef
	for rows.Next() {
		var r unmatchedRef
		var yearNull sql.NullInt64
		if err := rows.Scan(&r.id, &r.ordinal, &r.raw, &r.title, &r.authors, &yearNull, &r.doi); err != nil {
			return nil, fmt.Errorf("library: scan unmatched ref: %w", err)
		}
		if yearNull.Valid && yearNull.Int64 > 0 {
			y := int(yearNull.Int64)
			r.year = &y
		}
		unmatched = append(unmatched, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate unmatched refs: %w", err)
	}
	out := []AmbiguousRef{}
	if len(unmatched) == 0 {
		return out, nil
	}

	idx, err := buildRefPaperIndexQuery(ctx, q, opts.normTitle)
	if err != nil {
		return nil, err
	}

	for _, r := range unmatched {
		_, reason, ambiguous, cands := idx.matchCandidates(pid, r.ordinal, r.raw, r.title, r.year, r.doi)
		if !ambiguous {
			continue
		}
		seenCand := make(map[string]bool, len(cands))
		var visibleCands []AmbiguousRefCandidate
		for _, c := range cands {
			if (!allowPrivate && c.private) || seenCand[c.id] {
				continue
			}
			seenCand[c.id] = true
			visibleCands = append(visibleCands, AmbiguousRefCandidate{
				PaperID: c.id,
				Title:   c.title,
				Year:    c.year,
				DOI:     c.normDOI,
				ArXivID: c.normArXiv,
			})
		}
		// Never expose a 1-candidate ambiguity when private candidates were filtered out,
		// as doing so acts as an existence oracle for a hidden private duplicate.
		if len(visibleCands) < 2 {
			continue
		}
		out = append(out, AmbiguousRef{
			RefID:      r.id,
			PaperID:    pid,
			Ordinal:    r.ordinal,
			Raw:        r.raw,
			Title:      r.title,
			Authors:    r.authors,
			Year:       r.year,
			DOI:        r.doi,
			Reason:     reason,
			Candidates: visibleCands,
		})
	}
	return out, nil
}
