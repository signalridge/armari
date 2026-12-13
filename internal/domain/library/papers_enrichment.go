package library

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/model"
)

// ApplyEnrichment updates unlocked metadata fields of a paper from an enrichment
// source (spec.md §6.2). Any field whose field_sources entry is "user" is skipped.
// When patch.FieldSources carries per-field provenance, each updated field records
// its specific source instead of collapsing to a single source string (B-03).
// If status transitions to "ok" and citation_key is empty, a unique citation key is generated.
func (s *Store) ApplyEnrichment(ctx context.Context, id string, source string, patch EnrichmentPatch) (model.Paper, error) {
	if id == "" {
		return model.Paper{}, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	source = strings.TrimSpace(source)
	if source == "" {
		return model.Paper{}, fmt.Errorf("%w: enrichment source is required", ErrInvalidInput)
	}
	if source == userSource {
		return model.Paper{}, fmt.Errorf("%w: enrichment source cannot be %q", ErrInvalidInput, userSource)
	}

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		_, err := s.ApplyEnrichmentTx(ctx, tx, id, source, patch)
		return err
	})
	if err != nil {
		return model.Paper{}, err
	}

	s.notifyPapersChanged(id)
	return s.GetPaper(ctx, id)
}

// ApplyEnrichmentTx updates unlocked metadata fields inside tx, recording
// per-field source provenance when provided in patch.FieldSources (B-03).
func (s *Store) ApplyEnrichmentTx(ctx context.Context, tx *sql.Tx, id string, source string, patch EnrichmentPatch) (model.Paper, error) {
	if tx == nil {
		return model.Paper{}, fmt.Errorf("%w: transaction is required", ErrInvalidInput)
	}
	if id == "" {
		return model.Paper{}, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	source = strings.TrimSpace(source)
	if source == "" {
		return model.Paper{}, fmt.Errorf("%w: enrichment source is required", ErrInvalidInput)
	}
	if source == userSource {
		return model.Paper{}, fmt.Errorf("%w: enrichment source cannot be %q", ErrInvalidInput, userSource)
	}

	cur, err := loadFullPaper(ctx, tx, `WHERE p.id = ?`, id)
	if err != nil {
		return model.Paper{}, err
	}

	prevTitle := cur.Title
	extra := cloneAnyMap(cur.Extra)
	fs := cloneStringMap(cur.FieldSources)
	isLocked := func(field string) bool {
		return fs[field] == userSource
	}
	fieldSource := func(field string) string {
		if perField := strings.TrimSpace(patch.FieldSources[field]); perField != "" && perField != userSource {
			return perField
		}
		return source
	}
	ftsDirty := false

	if patch.ResetExternalFields {
		if !isLocked("type") {
			cur.Type = "article"
			delete(fs, "type")
		}
		if !isLocked("title") && cur.Title != "" {
			cur.Title = ""
			ftsDirty = true
			delete(fs, "title")
		}
		if !isLocked("abstract") && cur.Abstract != "" {
			cur.Abstract = ""
			ftsDirty = true
			delete(fs, "abstract")
		}
		if !isLocked("year") {
			cur.Year = nil
			delete(fs, "year")
		}
		if !isLocked("date") {
			cur.Date = ""
			delete(fs, "date")
		}
		if !isLocked("venue") && cur.Venue != "" {
			cur.Venue = ""
			ftsDirty = true
			delete(fs, "venue")
		}
		if !isLocked("venue_short") && cur.VenueShort != "" {
			cur.VenueShort = ""
			ftsDirty = true
			delete(fs, "venue_short")
		}
		if !isLocked("volume") {
			cur.Volume = ""
			delete(fs, "volume")
		}
		if !isLocked("issue") {
			cur.Issue = ""
			delete(fs, "issue")
		}
		if !isLocked("pages") {
			cur.Pages = ""
			delete(fs, "pages")
		}
		if !isLocked("publisher") {
			cur.Publisher = ""
			delete(fs, "publisher")
		}
		if !isLocked("doi") {
			cur.DOI = ""
			delete(fs, "doi")
		}
		if !isLocked("arxiv_id") {
			cur.ArXivID = ""
			delete(extra, "arxiv_version")
			delete(fs, "arxiv_id")
		}
		if !isLocked("pmid") {
			cur.PMID = ""
			delete(fs, "pmid")
		}
		if !isLocked("url") {
			cur.URL = ""
			delete(fs, "url")
		}
		if !isLocked("language") {
			cur.Language = ""
			delete(fs, "language")
		}
		delete(extra, model.ExtraKeyOpenAccessPDFURL)
		delete(extra, model.ExtraKeyOpenAccessEvidence)
		if !isLocked("creators") && len(cur.Creators) > 0 {
			if _, err := replacePaperCreatorsTx(ctx, tx, cur.ID, nil); err != nil {
				return model.Paper{}, err
			}
			cur.Creators = nil
			delete(fs, "creators")
			ftsDirty = true
		}
		if !isLocked("tags") {
			res, err := tx.ExecContext(ctx, `DELETE FROM paper_tags WHERE paper_id = ? AND source = 'auto'`, cur.ID)
			if err != nil {
				return model.Paper{}, fmt.Errorf("library: clear auto tags: %w", err)
			}
			if rows, _ := res.RowsAffected(); rows > 0 {
				ftsDirty = true
			}
		}
	}

	if patch.Status != nil {
		if !validPaperStatuses[*patch.Status] {
			return model.Paper{}, fmt.Errorf("%w: invalid status %q", ErrInvalidInput, *patch.Status)
		}
		cur.Status = *patch.Status
	}
	if patch.Type != nil && !isLocked("type") {
		if !validPaperTypes[*patch.Type] {
			return model.Paper{}, fmt.Errorf("%w: invalid type %q", ErrInvalidInput, *patch.Type)
		}
		cur.Type = *patch.Type
		fs["type"] = fieldSource("type")
	}
	if patch.Title != nil && !isLocked("title") {
		cur.Title = *patch.Title
		fs["title"] = fieldSource("title")
		ftsDirty = true
	}
	if patch.Abstract != nil && !isLocked("abstract") {
		cur.Abstract = *patch.Abstract
		fs["abstract"] = fieldSource("abstract")
		ftsDirty = true
	}
	if patch.Year != nil && !isLocked("year") {
		y := *patch.Year
		cur.Year = &y
		fs["year"] = fieldSource("year")
	}
	if patch.Date != nil && !isLocked("date") {
		cur.Date = *patch.Date
		fs["date"] = fieldSource("date")
	}
	if patch.Venue != nil && !isLocked("venue") {
		cur.Venue = *patch.Venue
		fs["venue"] = fieldSource("venue")
		ftsDirty = true
	}
	if patch.VenueShort != nil && !isLocked("venue_short") {
		cur.VenueShort = *patch.VenueShort
		fs["venue_short"] = fieldSource("venue_short")
		ftsDirty = true
	}
	if patch.Volume != nil && !isLocked("volume") {
		cur.Volume = *patch.Volume
		fs["volume"] = fieldSource("volume")
	}
	if patch.Issue != nil && !isLocked("issue") {
		cur.Issue = *patch.Issue
		fs["issue"] = fieldSource("issue")
	}
	if patch.Pages != nil && !isLocked("pages") {
		cur.Pages = *patch.Pages
		fs["pages"] = fieldSource("pages")
	}
	if patch.Publisher != nil && !isLocked("publisher") {
		cur.Publisher = *patch.Publisher
		fs["publisher"] = fieldSource("publisher")
	}
	if patch.DOI != nil && !isLocked("doi") {
		normDOI := normalizeDOIValue(*patch.DOI)
		cur.DOI = normDOI
		if normDOI == "" {
			delete(fs, "doi")
		} else {
			fs["doi"] = fieldSource("doi")
		}
	}
	if patch.ArXivID != nil && !isLocked("arxiv_id") {
		aid, ver := normalizeArXivValue(*patch.ArXivID)
		cur.ArXivID = aid
		if aid == "" {
			delete(extra, "arxiv_version")
			delete(fs, "arxiv_id")
		} else {
			if ver != "" {
				extra["arxiv_version"] = ver
			}
			fs["arxiv_id"] = fieldSource("arxiv_id")
		}
	}
	if patch.PMID != nil && !isLocked("pmid") {
		cur.PMID = *patch.PMID
		fs["pmid"] = fieldSource("pmid")
	}
	if patch.URL != nil && !isLocked("url") {
		cur.URL = *patch.URL
		fs["url"] = fieldSource("url")
	}
	if patch.Language != nil && !isLocked("language") {
		cur.Language = *patch.Language
		fs["language"] = fieldSource("language")
	}
	if patch.Extra != nil {
		for k, v := range patch.Extra {
			if v != nil {
				extra[k] = v
			}
		}
	}
	if patch.Creators != nil && !isLocked("creators") {
		savedCreators, err := replacePaperCreatorsTx(ctx, tx, cur.ID, *patch.Creators)
		if err != nil {
			return model.Paper{}, err
		}
		cur.Creators = savedCreators
		fs["creators"] = fieldSource("creators")
		ftsDirty = true
	}
	if len(patch.AutoTags) > 0 && !isLocked("tags") {
		var tags []model.Tag
		for _, name := range patch.AutoTags {
			name = strings.TrimSpace(name)
			if name != "" {
				tags = append(tags, model.Tag{Name: name, Source: "auto"})
			}
		}
		if len(tags) > 0 {
			if _, err := attachPaperTagsTx(ctx, tx, cur.ID, tags); err != nil {
				return model.Paper{}, err
			}
			ftsDirty = true
		}
	}

	if cur.Status == model.StatusOK && cur.CitationKey == "" {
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
	if cur.Title != prevTitle {
		if err := chunk.UpdatePaperTitleContentHashesTx(ctx, tx, cur.ID, cur.Title); err != nil {
			return model.Paper{}, err
		}
	}
	return loadFullPaper(ctx, tx, `WHERE p.id = ?`, id)
}
