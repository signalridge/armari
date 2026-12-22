package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

const (
	userSource           = "user"
	metaKeyPapersNextSeq = "papers.next_seq"
)

var validPaperStatuses = map[string]bool{
	model.StatusDraft:       true,
	model.StatusNeedsReview: true,
	model.StatusOK:          true,
}

var validPaperTypes = map[string]bool{
	"article":    true,
	"conference": true,
	"preprint":   true,
	"book":       true,
	"chapter":    true,
	"thesis":     true,
	"report":     true,
	"other":      true,
}

var validReadStatuses = map[string]bool{
	model.ReadUnread:  true,
	model.ReadReading: true,
	model.ReadRead:    true,
}

var validCreatorRoles = map[string]bool{
	"author":     true,
	"editor":     true,
	"translator": true,
}

// PaperUpdate describes a user edit to a paper. Only non-nil fields are modified.
// Edited metadata fields have field_sources[field] set to "user" (locked).
type PaperUpdate struct {
	Status      *string
	Type        *string
	Title       *string
	Abstract    *string
	Year        OptionalInt
	Date        *string
	Venue       *string
	VenueShort  *string
	Volume      *string
	Issue       *string
	Pages       *string
	Publisher   *string
	DOI         *string
	ArXivID     *string
	PMID        *string
	URL         *string
	Language    *string
	CitationKey *string
	Rating      *int
	Flagged     *bool
	Private     *bool
	ReadStatus  *string
	Extra       map[string]any
	Creators    *[]model.Creator
}

// OptionalInt represents an integer field that may be omitted, set, or cleared.
type OptionalInt struct {
	Set   bool
	Value *int
}

// IntOpt returns an OptionalInt that sets the field to v.
func IntOpt(v int) OptionalInt {
	return OptionalInt{Set: true, Value: &v}
}

// ClearIntOpt returns an OptionalInt that clears the field to NULL.
func ClearIntOpt() OptionalInt {
	return OptionalInt{Set: true, Value: nil}
}

// EnrichmentPatch describes metadata returned by an external enrichment source.
// Locked fields (field_sources[field] == "user") are never overwritten.
type EnrichmentPatch struct {
	Status              *string
	Type                *string
	Title               *string
	Abstract            *string
	Year                *int
	Date                *string
	Venue               *string
	VenueShort          *string
	Volume              *string
	Issue               *string
	Pages               *string
	Publisher           *string
	DOI                 *string
	ArXivID             *string
	PMID                *string
	URL                 *string
	Language            *string
	Extra               map[string]any
	FieldSources        map[string]string
	Creators            *[]model.Creator
	AutoTags            []string
	ResetExternalFields bool
}

// CreatePaper inserts a new paper with its creators, tags, and collections,
// assigns a UUIDv7 ID and sequential seq, updates paper_fts, and generates a
// citation key if Status is "ok" and CitationKey is empty.
func (s *Store) CreatePaper(ctx context.Context, p *model.Paper) error {
	if p == nil {
		return fmt.Errorf("%w: paper is nil", ErrInvalidInput)
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		return s.CreatePaperTx(ctx, tx, p)
	})
	if err != nil {
		return err
	}
	s.notifyPapersChanged(p.ID)
	return nil
}

// CreatePaperTx inserts a new paper with default "user" origin within an existing write transaction tx.
// Callers are responsible for calling any post-commit Notifier after tx commits.
func (s *Store) CreatePaperTx(ctx context.Context, tx *sql.Tx, p *model.Paper) error {
	return s.CreatePaperWithOriginTx(ctx, tx, p, "user")
}

// CreatePaperWithOriginTx inserts a new paper recording its provenance origin within an existing write transaction tx.
// Callers are responsible for calling any post-commit Notifier after tx commits.
func (s *Store) CreatePaperWithOriginTx(ctx context.Context, tx *sql.Tx, p *model.Paper, origin string) error {
	if tx == nil {
		return fmt.Errorf("%w: transaction is required", ErrInvalidInput)
	}
	if p == nil {
		return fmt.Errorf("%w: paper is nil", ErrInvalidInput)
	}
	origin = strings.TrimSpace(origin)
	if origin == "" {
		origin = "user"
	}

	paper := *p
	if paper.ID == "" {
		id, err := newID()
		if err != nil {
			return err
		}
		paper.ID = id
	}
	if paper.Status == "" {
		paper.Status = model.StatusDraft
	}
	if !validPaperStatuses[paper.Status] {
		return fmt.Errorf("%w: invalid status %q", ErrInvalidInput, paper.Status)
	}
	if paper.Type == "" {
		paper.Type = "article"
	}
	if !validPaperTypes[paper.Type] {
		return fmt.Errorf("%w: invalid type %q", ErrInvalidInput, paper.Type)
	}
	if paper.ReadStatus == "" {
		paper.ReadStatus = model.ReadUnread
	}
	if !validReadStatuses[paper.ReadStatus] {
		return fmt.Errorf("%w: invalid read_status %q", ErrInvalidInput, paper.ReadStatus)
	}
	if paper.Rating < 0 || paper.Rating > 5 {
		return fmt.Errorf("%w: rating %d out of range [0,5]", ErrInvalidInput, paper.Rating)
	}

	extra := cloneAnyMap(paper.Extra)
	fieldSources := cloneStringMap(paper.FieldSources)

	if paper.DOI != "" {
		paper.DOI = normalizeDOIValue(paper.DOI)
	}
	if paper.ArXivID != "" {
		id, ver := normalizeArXivValue(paper.ArXivID)
		paper.ArXivID = id
		if ver != "" {
			extra["arxiv_version"] = ver
		}
	}

	now := s.nowMilli()
	if paper.AddedAt == 0 {
		paper.AddedAt = now
	}
	if paper.UpdatedAt == 0 {
		paper.UpdatedAt = paper.AddedAt
	}

	seq, err := allocatePaperSeqTx(ctx, tx)
	if err != nil {
		return err
	}
	paper.Seq = seq

	autoCiteKey := paper.CitationKey == "" && paper.Status == model.StatusOK
	if paper.CitationKey != "" {
		exists, err := citationKeyExistsTx(ctx, tx, paper.CitationKey, paper.ID)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("%w: %q", ErrDuplicateCitationKey, paper.CitationKey)
		}
	} else if autoCiteKey {
		key, err := generateUniqueCitationKeyTx(ctx, tx, &paper)
		if err != nil {
			return err
		}
		paper.CitationKey = key
	}

	extraJSON, err := marshalJSONMap(extra)
	if err != nil {
		return fmt.Errorf("library: encode extra: %w", err)
	}
	fsJSON, err := marshalStringMap(fieldSources)
	if err != nil {
		return fmt.Errorf("library: encode field_sources: %w", err)
	}

	insertPaperRow := func() error {
		_, err := tx.ExecContext(ctx, `
		INSERT INTO papers (
			id, seq, status, type, title, abstract, year, date,
			venue, venue_short, volume, issue, pages, publisher,
			doi, arxiv_id, pmid, url, language, citation_key,
			rating, flagged, private, read_status,
			extra, field_sources, origin, added_at, updated_at, deleted_at
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?, ?
		)`,
			paper.ID, paper.Seq, paper.Status, paper.Type, paper.Title, paper.Abstract,
			nullIntPtr(paper.Year), nullString(paper.Date),
			paper.Venue, paper.VenueShort, nullString(paper.Volume), nullString(paper.Issue),
			nullString(paper.Pages), nullString(paper.Publisher),
			nullString(paper.DOI), nullString(paper.ArXivID), nullString(paper.PMID),
			nullString(paper.URL), nullString(paper.Language), nullString(paper.CitationKey),
			paper.Rating, boolToInt(paper.Flagged), boolToInt(paper.Private), paper.ReadStatus,
			extraJSON, fsJSON, origin, paper.AddedAt, paper.UpdatedAt, nullInt64Ptr(paper.DeletedAt),
		)
		return err
	}
	if err := insertPaperRow(); err != nil {
		if isCitationKeyUniqueConstraintErr(err) {
			if batch := bulkImportBatchFromContext(ctx); batch != nil && paper.CitationKey != "" {
				batch.citeKeys[paper.CitationKey] = struct{}{}
			}
			if !autoCiteKey {
				return fmt.Errorf("%w: %q", ErrDuplicateCitationKey, paper.CitationKey)
			}
			key, genErr := generateUniqueCitationKeyFromDBTx(ctx, tx, &paper)
			if genErr != nil {
				return genErr
			}
			paper.CitationKey = key
			if retryErr := insertPaperRow(); retryErr != nil {
				return fmt.Errorf("library: insert paper: %w", retryErr)
			}
		} else {
			return fmt.Errorf("library: insert paper: %w", err)
		}
	}
	if batch := bulkImportBatchFromContext(ctx); batch != nil && paper.CitationKey != "" && paper.DeletedAt == nil {
		batch.citeKeys[paper.CitationKey] = struct{}{}
	}

	if len(paper.Creators) > 0 {
		savedCreators, err := replacePaperCreatorsTx(ctx, tx, paper.ID, paper.Creators)
		if err != nil {
			return err
		}
		paper.Creators = savedCreators
	}

	if len(paper.Tags) > 0 {
		savedTags, err := attachPaperTagsTx(ctx, tx, paper.ID, paper.Tags)
		if err != nil {
			return err
		}
		paper.Tags = savedTags
	}

	for _, colID := range paper.Collections {
		if colID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO collection_papers (collection_id, paper_id) VALUES (?, ?)`,
			colID, paper.ID,
		); err != nil {
			return fmt.Errorf("library: add paper to collection %s: %w", colID, err)
		}
	}

	if paper.DeletedAt == nil {
		if err := syncPaperFTSTx(ctx, tx, paper.ID); err != nil {
			return err
		}
	}

	paper.Extra = extra
	paper.FieldSources = fieldSources
	*p = paper
	return nil
}

// allocatePaperSeqTx allocates a strictly monotonic papers.seq backed by the
// meta['papers.next_seq'] counter so hard-deleted paper sequence numbers are
// never reused.
func allocatePaperSeqTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var maxPlusOne int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM papers`).Scan(&maxPlusOne); err != nil {
		return 0, fmt.Errorf("library: allocate seq: %w", err)
	}
	var nextSeq int64
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyPapersNextSeq).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("library: read %s: %w", metaKeyPapersNextSeq, err)
	}
	if err == nil {
		if parsed, perr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); perr == nil && parsed > 0 {
			nextSeq = parsed
		}
	}
	if maxPlusOne > nextSeq {
		nextSeq = maxPlusOne
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, metaKeyPapersNextSeq, strconv.FormatInt(nextSeq+1, 10)); err != nil {
		return 0, fmt.Errorf("library: update %s: %w", metaKeyPapersNextSeq, err)
	}
	return nextSeq, nil
}

// GetPaper fetches a full paper by ID, including creators, tags, collections, and attachments.
func (s *Store) GetPaper(ctx context.Context, id string) (model.Paper, error) {
	if id == "" {
		return model.Paper{}, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	return loadFullPaper(ctx, s.db.Reader(), `WHERE p.id = ?`, id)
}

// GetPaperTx fetches a full paper by ID within tx.
func (s *Store) GetPaperTx(ctx context.Context, tx *sql.Tx, id string) (model.Paper, error) {
	if tx == nil {
		return model.Paper{}, fmt.Errorf("%w: transaction is required", ErrInvalidInput)
	}
	if id == "" {
		return model.Paper{}, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	return loadFullPaper(ctx, tx, `WHERE p.id = ?`, id)
}

// UpdatePaper applies user edits to an existing paper and marks edited metadata
// fields as "user" in field_sources. If status transitions to "ok" and
// citation_key is empty, a unique citation key is generated.
func (s *Store) UpdatePaper(ctx context.Context, id string, patch PaperUpdate) (model.Paper, error) {
	if id == "" {
		return model.Paper{}, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		_, err := s.UpdatePaperTx(ctx, tx, id, patch)
		return err
	})
	if err != nil {
		return model.Paper{}, err
	}

	s.notifyPapersChanged(id)
	return s.GetPaper(ctx, id)
}

// UpdatePaperTx applies user edits to an existing paper inside tx.
func (s *Store) UpdatePaperTx(ctx context.Context, tx *sql.Tx, id string, patch PaperUpdate) (model.Paper, error) {
	if tx == nil {
		return model.Paper{}, fmt.Errorf("%w: transaction is required", ErrInvalidInput)
	}
	if id == "" {
		return model.Paper{}, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	cur, err := loadFullPaper(ctx, tx, `WHERE p.id = ?`, id)
	if err != nil {
		return model.Paper{}, err
	}

	extra := cloneAnyMap(cur.Extra)
	fs := cloneStringMap(cur.FieldSources)
	ftsDirty, err := applyPaperUpdateTx(ctx, tx, &cur, extra, fs, patch)
	if err != nil {
		return model.Paper{}, err
	}

	if patch.CitationKey == nil && cur.Status == model.StatusOK && cur.CitationKey == "" {
		key, err := generateUniqueCitationKeyTx(ctx, tx, &cur)
		if err != nil {
			return model.Paper{}, err
		}
		cur.CitationKey = key
	}

	cur.UpdatedAt = s.nowMilli()
	cur.Extra = extra
	cur.FieldSources = fs

	if err := updatePaperRowTx(ctx, tx, &cur); err != nil {
		return model.Paper{}, err
	}
	if ftsDirty && cur.DeletedAt == nil {
		if err := syncPaperFTSTx(ctx, tx, cur.ID); err != nil {
			return model.Paper{}, err
		}
	}
	return loadFullPaper(ctx, tx, `WHERE p.id = ?`, id)
}

func applyPaperUpdateTx(ctx context.Context, tx *sql.Tx, cur *model.Paper, extra map[string]any, fs map[string]string, patch PaperUpdate) (ftsDirty bool, err error) {
	if patch.Status != nil {
		if !validPaperStatuses[*patch.Status] {
			return false, fmt.Errorf("%w: invalid status %q", ErrInvalidInput, *patch.Status)
		}
		cur.Status = *patch.Status
	}
	if patch.Type != nil {
		if !validPaperTypes[*patch.Type] {
			return false, fmt.Errorf("%w: invalid type %q", ErrInvalidInput, *patch.Type)
		}
		cur.Type = *patch.Type
		fs["type"] = userSource
	}
	if patch.Title != nil {
		cur.Title = *patch.Title
		fs["title"] = userSource
		ftsDirty = true
	}
	if patch.Abstract != nil {
		cur.Abstract = *patch.Abstract
		fs["abstract"] = userSource
		ftsDirty = true
	}
	if patch.Year.Set {
		cur.Year = patch.Year.Value
		fs["year"] = userSource
	}
	if patch.Date != nil {
		cur.Date = *patch.Date
		fs["date"] = userSource
	}
	if patch.Venue != nil {
		cur.Venue = *patch.Venue
		fs["venue"] = userSource
		ftsDirty = true
	}
	if patch.VenueShort != nil {
		cur.VenueShort = *patch.VenueShort
		fs["venue_short"] = userSource
		ftsDirty = true
	}
	if patch.Volume != nil {
		cur.Volume = *patch.Volume
		fs["volume"] = userSource
	}
	if patch.Issue != nil {
		cur.Issue = *patch.Issue
		fs["issue"] = userSource
	}
	if patch.Pages != nil {
		cur.Pages = *patch.Pages
		fs["pages"] = userSource
	}
	if patch.Publisher != nil {
		cur.Publisher = *patch.Publisher
		fs["publisher"] = userSource
	}
	if patch.DOI != nil {
		cur.DOI = normalizeDOIValue(*patch.DOI)
		fs["doi"] = userSource
	}
	if patch.ArXivID != nil {
		aid, ver := normalizeArXivValue(*patch.ArXivID)
		cur.ArXivID = aid
		if ver != "" {
			extra["arxiv_version"] = ver
		} else if aid == "" {
			delete(extra, "arxiv_version")
		}
		fs["arxiv_id"] = userSource
	}
	if patch.PMID != nil {
		cur.PMID = *patch.PMID
		fs["pmid"] = userSource
	}
	if patch.URL != nil {
		cur.URL = *patch.URL
		fs["url"] = userSource
	}
	if patch.Language != nil {
		cur.Language = *patch.Language
		fs["language"] = userSource
	}
	if patch.Rating != nil {
		if *patch.Rating < 0 || *patch.Rating > 5 {
			return false, fmt.Errorf("%w: rating %d out of range [0,5]", ErrInvalidInput, *patch.Rating)
		}
		cur.Rating = *patch.Rating
	}
	if patch.Flagged != nil {
		cur.Flagged = *patch.Flagged
	}
	if patch.Private != nil {
		cur.Private = *patch.Private
	}
	if patch.ReadStatus != nil {
		if !validReadStatuses[*patch.ReadStatus] {
			return false, fmt.Errorf("%w: invalid read_status %q", ErrInvalidInput, *patch.ReadStatus)
		}
		cur.ReadStatus = *patch.ReadStatus
	}
	if patch.Extra != nil {
		for k, v := range patch.Extra {
			if v == nil {
				delete(extra, k)
			} else {
				extra[k] = v
			}
		}
	}
	if patch.Creators != nil {
		savedCreators, err := replacePaperCreatorsTx(ctx, tx, cur.ID, *patch.Creators)
		if err != nil {
			return false, err
		}
		cur.Creators = savedCreators
		fs["creators"] = userSource
		ftsDirty = true
	}
	if patch.CitationKey != nil {
		key := strings.TrimSpace(*patch.CitationKey)
		if key != "" {
			exists, err := citationKeyExistsTx(ctx, tx, key, cur.ID)
			if err != nil {
				return false, err
			}
			if exists {
				return false, fmt.Errorf("%w: %q", ErrDuplicateCitationKey, key)
			}
		}
		cur.CitationKey = key
		fs["citation_key"] = userSource
	}
	return ftsDirty, nil
}

// ConfirmPaper sets a paper's status to "ok" and generates a unique citation key
// if it does not yet have one (spec.md §6.4).
func (s *Store) ConfirmPaper(ctx context.Context, id string) (model.Paper, error) {
	statusOK := model.StatusOK
	return s.UpdatePaper(ctx, id, PaperUpdate{Status: &statusOK})
}

// RegenerateCitationKey regenerates a paper's citation key using template
// (or cite.DefaultKeyTemplate when empty) and ensures uniqueness across active papers.
func (s *Store) RegenerateCitationKey(ctx context.Context, id, template string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	var newKey string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		cur, err := loadFullPaper(ctx, tx, `WHERE p.id = ?`, id)
		if err != nil {
			return err
		}
		newKey, err = generateUniqueCitationKeyWithTemplateTx(ctx, tx, &cur, template)
		if err != nil {
			return err
		}
		now := s.nowMilli()
		if _, err := tx.ExecContext(ctx,
			`UPDATE papers SET citation_key = ?, updated_at = ? WHERE id = ?`,
			newKey, now, cur.ID,
		); err != nil {
			return fmt.Errorf("library: update citation_key: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	s.notifyPapersChanged(id)
	return newKey, nil
}

func hasUserEditsTx(ctx context.Context, q rowQueryer, id string) (bool, error) {
	var fsRaw string
	var rating, flagged, private int
	var readStatus string
	err := q.QueryRowContext(ctx,
		`SELECT field_sources, rating, flagged, private, read_status FROM papers WHERE id = ?`, id,
	).Scan(&fsRaw, &rating, &flagged, &private, &readStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("library: inspect user edits for %s: %w", id, err)
	}
	if rating != 0 || flagged != 0 || private != 0 || readStatus != model.ReadUnread {
		return true, nil
	}
	var fs map[string]string
	if err := json.Unmarshal([]byte(fsRaw), &fs); err == nil {
		for _, src := range fs {
			if src == userSource {
				return true, nil
			}
		}
	}

	var count int
	if err := q.QueryRowContext(ctx, `
		SELECT
			EXISTS(SELECT 1 FROM notes WHERE paper_id = ?) +
			EXISTS(SELECT 1 FROM paper_tags WHERE paper_id = ? AND source = 'user') +
			EXISTS(SELECT 1 FROM collection_papers WHERE paper_id = ?) +
			EXISTS(SELECT 1 FROM annotations a JOIN attachments att ON att.id = a.attachment_id WHERE att.paper_id = ?)
	`, id, id, id, id).Scan(&count); err != nil {
		return false, fmt.Errorf("library: check related user edits for %s: %w", id, err)
	}
	return count > 0, nil
}
