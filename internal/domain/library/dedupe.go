package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
)

// DuplicateReason identifies why another paper matched as a duplicate candidate.
type DuplicateReason string

const (
	// DuplicateByDOI indicates identical normalized DOIs (spec.md §6.3).
	DuplicateByDOI DuplicateReason = "doi"
	// DuplicateByArXiv indicates identical normalized arXiv IDs without version.
	DuplicateByArXiv DuplicateReason = "arxiv"
	// DuplicateByTitle indicates identical normalized title with year difference <= 1.
	DuplicateByTitle DuplicateReason = "title"
)

// DuplicateCandidate describes an active paper matching a duplicate check.
type DuplicateCandidate struct {
	PaperID string          `json:"paperId"`
	Title   string          `json:"title"`
	Year    *int            `json:"year,omitempty"`
	DOI     string          `json:"doi,omitempty"`
	ArXivID string          `json:"arxivId,omitempty"`
	Reason  DuplicateReason `json:"reason"`
}

// DuplicateQuery specifies fields to check for duplicates against active papers.
type DuplicateQuery struct {
	ExcludeID string
	DOI       string
	ArXivID   string
	Title     string
	Year      *int
}

// DuplicateResolution describes the outcome of ResolveDuplicateDraft (spec.md §6.3).
type DuplicateResolution struct {
	AutoMerged      bool                 `json:"autoMerged"`
	MarkedDuplicate bool                 `json:"markedDuplicate"`
	KeptPaperID     string               `json:"keptPaperId,omitempty"`
	RemovedDraftID  string               `json:"removedDraftId,omitempty"`
	Candidates      []DuplicateCandidate `json:"candidates,omitempty"`
	DeletedChunkIDs []int64              `json:"-"`
	MovedChunks     int                  `json:"-"`
}

// ExtractionEditResolution chooses which paper's extraction edit wins on conflict.
type ExtractionEditResolution string

const (
	ExtractionEditResolutionKeep   ExtractionEditResolution = "keep"
	ExtractionEditResolutionSource ExtractionEditResolution = "source"
)

// MergeExtractionEditValue captures one side of a conflicting extraction_edits row.
type MergeExtractionEditValue struct {
	Op            string  `json:"op"`
	Value         *string `json:"value,omitempty"`
	SchemaVersion int     `json:"schemaVersion"`
	Locator       *string `json:"locator,omitempty"`
	UpdatedAt     int64   `json:"updatedAt"`
}

// MergeExtractionEditConflict describes an extraction_edits collision at (SchemaID, Path)
// between the keep and source papers.
type MergeExtractionEditConflict struct {
	SchemaID string                   `json:"schemaId"`
	Path     string                   `json:"path"`
	Keep     MergeExtractionEditValue `json:"keep"`
	Source   MergeExtractionEditValue `json:"source"`
}

// MergeExtractionEditResolution specifies an explicit conflict resolution for one edit path.
type MergeExtractionEditResolution struct {
	SchemaID string                   `json:"schemaId"`
	Path     string                   `json:"path"`
	Choice   ExtractionEditResolution `json:"choice"`
}

// MergeConflictError is returned by MergePapers when keep and source have
// conflicting user extraction_edits without explicit resolutions.
type MergeConflictError struct {
	Conflicts []MergeExtractionEditConflict
}

func (e *MergeConflictError) Error() string {
	return fmt.Sprintf("library: merge has %d conflicting extraction edits", len(e.Conflicts))
}

// MergeOptions configures which values from source override keep in MergePapers.
// Field names in TakeFromSource use SQL column names (e.g. "title", "abstract",
// "year", "date", "venue", "venue_short", "volume", "issue", "pages",
// "publisher", "doi", "arxiv_id", "pmid", "url", "language", "type", "status",
// "rating", "flagged", "private", "read_status", "creators", "extra").
// CitationKey always stays with the kept paper per spec.md §6.3 unless
// explicitly overridden in Overrides.
type MergeOptions struct {
	TakeFromSource            []string
	Overrides                 *PaperUpdate
	ExtractionEditResolutions []MergeExtractionEditResolution
}

// NormalizeTitle normalizes a title for duplicate comparison by applying NFKC
// normalization, lowercasing, replacing punctuation/whitespace runs with single
// spaces, and trimming edges.
func NormalizeTitle(title string) string {
	s := norm.NFKC.String(title)
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(unicode.ToLower(r))
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// FindDuplicates finds candidate duplicate active papers for an existing paper ID
// by normalized DOI, normalized arXiv ID, and normalized title + year (±1 year).
func (s *Store) FindDuplicates(ctx context.Context, paperID string) ([]DuplicateCandidate, error) {
	if paperID == "" {
		return nil, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	var q DuplicateQuery
	var year sql.NullInt64
	var doi, arxivID sql.NullString
	err := s.db.Reader().QueryRowContext(ctx,
		`SELECT id, title, year, doi, arxiv_id FROM papers WHERE id = ?`, paperID,
	).Scan(&q.ExcludeID, &q.Title, &year, &doi, &arxivID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("library: load paper for duplicate check: %w", err)
	}
	if year.Valid {
		y := int(year.Int64)
		q.Year = &y
	}
	q.DOI = doi.String
	q.ArXivID = arxivID.String

	return findDuplicatesTx(ctx, s.db.Reader(), q)
}

// FindDuplicateCandidates finds active papers matching q by DOI, arXiv ID, or
// normalized title + year (±1 year).
func (s *Store) FindDuplicateCandidates(ctx context.Context, q DuplicateQuery) ([]DuplicateCandidate, error) {
	return findDuplicatesTx(ctx, s.db.Reader(), q)
}

func findDuplicatesTx(ctx context.Context, q rowQueryer, target DuplicateQuery) ([]DuplicateCandidate, error) {
	seen := make(map[string]DuplicateCandidate)
	var order []string

	addCandidate := func(c DuplicateCandidate) {
		if _, exists := seen[c.PaperID]; exists {
			return
		}
		seen[c.PaperID] = c
		order = append(order, c.PaperID)
	}

	normDOI := normalizeDOIValue(target.DOI)
	if normDOI != "" {
		cands, err := queryDuplicateRows(ctx, q,
			`SELECT id, title, year, doi, arxiv_id FROM papers
			 WHERE deleted_at IS NULL AND id <> ? AND doi = ?
			 ORDER BY added_at ASC, seq ASC`,
			DuplicateByDOI, target.ExcludeID, normDOI,
		)
		if err != nil {
			return nil, err
		}
		for _, c := range cands {
			addCandidate(c)
		}
	}

	normArXiv, _ := normalizeArXivValue(target.ArXivID)
	if normArXiv != "" {
		cands, err := queryDuplicateRows(ctx, q,
			`SELECT id, title, year, doi, arxiv_id FROM papers
			 WHERE deleted_at IS NULL AND id <> ? AND arxiv_id = ?
			 ORDER BY added_at ASC, seq ASC`,
			DuplicateByArXiv, target.ExcludeID, normArXiv,
		)
		if err != nil {
			return nil, err
		}
		for _, c := range cands {
			addCandidate(c)
		}
	}

	normTitle := NormalizeTitle(target.Title)
	if normTitle != "" {
		var sqlQuery string
		var args []any
		if target.Year != nil {
			sqlQuery = `SELECT id, title, year, doi, arxiv_id FROM papers
				WHERE deleted_at IS NULL AND id <> ? AND title <> ''
				  AND year IS NOT NULL AND ABS(year - ?) <= 1
				ORDER BY added_at ASC, seq ASC`
			args = []any{target.ExcludeID, *target.Year}
		} else {
			sqlQuery = `SELECT id, title, year, doi, arxiv_id FROM papers
				WHERE deleted_at IS NULL AND id <> ? AND title <> ''
				  AND year IS NULL
				ORDER BY added_at ASC, seq ASC`
			args = []any{target.ExcludeID}
		}
		cands, err := queryDuplicateRows(ctx, q, sqlQuery, DuplicateByTitle, args...)
		if err != nil {
			return nil, err
		}
		for _, c := range cands {
			if NormalizeTitle(c.Title) == normTitle {
				addCandidate(c)
			}
		}
	}

	out := make([]DuplicateCandidate, 0, len(order))
	for _, id := range order {
		out = append(out, seen[id])
	}
	return out, nil
}

func queryDuplicateRows(ctx context.Context, q rowQueryer, sqlStr string, reason DuplicateReason, args ...any) ([]DuplicateCandidate, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, fmt.Errorf("library: query duplicates (%s): %w", reason, err)
	}
	defer rows.Close()

	var out []DuplicateCandidate
	for rows.Next() {
		var c DuplicateCandidate
		var year sql.NullInt64
		var doi, arxivID sql.NullString
		if err := rows.Scan(&c.PaperID, &c.Title, &year, &doi, &arxivID); err != nil {
			return nil, fmt.Errorf("library: scan duplicate candidate: %w", err)
		}
		if year.Valid {
			y := int(year.Int64)
			c.Year = &y
		}
		c.DOI = doi.String
		c.ArXivID = arxivID.String
		c.Reason = reason
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate duplicate candidates: %w", err)
	}
	return out, nil
}

// ResolveDuplicateDraft checks draftID against active papers and applies the
// duplicate rules from spec.md §6.3:
//   - If an active paper has the same DOI or arXiv ID and the draft has no user
//     edits, its attachments are moved to the existing paper as role "supplement"
//     (noting "另一版本") and the draft is deleted.
//   - Otherwise, if any DOI, arXiv ID, or title+year (±1) duplicate exists, both
//     sides are kept and marked as suspected duplicates in extra.suspected_duplicates.
func (s *Store) ResolveDuplicateDraft(ctx context.Context, draftID string) (DuplicateResolution, error) {
	if draftID == "" {
		return DuplicateResolution{}, fmt.Errorf("%w: empty draft id", ErrInvalidInput)
	}

	var res DuplicateResolution
	var notifyIDs []string

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		res, notifyIDs, txErr = ResolveDuplicateDraftTx(ctx, tx, s.nowMilli(), draftID, false)
		return txErr
	})
	if err != nil {
		return DuplicateResolution{}, err
	}

	s.notifyPapersChanged(notifyIDs...)
	return res, nil
}

// ResolveDuplicateDraftTx checks draftID against active papers inside tx and
// applies the duplicate rules from spec.md §6.3. When wasDraft is true (e.g.
// immediately after post-scrape enrichment upgraded a previously unedited draft
// to status='ok'), an exact DOI or arXiv match still auto-merges its attachments
// into the existing paper as role='supplement' ("另一版本") and removes the draft.
func ResolveDuplicateDraftTx(ctx context.Context, tx *sql.Tx, nowMilli int64, draftID string, wasDraft bool) (DuplicateResolution, []string, error) {
	if draftID == "" {
		return DuplicateResolution{}, nil, fmt.Errorf("%w: empty draft id", ErrInvalidInput)
	}
	if tx == nil {
		return DuplicateResolution{}, nil, fmt.Errorf("%w: nil transaction", ErrInvalidInput)
	}
	if nowMilli <= 0 {
		nowMilli = time.Now().UnixMilli()
	}

	var res DuplicateResolution
	var notifyIDs []string

	draft, err := loadFullPaper(ctx, tx, `WHERE p.id = ?`, draftID)
	if err != nil {
		return DuplicateResolution{}, nil, err
	}
	cands, err := findDuplicatesTx(ctx, tx, DuplicateQuery{
		ExcludeID: draft.ID,
		DOI:       draft.DOI,
		ArXivID:   draft.ArXivID,
		Title:     draft.Title,
		Year:      draft.Year,
	})
	if err != nil {
		return DuplicateResolution{}, nil, err
	}
	if len(cands) == 0 {
		return DuplicateResolution{}, nil, nil
	}

	res.Candidates = cands

	var exactTargetID string
	for _, c := range cands {
		if c.Reason == DuplicateByDOI || c.Reason == DuplicateByArXiv {
			exactTargetID = c.PaperID
			break
		}
	}

	if exactTargetID != "" && (draft.Status == model.StatusDraft || wasDraft) && draft.DeletedAt == nil {
		edited, err := hasUserEditsTx(ctx, tx, draft.ID)
		if err != nil {
			return DuplicateResolution{}, nil, err
		}
		if !edited {
			movedAttIDs, movedChunks, err := moveAttachmentsAsSupplementTx(ctx, tx, exactTargetID, draft.ID)
			if err != nil {
				return DuplicateResolution{}, nil, err
			}
			if len(movedAttIDs) > 0 {
				if err := recordSupplementNotesTx(ctx, tx, exactTargetID, movedAttIDs, "另一版本"); err != nil {
					return DuplicateResolution{}, nil, err
				}
			}
			if movedChunks > 0 {
				var targetTitle string
				if err := tx.QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, exactTargetID).Scan(&targetTitle); err != nil {
					return DuplicateResolution{}, nil, fmt.Errorf("library: load kept paper title for content_hash refresh: %w", err)
				}
				if err := chunk.UpdatePaperTitleContentHashesTx(ctx, tx, exactTargetID, targetTitle); err != nil {
					return DuplicateResolution{}, nil, fmt.Errorf("library: update moved chunk content hashes: %w", err)
				}
			}
			// Collect any remaining non-attachment chunks on draft.ID (abstract/notes)
			// that hardDeletePapersTx will delete so callers can evict them from vindex.
			var deletedChunkIDs []int64
			drows, err := tx.QueryContext(ctx, `SELECT id FROM chunks WHERE paper_id = ?`, draft.ID)
			if err != nil {
				return DuplicateResolution{}, nil, fmt.Errorf("library: list draft chunks before delete: %w", err)
			}
			for drows.Next() {
				var cid int64
				if err := drows.Scan(&cid); err != nil {
					_ = drows.Close()
					return DuplicateResolution{}, nil, fmt.Errorf("library: scan draft chunk id: %w", err)
				}
				deletedChunkIDs = append(deletedChunkIDs, cid)
			}
			if err := drows.Err(); err != nil {
				_ = drows.Close()
				return DuplicateResolution{}, nil, fmt.Errorf("library: iterate draft chunk ids: %w", err)
			}
			if err := drows.Close(); err != nil {
				return DuplicateResolution{}, nil, fmt.Errorf("library: close draft chunk rows: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE feed_entries SET paper_id = ? WHERE paper_id = ?`, exactTargetID, draft.ID); err != nil {
				return DuplicateResolution{}, nil, fmt.Errorf("library: repoint feed entries to %s: %w", exactTargetID, err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, nowMilli, exactTargetID); err != nil {
				return DuplicateResolution{}, nil, fmt.Errorf("library: touch target paper updated_at: %w", err)
			}
			if err := hardDeletePapersTx(ctx, tx, []string{draft.ID}); err != nil {
				return DuplicateResolution{}, nil, err
			}
			res.AutoMerged = true
			res.KeptPaperID = exactTargetID
			res.RemovedDraftID = draft.ID
			res.DeletedChunkIDs = deletedChunkIDs
			res.MovedChunks = movedChunks
			notifyIDs = []string{exactTargetID, draft.ID}
			return res, notifyIDs, nil
		}
	}

	// Mark suspected duplicates on the paper and matching candidates.
	candIDs := make([]string, 0, len(cands))
	for _, c := range cands {
		candIDs = append(candIDs, c.PaperID)
	}
	if err := markSuspectedDuplicatesPairTx(ctx, tx, draft.ID, candIDs); err != nil {
		return DuplicateResolution{}, nil, err
	}
	res.MarkedDuplicate = true
	notifyIDs = append([]string{draft.ID}, candIDs...)
	return res, notifyIDs, nil
}

// MergePapers merges sourceID into keepID inside a single write transaction
// (spec.md §6.3): selected fields are taken from source, all attachments (with
// their annotations), notes, tags, and collection memberships are moved to keepID,
// keepID's citation_key is preserved, and sourceID is deleted.
func (s *Store) MergePapers(ctx context.Context, keepID, sourceID string, opts MergeOptions) (model.Paper, error) {
	var merged model.Paper
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		merged, txErr = MergePapersTx(ctx, tx, s.nowMilli(), keepID, sourceID, opts)
		return txErr
	})
	if err != nil {
		return model.Paper{}, err
	}

	s.notifyPapersChanged(keepID, sourceID)
	return merged, nil
}

// MergePapersTx merges sourceID into keepID inside an existing transaction.
func MergePapersTx(ctx context.Context, tx *sql.Tx, nowMilli int64, keepID, sourceID string, opts MergeOptions) (model.Paper, error) {
	if keepID == "" || sourceID == "" {
		return model.Paper{}, fmt.Errorf("%w: keepID and sourceID are required", ErrInvalidInput)
	}
	if keepID == sourceID {
		return model.Paper{}, fmt.Errorf("%w: cannot merge a paper with itself", ErrInvalidInput)
	}

	keep, err := loadFullPaper(ctx, tx, `WHERE p.id = ?`, keepID)
	prevTitle := keep.Title
	if err != nil {
		return model.Paper{}, fmt.Errorf("keep paper %s: %w", keepID, err)
	}
	src, err := loadFullPaper(ctx, tx, `WHERE p.id = ?`, sourceID)
	if err != nil {
		return model.Paper{}, fmt.Errorf("source paper %s: %w", sourceID, err)
	}

	conflicts, err := FindMergeConflictsTx(ctx, tx, keep.ID, src.ID)
	if err != nil {
		return model.Paper{}, err
	}
	resChoices := make(map[[2]string]ExtractionEditResolution, len(opts.ExtractionEditResolutions))
	for _, r := range opts.ExtractionEditResolutions {
		switch r.Choice {
		case ExtractionEditResolutionKeep, ExtractionEditResolutionSource:
		default:
			return model.Paper{}, fmt.Errorf("%w: invalid extraction edit resolution choice %q", ErrInvalidInput, r.Choice)
		}
		resChoices[[2]string{r.SchemaID, r.Path}] = r.Choice
	}
	var unresolved []MergeExtractionEditConflict
	for _, c := range conflicts {
		if _, ok := resChoices[[2]string{c.SchemaID, c.Path}]; !ok {
			unresolved = append(unresolved, c)
		}
	}
	if len(unresolved) > 0 {
		return model.Paper{}, &MergeConflictError{Conflicts: unresolved}
	}

	extra := cloneAnyMap(keep.Extra)
	fs := cloneStringMap(keep.FieldSources)

	takeField := make(map[string]bool, len(opts.TakeFromSource))
	for _, f := range opts.TakeFromSource {
		takeField[strings.ToLower(strings.TrimSpace(f))] = true
	}

	copyFieldSource := func(field string) {
		if v, ok := src.FieldSources[field]; ok && v != "" {
			fs[field] = v
		} else {
			delete(fs, field)
		}
	}

	if takeField["status"] {
		keep.Status = src.Status
	}
	if takeField["type"] {
		keep.Type = src.Type
		copyFieldSource("type")
	}
	if takeField["title"] {
		keep.Title = src.Title
		copyFieldSource("title")
	}
	if takeField["abstract"] {
		keep.Abstract = src.Abstract
		copyFieldSource("abstract")
	}
	if takeField["year"] {
		keep.Year = src.Year
		copyFieldSource("year")
	}
	if takeField["date"] {
		keep.Date = src.Date
		copyFieldSource("date")
	}
	if takeField["venue"] {
		keep.Venue = src.Venue
		copyFieldSource("venue")
	}
	if takeField["venue_short"] {
		keep.VenueShort = src.VenueShort
		copyFieldSource("venue_short")
	}
	if takeField["volume"] {
		keep.Volume = src.Volume
		copyFieldSource("volume")
	}
	if takeField["issue"] {
		keep.Issue = src.Issue
		copyFieldSource("issue")
	}
	if takeField["pages"] {
		keep.Pages = src.Pages
		copyFieldSource("pages")
	}
	if takeField["publisher"] {
		keep.Publisher = src.Publisher
		copyFieldSource("publisher")
	}
	if takeField["doi"] {
		keep.DOI = src.DOI
		copyFieldSource("doi")
	}
	if takeField["arxiv_id"] {
		keep.ArXivID = src.ArXivID
		if v, ok := src.Extra["arxiv_version"]; ok {
			extra["arxiv_version"] = v
		} else {
			delete(extra, "arxiv_version")
		}
		copyFieldSource("arxiv_id")
	}
	if takeField["pmid"] {
		keep.PMID = src.PMID
		copyFieldSource("pmid")
	}
	if takeField["url"] {
		keep.URL = src.URL
		copyFieldSource("url")
	}
	if takeField["language"] {
		keep.Language = src.Language
		copyFieldSource("language")
	}
	if takeField["rating"] {
		keep.Rating = src.Rating
	}
	if takeField["flagged"] {
		keep.Flagged = src.Flagged
	}
	if takeField["private"] {
		keep.Private = src.Private
	}
	if takeField["read_status"] {
		keep.ReadStatus = src.ReadStatus
	}
	if takeField["extra"] {
		for k, v := range src.Extra {
			if k == "suspected_duplicates" {
				continue
			}
			extra[k] = v
		}
	}
	mergeExtraStringMap := func(key string) {
		srcMap, ok := src.Extra[key].(map[string]any)
		if !ok || len(srcMap) == 0 {
			return
		}
		dstMap, _ := extra[key].(map[string]any)
		mergedMap := make(map[string]any, len(dstMap)+len(srcMap))
		for k, v := range srcMap {
			mergedMap[k] = v
		}
		for k, v := range dstMap {
			mergedMap[k] = v
		}
		extra[key] = mergedMap
	}
	// Preserve note-from-attachment provenance and supplement version tags across merges.
	mergeExtraStringMap("note_sources")
	mergeExtraStringMap("supplement_notes")
	// Preserve verified open-access PDF evidence from source when kept lacks its own.
	if _, hasKeepOA := model.VerifiedPaperOpenAccessEvidence(keep); !hasKeepOA && src.Extra != nil {
		srcOAURL, _ := src.Extra[model.ExtraKeyOpenAccessPDFURL].(string)
		if srcEv, ok := model.VerifiedExtraOpenAccessEvidence(srcOAURL, src.Extra, nil); ok {
			extra[model.ExtraKeyOpenAccessPDFURL] = srcEv.URL
			extra[model.ExtraKeyOpenAccessEvidence] = map[string]any{
				"url":       srcEv.URL,
				"source":    srcEv.Source,
				"criterion": srcEv.Criterion,
			}
		}
	}
	if takeField["creators"] {
		saved, err := replacePaperCreatorsTx(ctx, tx, keep.ID, src.Creators)
		if err != nil {
			return model.Paper{}, err
		}
		keep.Creators = saved
		copyFieldSource("creators")
	}

	// Move all attachments from source to keep. If keep already has a 'main'
	// attachment, demote source's 'main' attachment to 'supplement' first so
	// attachments_one_main is never violated. Annotations follow attachments.
	var keepHasMain int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM attachments WHERE paper_id = ? AND role = 'main'`, keep.ID,
	).Scan(&keepHasMain); err != nil {
		return model.Paper{}, fmt.Errorf("library: check main attachment on %s: %w", keep.ID, err)
	}
	if keepHasMain > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE attachments SET role = 'supplement' WHERE paper_id = ? AND role = 'main'`,
			src.ID,
		); err != nil {
			return model.Paper{}, fmt.Errorf("library: demote source main attachment: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE attachments SET paper_id = ? WHERE paper_id = ?`,
		keep.ID, src.ID,
	); err != nil {
		return model.Paper{}, fmt.Errorf("library: move attachments to %s: %w", keep.ID, err)
	}

	// Preserve chunks tied to moved attachments or moved notes before hardDeletePapersTx cascades.
	if _, err := tx.ExecContext(ctx,
		`UPDATE chunks SET paper_id = ? WHERE paper_id = ? AND (attachment_id IS NOT NULL OR kind = 'note')`,
		keep.ID, src.ID,
	); err != nil {
		return model.Paper{}, fmt.Errorf("library: move attachment and note chunks to %s: %w", keep.ID, err)
	}

	// Move notes.
	if _, err := tx.ExecContext(ctx,
		`UPDATE notes SET paper_id = ? WHERE paper_id = ?`,
		keep.ID, src.ID,
	); err != nil {
		return model.Paper{}, fmt.Errorf("library: move notes to %s: %w", keep.ID, err)
	}

	// Merge tags (preserve 'user' source when either has 'user', keep origin).
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO paper_tags (paper_id, tag_id, source, origin)
		SELECT ?, tag_id, source, origin FROM paper_tags WHERE paper_id = ?
		ON CONFLICT(paper_id, tag_id) DO UPDATE SET
			source = CASE WHEN excluded.source = 'user' THEN 'user' ELSE paper_tags.source END,
			origin = CASE WHEN excluded.source = 'user' THEN excluded.origin ELSE paper_tags.origin END
	`, keep.ID, src.ID); err != nil {
		return model.Paper{}, fmt.Errorf("library: merge tags to %s: %w", keep.ID, err)
	}

	// Merge collections (preserving provenance origin).
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO collection_papers (collection_id, paper_id, origin)
		SELECT collection_id, ?, origin FROM collection_papers WHERE paper_id = ?
	`, keep.ID, src.ID); err != nil {
		return model.Paper{}, fmt.Errorf("library: merge collections to %s: %w", keep.ID, err)
	}

	// Merge extraction edits: keep identical or resolved conflicts, copy non-conflicting rows.
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO extraction_edits (
			paper_id, schema_id, path, op, value, schema_version, locator, updated_at
		)
		SELECT ?, schema_id, path, op, value, schema_version, locator, updated_at
		FROM extraction_edits WHERE paper_id = ?
	`, keep.ID, src.ID); err != nil {
		return model.Paper{}, fmt.Errorf("library: merge extraction_edits to %s: %w", keep.ID, err)
	}
	for _, c := range conflicts {
		if resChoices[[2]string{c.SchemaID, c.Path}] == ExtractionEditResolutionSource {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO extraction_edits (
					paper_id, schema_id, path, op, value, schema_version, locator, updated_at
				)
				SELECT ?, schema_id, path, op, value, schema_version, locator, updated_at
				FROM extraction_edits
				WHERE paper_id = ? AND schema_id = ? AND path = ?
				ON CONFLICT(paper_id, schema_id, path) DO UPDATE SET
					op = excluded.op,
					value = excluded.value,
					schema_version = excluded.schema_version,
					locator = excluded.locator,
					updated_at = excluded.updated_at
			`, keep.ID, src.ID, c.SchemaID, c.Path); err != nil {
				return model.Paper{}, fmt.Errorf("library: apply source extraction_edit (%s, %s): %w", c.SchemaID, c.Path, err)
			}
		}
	}

	// Repoint refs matched to source over to keep.
	if _, err := tx.ExecContext(ctx,
		`UPDATE refs SET matched_paper_id = ? WHERE matched_paper_id = ?`,
		keep.ID, src.ID,
	); err != nil {
		return model.Paper{}, fmt.Errorf("library: repoint matched refs to %s: %w", keep.ID, err)
	}

	// Migrate outgoing refs from source onto keep before deleting source paper.
	var keepRefCount int
	var keepMaxOrd int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MAX(ordinal), -1) FROM refs WHERE paper_id = ?`, keep.ID,
	).Scan(&keepRefCount, &keepMaxOrd); err != nil {
		return model.Paper{}, fmt.Errorf("library: inspect keep refs %s: %w", keep.ID, err)
	}
	ordinalOffset := 0
	if keepRefCount > 0 {
		ordinalOffset = keepMaxOrd + 1
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE refs SET paper_id = ?, ordinal = ordinal + ? WHERE paper_id = ?`,
		keep.ID, ordinalOffset, src.ID,
	); err != nil {
		return model.Paper{}, fmt.Errorf("library: migrate outgoing refs to %s: %w", keep.ID, err)
	}

	// Preserve subscription feed entry linkage before deleting source paper.
	if _, err := tx.ExecContext(ctx,
		`UPDATE feed_entries SET paper_id = ? WHERE paper_id = ?`,
		keep.ID, src.ID,
	); err != nil {
		return model.Paper{}, fmt.Errorf("library: repoint feed entries to %s: %w", keep.ID, err)
	}

	// Delete source paper and its FTS / chunk_fts entries.
	if err := hardDeletePapersTx(ctx, tx, []string{src.ID}); err != nil {
		return model.Paper{}, err
	}

	// Apply explicit field overrides after deleting source so any citation_key
	// previously held by source does not falsely collide.
	if opts.Overrides != nil {
		if _, err := applyPaperUpdateTx(ctx, tx, &keep, extra, fs, *opts.Overrides); err != nil {
			return model.Paper{}, err
		}
	}

	// Clean duplicate marker referencing source (or keep itself).
	removeSuspectedDuplicateFromMap(extra, src.ID)
	removeSuspectedDuplicateFromMap(extra, keep.ID)

	// CitationKey stays with keepID per spec.md §6.3; generate one only if
	// status is ok and citation_key is still empty.
	if keep.Status == model.StatusOK && keep.CitationKey == "" {
		key, err := generateUniqueCitationKeyTx(ctx, tx, &keep)
		if err != nil {
			return model.Paper{}, err
		}
		keep.CitationKey = key
	}

	keep.UpdatedAt = nowMilli
	keep.Extra = extra
	keep.FieldSources = fs

	if err := updatePaperRowTx(ctx, tx, &keep); err != nil {
		return model.Paper{}, err
	}
	if keep.DeletedAt == nil {
		if err := syncPaperFTSTx(ctx, tx, keep.ID); err != nil {
			return model.Paper{}, err
		}
	}
	if keep.Title != prevTitle {
		if err := chunk.UpdatePaperTitleContentHashesTx(ctx, tx, keep.ID, keep.Title); err != nil {
			return model.Paper{}, err
		}
	}
	return loadFullPaper(ctx, tx, `WHERE p.id = ?`, keepID)
}

func moveAttachmentsAsSupplementTx(ctx context.Context, tx *sql.Tx, targetPaperID, sourcePaperID string) ([]string, int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, sourcePaperID)
	if err != nil {
		return nil, 0, fmt.Errorf("library: list draft attachments: %w", err)
	}
	var attIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, 0, fmt.Errorf("library: scan draft attachment id: %w", err)
		}
		attIDs = append(attIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, fmt.Errorf("library: iterate draft attachment ids: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, fmt.Errorf("library: close draft attachment rows: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE attachments SET paper_id = ?, role = 'supplement' WHERE paper_id = ?`,
		targetPaperID, sourcePaperID,
	); err != nil {
		return nil, 0, fmt.Errorf("library: move draft attachments to %s: %w", targetPaperID, err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE chunks SET paper_id = ? WHERE paper_id = ? AND attachment_id IS NOT NULL`,
		targetPaperID, sourcePaperID,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("library: move draft attachment chunks to %s: %w", targetPaperID, err)
	}
	movedChunks, _ := res.RowsAffected()
	return attIDs, int(movedChunks), nil
}

func recordSupplementNotesTx(ctx context.Context, tx *sql.Tx, paperID string, attIDs []string, note string) error {
	var extraRaw string
	if err := tx.QueryRowContext(ctx, `SELECT extra FROM papers WHERE id = ?`, paperID).Scan(&extraRaw); err != nil {
		return fmt.Errorf("library: load paper extra: %w", err)
	}
	extra := map[string]any{}
	if extraRaw != "" && extraRaw != "{}" {
		if err := json.Unmarshal([]byte(extraRaw), &extra); err != nil {
			return fmt.Errorf("library: decode paper extra: %w", err)
		}
	}
	notesMap := map[string]any{}
	if existing, ok := extra["supplement_notes"].(map[string]any); ok {
		notesMap = existing
	}
	for _, id := range attIDs {
		notesMap[id] = note
	}
	extra["supplement_notes"] = notesMap
	encoded, err := marshalJSONMap(extra)
	if err != nil {
		return fmt.Errorf("library: encode paper extra: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE papers SET extra = ? WHERE id = ?`, encoded, paperID); err != nil {
		return fmt.Errorf("library: update paper extra: %w", err)
	}
	return nil
}

func markSuspectedDuplicatesPairTx(ctx context.Context, tx *sql.Tx, paperID string, candIDs []string) error {
	if err := addSuspectedDuplicatesTx(ctx, tx, paperID, candIDs); err != nil {
		return err
	}
	for _, cid := range candIDs {
		if err := addSuspectedDuplicatesTx(ctx, tx, cid, []string{paperID}); err != nil {
			return err
		}
	}
	return nil
}

func addSuspectedDuplicatesTx(ctx context.Context, tx *sql.Tx, paperID string, addIDs []string) error {
	if len(addIDs) == 0 {
		return nil
	}
	var extraRaw string
	err := tx.QueryRowContext(ctx, `SELECT extra FROM papers WHERE id = ?`, paperID).Scan(&extraRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("library: load extra for duplicate mark: %w", err)
	}
	extra := map[string]any{}
	if extraRaw != "" && extraRaw != "{}" {
		if err := json.Unmarshal([]byte(extraRaw), &extra); err != nil {
			return fmt.Errorf("library: decode extra for duplicate mark: %w", err)
		}
	}

	existing := extractStringSlice(extra["suspected_duplicates"])
	seen := make(map[string]bool, len(existing)+len(addIDs))
	for _, id := range existing {
		seen[id] = true
	}
	for _, id := range addIDs {
		if id != "" && id != paperID && !seen[id] {
			seen[id] = true
			existing = append(existing, id)
		}
	}
	extra["suspected_duplicates"] = existing

	encoded, err := marshalJSONMap(extra)
	if err != nil {
		return fmt.Errorf("library: encode extra duplicate mark: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE papers SET extra = ? WHERE id = ?`, encoded, paperID); err != nil {
		return fmt.Errorf("library: update extra duplicate mark: %w", err)
	}
	return nil
}

func removeSuspectedDuplicateFromMap(extra map[string]any, targetID string) bool {
	cur := extractStringSlice(extra["suspected_duplicates"])
	if len(cur) == 0 {
		return false
	}
	filtered := slices.DeleteFunc(cur, func(id string) bool { return id == targetID })
	if len(filtered) == 0 {
		delete(extra, "suspected_duplicates")
	} else {
		extra["suspected_duplicates"] = filtered
	}
	return true
}

func removeSuspectedDuplicateEverywhereTx(ctx context.Context, tx *sql.Tx, deletedIDs []string) error {
	if len(deletedIDs) == 0 {
		return nil
	}
	delSet := make(map[string]bool, len(deletedIDs))
	for _, id := range deletedIDs {
		delSet[id] = true
	}

	rows, err := tx.QueryContext(ctx, `SELECT id, extra FROM papers WHERE extra LIKE '%suspected_duplicates%'`)
	if err != nil {
		return fmt.Errorf("library: scan suspected_duplicates: %w", err)
	}
	type rowUpdate struct {
		id    string
		extra string
	}
	var updates []rowUpdate
	for rows.Next() {
		var id, extraRaw string
		if err := rows.Scan(&id, &extraRaw); err != nil {
			_ = rows.Close()
			return fmt.Errorf("library: scan suspected_duplicates row: %w", err)
		}
		if delSet[id] {
			continue
		}
		extra := map[string]any{}
		if err := json.Unmarshal([]byte(extraRaw), &extra); err != nil {
			continue
		}
		cur := extractStringSlice(extra["suspected_duplicates"])
		if len(cur) == 0 {
			continue
		}
		changed := false
		kept := make([]string, 0, len(cur))
		for _, cid := range cur {
			if delSet[cid] {
				changed = true
			} else {
				kept = append(kept, cid)
			}
		}
		if !changed {
			continue
		}
		if len(kept) == 0 {
			delete(extra, "suspected_duplicates")
		} else {
			extra["suspected_duplicates"] = kept
		}
		encoded, err := marshalJSONMap(extra)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("library: encode cleaned extra: %w", err)
		}
		updates = append(updates, rowUpdate{id: id, extra: encoded})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("library: iterate suspected_duplicates: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("library: close suspected_duplicates rows: %w", err)
	}

	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET extra = ? WHERE id = ?`, u.extra, u.id); err != nil {
			return fmt.Errorf("library: update cleaned suspected_duplicates on %s: %w", u.id, err)
		}
	}
	return nil
}

func extractStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return append([]string(nil), s...)
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

func hardDeletePapersTx(ctx context.Context, tx *sql.Tx, paperIDs []string) error {
	if len(paperIDs) == 0 {
		return nil
	}
	ph, args := InPlaceholders(paperIDs)

	// Delete chunk_fts entries before CASCADE removes chunks.
	chunkRows, err := tx.QueryContext(ctx, `SELECT id FROM chunks WHERE paper_id IN (`+ph+`)`, args...)
	if err != nil {
		return fmt.Errorf("library: list chunks for deleted papers: %w", err)
	}
	var chunkIDs []int64
	for chunkRows.Next() {
		var cid int64
		if err := chunkRows.Scan(&cid); err != nil {
			_ = chunkRows.Close()
			return fmt.Errorf("library: scan chunk id: %w", err)
		}
		chunkIDs = append(chunkIDs, cid)
	}
	if err := chunkRows.Err(); err != nil {
		_ = chunkRows.Close()
		return fmt.Errorf("library: iterate chunk ids: %w", err)
	}
	if err := chunkRows.Close(); err != nil {
		return fmt.Errorf("library: close chunk rows: %w", err)
	}
	for _, cid := range chunkIDs {
		if err := ftsindex.DeleteChunk(ctx, tx, cid); err != nil {
			return err
		}
	}

	// Delete paper_fts entries.
	seqRows, err := tx.QueryContext(ctx, `SELECT seq FROM papers WHERE id IN (`+ph+`)`, args...)
	if err != nil {
		return fmt.Errorf("library: list seqs for deleted papers: %w", err)
	}
	var seqs []int64
	for seqRows.Next() {
		var seq int64
		if err := seqRows.Scan(&seq); err != nil {
			_ = seqRows.Close()
			return fmt.Errorf("library: scan paper seq: %w", err)
		}
		seqs = append(seqs, seq)
	}
	if err := seqRows.Err(); err != nil {
		_ = seqRows.Close()
		return fmt.Errorf("library: iterate paper seqs: %w", err)
	}
	if err := seqRows.Close(); err != nil {
		return fmt.Errorf("library: close paper seq rows: %w", err)
	}
	for _, seq := range seqs {
		if err := ftsindex.DeletePaper(ctx, tx, seq); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id IN (`+ph+`)`, args...); err != nil {
		return fmt.Errorf("library: hard delete papers: %w", err)
	}

	if err := cleanupOrphanCreatorsTx(ctx, tx); err != nil {
		return err
	}
	return removeSuspectedDuplicateEverywhereTx(ctx, tx, paperIDs)
}

// FindMergeConflictsTx inspects keepID and sourceID for colliding
// extraction_edits rows with differing values.
func FindMergeConflictsTx(ctx context.Context, tx *sql.Tx, keepID, sourceID string) ([]MergeExtractionEditConflict, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT
			k.schema_id, k.path,
			k.op, k.value, k.schema_version, k.locator, k.updated_at,
			s.op, s.value, s.schema_version, s.locator, s.updated_at
		FROM extraction_edits k
		JOIN extraction_edits s
		  ON s.schema_id = k.schema_id AND s.path = k.path
		WHERE k.paper_id = ? AND s.paper_id = ?
		ORDER BY k.schema_id, k.path
	`, keepID, sourceID)
	if err != nil {
		return nil, fmt.Errorf("library: inspect extraction edit conflicts: %w", err)
	}
	defer rows.Close()

	var out []MergeExtractionEditConflict
	for rows.Next() {
		var c MergeExtractionEditConflict
		var kVal, kLoc, sVal, sLoc sql.NullString
		if err := rows.Scan(
			&c.SchemaID, &c.Path,
			&c.Keep.Op, &kVal, &c.Keep.SchemaVersion, &kLoc, &c.Keep.UpdatedAt,
			&c.Source.Op, &sVal, &c.Source.SchemaVersion, &sLoc, &c.Source.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("library: scan extraction edit conflict: %w", err)
		}
		if kVal.Valid {
			v := kVal.String
			c.Keep.Value = &v
		}
		if kLoc.Valid {
			v := kLoc.String
			c.Keep.Locator = &v
		}
		if sVal.Valid {
			v := sVal.String
			c.Source.Value = &v
		}
		if sLoc.Valid {
			v := sLoc.String
			c.Source.Locator = &v
		}
		sameVal := (kVal.Valid == sVal.Valid) && (!kVal.Valid || kVal.String == sVal.String)
		sameLoc := (kLoc.Valid == sLoc.Valid) && (!kLoc.Valid || kLoc.String == sLoc.String)
		if c.Keep.Op == c.Source.Op && sameVal && sameLoc && c.Keep.SchemaVersion == c.Source.SchemaVersion {
			continue
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate extraction edit conflicts: %w", err)
	}
	return out, nil
}
