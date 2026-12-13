package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/store"
)

type libraryPatchApplier struct {
	lib *library.Store
	db  *store.DB
}

type patchApplyEffect struct {
	AbstractReplaced bool
	TitleChanged     bool
}

func (a *libraryPatchApplier) ApplyPatch(ctx context.Context, paperID string, patch scrape.Patch) error {
	return a.db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := a.ApplyPatchTx(ctx, tx, paperID, patch, nil)
		return err
	})
}

func (a *libraryPatchApplier) ApplyPatchTx(ctx context.Context, tx *sql.Tx, paperID string, patch scrape.Patch, delta *VecDelta) (patchApplyEffect, error) {
	src := strings.TrimSpace(patch.Source)
	if src == "" {
		src = "scrape"
	}
	ep := library.EnrichmentPatch{
		Year:         patch.Year,
		Extra:        cloneMap(patch.Extra),
		FieldSources: maps.Clone(patch.FieldSources),
		AutoTags:     nil,
	}
	if patch.Status != "" {
		s := patch.Status
		ep.Status = &s
	}
	if patch.Type != "" {
		v := patch.Type
		ep.Type = &v
	}
	if patch.Title != "" {
		v := patch.Title
		ep.Title = &v
	}
	if patch.Abstract != "" {
		v := patch.Abstract
		ep.Abstract = &v
	}
	if patch.Date != "" {
		v := patch.Date
		ep.Date = &v
	}
	if patch.Venue != "" {
		v := patch.Venue
		ep.Venue = &v
	}
	if patch.VenueShort != "" {
		v := patch.VenueShort
		ep.VenueShort = &v
	}
	if patch.Volume != "" {
		v := patch.Volume
		ep.Volume = &v
	}
	if patch.Issue != "" {
		v := patch.Issue
		ep.Issue = &v
	}
	if patch.Pages != "" {
		v := patch.Pages
		ep.Pages = &v
	}
	if patch.Publisher != "" {
		v := patch.Publisher
		ep.Publisher = &v
	}
	if patch.DOI != "" {
		v := patch.DOI
		ep.DOI = &v
	} else if patch.ClearDOI {
		empty := ""
		ep.DOI = &empty
	}
	if patch.ArXivID != "" {
		v := patch.ArXivID
		ep.ArXivID = &v
	} else if patch.ClearArXivID {
		empty := ""
		ep.ArXivID = &empty
		delete(ep.Extra, "arxiv_version")
	}
	if patch.PMID != "" {
		v := patch.PMID
		ep.PMID = &v
	}
	if patch.URL != "" {
		v := patch.URL
		ep.URL = &v
	}
	if patch.Language != "" {
		v := patch.Language
		ep.Language = &v
	}
	if len(patch.Creators) > 0 {
		cr := patch.Creators
		ep.Creators = &cr
	}
	if hasVerifiedPatchOA(patch) {
		if ep.Extra == nil {
			ep.Extra = make(map[string]any)
		}
		ep.Extra[model.ExtraKeyOpenAccessPDFURL] = patch.OpenAccessPDFURL
		if patch.OpenAccessEvidence != nil {
			ep.Extra[model.ExtraKeyOpenAccessEvidence] = *patch.OpenAccessEvidence
		} else if ev, ok := model.ParseOpenAccessEvidence(patch.Extra); ok {
			ep.Extra[model.ExtraKeyOpenAccessEvidence] = ev
		}
	} else if ep.Extra != nil {
		// Prevent unverified oa_pdf_url / open_access_pdf_url from leaking into Extra.
		delete(ep.Extra, "oa_pdf_url")
		if _, ok := model.ParseOpenAccessEvidence(ep.Extra); !ok {
			delete(ep.Extra, model.ExtraKeyOpenAccessPDFURL)
		}
	}
	if patch.NeedsReviewReason != "" {
		if ep.Extra == nil {
			ep.Extra = make(map[string]any)
		}
		ep.Extra["needs_review_reason"] = patch.NeedsReviewReason
	}
	if patch.Extra != nil {
		if cands, ok := patch.Extra["needs_review_candidates"]; ok && cands != nil {
			if ep.Extra == nil {
				ep.Extra = make(map[string]any)
			}
			ep.Extra["needs_review_candidates"] = cands
		}
	}
	isExternalSource := func(srcName string) bool {
		return srcName != "" && srcName != scrape.SourceUser && srcName != scrape.SourceIdentify
	}
	var (
		resetApplied  bool
		clearYear     bool
		clearedFields []string
		preResetFS    map[string]string
	)
	if patch.ResetExternalFields || patch.Status == model.StatusOK {
		if cur, getErr := a.lib.GetPaperTx(ctx, tx, paperID); getErr == nil {
			if patch.ResetExternalFields {
				resetApplied = true
				preResetFS = cur.FieldSources
				clearIfExternal := func(field string, dst **string) {
					if *dst != nil {
						return
					}
					if isExternalSource(cur.FieldSources[field]) {
						empty := ""
						*dst = &empty
						clearedFields = append(clearedFields, field)
					}
				}
				if ep.Type == nil && isExternalSource(cur.FieldSources[scrape.FieldType]) {
					defaultType := "article"
					ep.Type = &defaultType
					clearedFields = append(clearedFields, scrape.FieldType)
				}
				clearIfExternal(scrape.FieldAbstract, &ep.Abstract)
				if ep.Year == nil && isExternalSource(cur.FieldSources[scrape.FieldYear]) {
					clearYear = true
					clearedFields = append(clearedFields, scrape.FieldYear)
				}
				clearIfExternal(scrape.FieldDate, &ep.Date)
				clearIfExternal(scrape.FieldVenue, &ep.Venue)
				clearIfExternal(scrape.FieldVenueShort, &ep.VenueShort)
				clearIfExternal(scrape.FieldVolume, &ep.Volume)
				clearIfExternal(scrape.FieldIssue, &ep.Issue)
				clearIfExternal(scrape.FieldPages, &ep.Pages)
				clearIfExternal(scrape.FieldPublisher, &ep.Publisher)
				clearIfExternal(scrape.FieldDOI, &ep.DOI)
				clearIfExternal(scrape.FieldArXivID, &ep.ArXivID)
				clearIfExternal(scrape.FieldPMID, &ep.PMID)
				clearIfExternal(scrape.FieldURL, &ep.URL)
				clearIfExternal(scrape.FieldLanguage, &ep.Language)
				if ep.Creators == nil && isExternalSource(cur.FieldSources[scrape.FieldCreators]) {
					emptyCreators := []model.Creator{}
					ep.Creators = &emptyCreators
					clearedFields = append(clearedFields, scrape.FieldCreators)
				}
			}
			if patch.Status == model.StatusOK && cur.Extra != nil {
				if _, hasReason := cur.Extra["needs_review_reason"]; hasReason {
					if ep.Extra == nil {
						ep.Extra = make(map[string]any)
					}
					ep.Extra["needs_review_reason"] = ""
				}
				if _, hasCands := cur.Extra["needs_review_candidates"]; hasCands {
					if ep.Extra == nil {
						ep.Extra = make(map[string]any)
					}
					ep.Extra["needs_review_candidates"] = []any{}
				}
			}
		}
	}

	var preTitle, preAbstract string
	_ = tx.QueryRowContext(ctx, `SELECT title, COALESCE(abstract, '') FROM papers WHERE id = ?`, paperID).Scan(&preTitle, &preAbstract)

	updated, err := a.lib.ApplyEnrichmentTx(ctx, tx, paperID, src, ep)
	if err != nil {
		return patchApplyEffect{}, err
	}
	if resetApplied {
		if err := a.resetExternalColumnsTx(ctx, tx, paperID, patch, clearYear, clearedFields, preResetFS); err != nil {
			return patchApplyEffect{}, fmt.Errorf("wire: reset external fields for %s: %w", paperID, err)
		}
	}
	var eff patchApplyEffect
	if updated.Title != preTitle {
		if err := chunk.UpdatePaperTitleContentHashesTx(ctx, tx, paperID, updated.Title); err != nil {
			return patchApplyEffect{}, fmt.Errorf("wire: update chunk content hashes for %s: %w", paperID, err)
		}
		eff.TitleChanged = true
	}
	var hasAbstractChunk int
	_ = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chunks WHERE paper_id = ? AND kind = 'abstract')`, paperID).Scan(&hasAbstractChunk)
	abstractChanged := updated.Abstract != preAbstract
	if abstractChanged || (strings.TrimSpace(updated.Abstract) != "" && hasAbstractChunk == 0) {
		if err := delta.CollectRemovedTx(ctx, tx, `SELECT id FROM chunks WHERE paper_id = ? AND kind = 'abstract'`, paperID); err != nil {
			return patchApplyEffect{}, fmt.Errorf("wire: collect abstract chunk ids for %s: %w", paperID, err)
		}
		if _, err := chunk.ReplacePaperAbstractTx(ctx, tx, paperID, updated.Abstract, chunk.Options{}); err != nil {
			return patchApplyEffect{}, fmt.Errorf("wire: update abstract chunk for %s: %w", paperID, err)
		}
		eff.AbstractReplaced = true
	}
	return eff, nil
}

func (a *libraryPatchApplier) resetExternalColumnsTx(ctx context.Context, tx *sql.Tx, paperID string, patch scrape.Patch, clearYear bool, clearedFields []string, preResetFS map[string]string) error {
	clearCitationKey := preResetFS["citation_key"] != scrape.SourceUser && patch.Status != model.StatusOK
	clearOA := !hasVerifiedPatchOA(patch)
	var rawExtra, rawFS string
	if err := tx.QueryRowContext(ctx, `SELECT extra, field_sources FROM papers WHERE id = ?`, paperID).Scan(&rawExtra, &rawFS); err != nil {
		return err
	}
	extra := make(map[string]any)
	if strings.TrimSpace(rawExtra) != "" {
		_ = json.Unmarshal([]byte(rawExtra), &extra)
	}
	if clearOA {
		delete(extra, model.ExtraKeyOpenAccessPDFURL)
		delete(extra, model.ExtraKeyOpenAccessEvidence)
		delete(extra, "oa_pdf_url")
	}
	delete(extra, "arxiv_version")
	delete(extra, "dblp_key")

	fs := make(map[string]string)
	if strings.TrimSpace(rawFS) != "" {
		_ = json.Unmarshal([]byte(rawFS), &fs)
	}
	for _, field := range clearedFields {
		delete(fs, field)
	}
	if clearCitationKey {
		delete(fs, "citation_key")
	}

	extraBytes, err := json.Marshal(extra)
	if err != nil {
		return err
	}
	fsBytes, err := json.Marshal(fs)
	if err != nil {
		return err
	}

	switch {
	case clearYear && clearCitationKey:
		_, err = tx.ExecContext(ctx, `UPDATE papers SET year = NULL, citation_key = NULL, extra = ?, field_sources = ? WHERE id = ?`, string(extraBytes), string(fsBytes), paperID)
	case clearYear:
		_, err = tx.ExecContext(ctx, `UPDATE papers SET year = NULL, extra = ?, field_sources = ? WHERE id = ?`, string(extraBytes), string(fsBytes), paperID)
	case clearCitationKey:
		_, err = tx.ExecContext(ctx, `UPDATE papers SET citation_key = NULL, extra = ?, field_sources = ? WHERE id = ?`, string(extraBytes), string(fsBytes), paperID)
	default:
		_, err = tx.ExecContext(ctx, `UPDATE papers SET extra = ?, field_sources = ? WHERE id = ?`, string(extraBytes), string(fsBytes), paperID)
	}
	return err
}
