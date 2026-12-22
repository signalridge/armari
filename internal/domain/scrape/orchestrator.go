package scrape

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

// SourceOutcomeStatus classifies the outcome of querying a single metadata source.
type SourceOutcomeStatus string

const (
	SourceStatusOK        SourceOutcomeStatus = "ok"
	SourceStatusNotFound  SourceOutcomeStatus = "not_found"
	SourceStatusDisabled  SourceOutcomeStatus = "disabled"
	SourceStatusTransient SourceOutcomeStatus = "transient"
	SourceStatusNeedsUser SourceOutcomeStatus = "needs_user"
	SourceStatusPermanent SourceOutcomeStatus = "permanent"
)

// SourceOutcome records the per-source result of a Scrape run.
type SourceOutcome struct {
	Source     string              `json:"source"`
	Status     SourceOutcomeStatus `json:"status"`
	ErrorClass string              `json:"errorClass,omitempty"`
	Message    string              `json:"message,omitempty"`
}

// OrchestratorConfig configures identification, scraping, cross-checking, and merging.
type OrchestratorConfig struct {
	Privacy               privacy.Checker
	Scrapers              []Scraper
	Merge                 MergeConfig
	Applier               PatchApplier
	CrossCheckThresh      float64
	TitleSearchThresh     float64
	EnrichTitleMatches    bool
	SkipSources           map[string]bool
	DeferApplyOnTransient bool
}

// ScrapeOutcome describes the full result of running identify + scrape + merge.
type ScrapeOutcome struct {
	Identified        IdentifyResult           `json:"identified"`
	Patch             Patch                    `json:"patch"`
	Candidates        []Patch                  `json:"candidates,omitempty"`
	Status            string                   `json:"status"`
	RejectedDOIs      []string                 `json:"rejectedDois,omitempty"`
	RejectedArXivIDs  []string                 `json:"rejectedArxivIds,omitempty"`
	SourcesAttempted  []string                 `json:"sourcesAttempted,omitempty"`
	SourcesSucceeded  []string                 `json:"sourcesSucceeded,omitempty"`
	SourceOutcomes    map[string]SourceOutcome `json:"sourceOutcomes,omitempty"`
	Errors            []error                  `json:"-"`
	PrivacyBlocked    bool                     `json:"privacyBlocked,omitempty"`
	PrivacyBlockError error                    `json:"-"`
	NeedsReviewReason string                   `json:"needsReviewReason,omitempty"`
}

// HasTransientError reports whether any error recorded in outcome is transient.
func (o ScrapeOutcome) HasTransientError() bool {
	for _, err := range o.Errors {
		if ErrorClass(err) == model.ErrTransient {
			return true
		}
	}
	return false
}

// Orchestrator coordinates PDF clue extraction, privacy filtering, source
// querying, identifier cross-checking, title search fallback, and merging.
type Orchestrator struct {
	cfg OrchestratorConfig
}

// NewOrchestrator constructs an Orchestrator with sensible defaults.
func NewOrchestrator(cfg OrchestratorConfig) *Orchestrator {
	if cfg.Privacy == nil {
		cfg.Privacy = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	}
	if len(cfg.Merge.DefaultPriority) == 0 {
		cfg.Merge = DefaultMergeConfig()
	}
	if cfg.CrossCheckThresh <= 0 {
		cfg.CrossCheckThresh = DefaultIdentifierCrossCheckThreshold
	}
	if cfg.TitleSearchThresh <= 0 {
		cfg.TitleSearchThresh = DefaultTitleSearchThreshold
	}
	return &Orchestrator{cfg: cfg}
}

// ScrapeIdentified runs scraping using an already-computed IdentifyResult
// (useful both after Identify and during offline replay evaluation).
func (o *Orchestrator) ScrapeIdentified(ctx context.Context, idRes IdentifyResult, existing *model.Paper) (ScrapeOutcome, error) {
	d := Draft{
		HasPDF:        true,
		Title:         idRes.BestTitle(),
		FirstPageText: idRes.FirstPageText,
		DOI:           idRes.PrimaryDOI(),
		ArXivID:       idRes.PrimaryArXiv(),
		Year:          idRes.BestYear(),
	}
	for _, cr := range idRes.BestCreators() {
		if name := creatorMatchSeed(cr); name != "" {
			d.Authors = append(d.Authors, name)
		}
	}
	if existing != nil {
		d.PaperID = existing.ID
		d.Private = existing.Private
		if d.DOI == "" && existing.DOI != "" {
			d.DOI = existing.DOI
		}
		if d.ArXivID == "" && existing.ArXivID != "" {
			d.ArXivID = existing.ArXivID
		}
		if d.Title == "" && existing.Title != "" {
			d.Title = existing.Title
		}
		if d.Year == 0 && existing.Year != nil {
			d.Year = *existing.Year
		}
		if len(d.Authors) == 0 {
			for _, cr := range existing.Creators {
				if name := creatorMatchSeed(cr); name != "" {
					d.Authors = append(d.Authors, name)
				}
			}
		}
	}

	return o.run(ctx, d, idRes, existing)
}

// ScrapeDraft runs scraping directly from a Draft (for example, when a user
// pastes a DOI or arXiv ID without a PDF attachment).
func (o *Orchestrator) ScrapeDraft(ctx context.Context, d Draft, existing *model.Paper) (ScrapeOutcome, error) {
	if existing != nil {
		if d.PaperID == "" {
			d.PaperID = existing.ID
		}
		if !d.Private {
			d.Private = existing.Private
		}
	}
	return o.run(ctx, d, IdentifyResult{FirstPageText: d.FirstPageText, GuessedTitle: d.Title}, existing)
}

func (o *Orchestrator) run(ctx context.Context, baseDraft Draft, idRes IdentifyResult, existing *model.Paper) (ScrapeOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if baseDraft.PMID == "" && existing != nil {
		baseDraft.PMID = strings.TrimSpace(existing.PMID)
	}
	outcome := ScrapeOutcome{
		Identified:     idRes,
		Status:         model.StatusDraft,
		SourceOutcomes: make(map[string]SourceOutcome),
	}

	// Pre-flight privacy checks for identifier and title queries independently (I27).
	idMeta := privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		PaperID: baseDraft.PaperID,
		Private: baseDraft.Private,
	}
	titleMeta := privacy.RequestMeta{
		Kind:    privacy.KindScrapeTitle,
		PaperID: baseDraft.PaperID,
		Private: baseDraft.Private,
	}
	idErr := o.cfg.Privacy.Check(idMeta, nil)
	titleErr := o.cfg.Privacy.Check(titleMeta, nil)
	allowIdentifier := idErr == nil
	allowTitle := titleErr == nil
	if !allowIdentifier && !allowTitle {
		outcome.PrivacyBlocked = true
		outcome.PrivacyBlockError = idErr
		outcome.Status = model.StatusDraft
		return outcome, nil
	}

	doiCandidates := buildDOICandidates(baseDraft.DOI, idRes.DOIs)
	arxivCandidates := buildArXivCandidates(baseDraft.ArXivID, idRes.ArXivIDs)

	var verifiedPatches []Patch
	var verifiedDOI string
	var verifiedArXiv string
	var verifiedTitle string
	attempted := make(map[string]bool)
	succeeded := make(map[string]bool)
	var rejectedDOISet = make(map[string]bool)
	var rejectedArXivSet = make(map[string]bool)

	recordAttempt := func(name string) {
		if !attempted[name] {
			attempted[name] = true
			outcome.SourcesAttempted = append(outcome.SourcesAttempted, name)
		}
	}
	recordSuccess := func(name string) {
		if !succeeded[name] {
			succeeded[name] = true
			outcome.SourcesSucceeded = append(outcome.SourcesSucceeded, name)
		}
		outcome.SourceOutcomes[name] = SourceOutcome{
			Source: name,
			Status: SourceStatusOK,
		}
	}
	recordError := func(name string, err error) {
		if err == nil || succeeded[name] {
			return
		}
		if errors.Is(err, ErrSourceDisabled) {
			if _, exists := outcome.SourceOutcomes[name]; !exists {
				outcome.SourceOutcomes[name] = SourceOutcome{Source: name, Status: SourceStatusDisabled}
			}
			return
		}
		if errors.Is(err, ErrNotFound) {
			if cur, exists := outcome.SourceOutcomes[name]; !exists || cur.Status == SourceStatusDisabled {
				outcome.SourceOutcomes[name] = SourceOutcome{Source: name, Status: SourceStatusNotFound}
			}
			return
		}
		cls := ErrorClass(err)
		status := SourceStatusPermanent
		switch cls {
		case model.ErrTransient:
			status = SourceStatusTransient
		case model.ErrNeedsUser:
			status = SourceStatusNeedsUser
		}
		// Prefer surfacing transient or needs_user over not_found/permanent.
		if cur, exists := outcome.SourceOutcomes[name]; exists {
			if cur.Status == SourceStatusOK || (cur.Status == SourceStatusTransient && status != SourceStatusTransient) {
				return
			}
		}
		outcome.SourceOutcomes[name] = SourceOutcome{
			Source:     name,
			Status:     status,
			ErrorClass: cls,
			Message:    err.Error(),
		}
	}

	// Track patches rejected solely due to conflict with existing paper identity
	// across Phase 1A, 1B, and Phase 2 so conflicting matches always surface as needs_review.
	var conflictingExisting []Patch

	// Phase 1A: Try candidate DOIs in priority order and cross-check against page 1.
	if allowIdentifier {
		for _, candDOI := range doiCandidates {
			d := baseDraft
			d.DOI = candDOI
			d.ArXivID = ""
			patches, errs := o.queryIdentifierScrapers(ctx, d, recordAttempt, recordError)
			outcome.Errors = append(outcome.Errors, errs...)
			if len(patches) == 0 {
				continue
			}

			// Cross-check the returned title against PDF page 1 (when we have a PDF).
			accepted := o.filterCrossChecked(patches, d)
			if len(accepted) > 0 {
				eff := existingIdentityPaper(existing, rejectedDOISet, rejectedArXivSet)
				var compatible []Patch
				for _, p := range accepted {
					if conflictsWithExistingIdentity(p, eff) {
						conflictingExisting = append(conflictingExisting, p)
						continue
					}
					compatible = append(compatible, p)
				}
				if len(compatible) > 0 {
					verifiedDOI = candDOI
					for _, p := range compatible {
						recordSuccess(p.Source)
						if verifiedTitle == "" && p.Title != "" {
							verifiedTitle = p.Title
						}
						if verifiedArXiv == "" && p.ArXivID != "" {
							verifiedArXiv = p.ArXivID
						}
					}
					verifiedPatches = append(verifiedPatches, compatible...)
					break
				}
				continue
			}
			rejectedDOISet[candDOI] = true
			outcome.RejectedDOIs = append(outcome.RejectedDOIs, candDOI)
		}
	}

	// Phase 1B: Try candidate arXiv IDs in priority order and cross-check against page 1.
	if allowIdentifier {
		for _, candArXiv := range arxivCandidates {
			if verifiedArXiv != "" && verifiedArXiv == candArXiv {
				break
			}
			d := baseDraft
			d.DOI = ""
			d.ArXivID = candArXiv
			patches, errs := o.queryIdentifierScrapers(ctx, d, recordAttempt, recordError)
			outcome.Errors = append(outcome.Errors, errs...)
			if len(patches) == 0 {
				continue
			}

			accepted := o.filterCrossChecked(patches, d)
			if len(accepted) > 0 {
				eff := existingIdentityPaper(existing, rejectedDOISet, rejectedArXivSet)
				var compatible []Patch
				for _, p := range accepted {
					if conflictsWithExistingIdentity(p, eff) {
						conflictingExisting = append(conflictingExisting, p)
						continue
					}
					if len(verifiedPatches) > 0 && patchConflictsWithSet(p, verifiedPatches, rejectedDOISet, rejectedArXivSet) {
						continue
					}
					compatible = append(compatible, p)
				}
				accepted = compatible
			}
			if len(accepted) > 0 {
				verifiedArXiv = candArXiv
				for _, p := range accepted {
					recordSuccess(p.Source)
					if verifiedTitle == "" && p.Title != "" {
						verifiedTitle = p.Title
					}
					if verifiedDOI == "" && p.DOI != "" && !rejectedDOISet[p.DOI] {
						verifiedDOI = p.DOI
					}
				}
				verifiedPatches = append(verifiedPatches, accepted...)
				break
			}
			rejectedArXivSet[candArXiv] = true
			outcome.RejectedArXivIDs = append(outcome.RejectedArXivIDs, candArXiv)
		}
	}

	// A paper known only by its PMID: look it up directly. With a DOI or arXiv
	// ID the lookup already happened above, since PubMed prefers Draft.PMID.
	if allowIdentifier && len(doiCandidates) == 0 && len(arxivCandidates) == 0 && baseDraft.PMID != "" {
		patches, errs := o.queryIdentifierScrapers(ctx, baseDraft, recordAttempt, recordError)
		outcome.Errors = append(outcome.Errors, errs...)
		for _, p := range o.filterCrossChecked(patches, baseDraft) {
			if conflictsWithExistingIdentity(p, existing) {
				conflictingExisting = append(conflictingExisting, p)
				continue
			}
			recordSuccess(p.Source)
			if verifiedTitle == "" {
				verifiedTitle = p.Title
			}
			if verifiedDOI == "" {
				verifiedDOI = p.DOI
			}
			if verifiedArXiv == "" {
				verifiedArXiv = p.ArXivID
			}
			verifiedPatches = append(verifiedPatches, p)
		}
	}

	// Phase 1C: Secondary identifier enrichment (e.g. arXiv returned a published
	// DOI -> query Crossref/DBLP/OpenAlex/S2 by that DOI; or DOI returned an arXiv ID).
	if allowIdentifier && len(verifiedPatches) > 0 && (verifiedDOI != "" || verifiedArXiv != "") {
		seenSource := make(map[string]bool, len(verifiedPatches))
		for _, p := range verifiedPatches {
			seenSource[p.Source] = true
		}
		enrichDraft := baseDraft
		enrichDraft.DOI = verifiedDOI
		enrichDraft.ArXivID = verifiedArXiv
		if enrichDraft.Title == "" {
			enrichDraft.Title = verifiedTitle
		}
		for _, s := range o.cfg.Scrapers {
			if s.Sends() != QueryIdentifier || seenSource[s.Name()] || o.cfg.SkipSources[s.Name()] || skipFallback(s, enrichDraft, true) {
				continue
			}
			if !s.Applies(enrichDraft) {
				continue
			}
			recordAttempt(s.Name())
			p, err := s.Scrape(ctx, enrichDraft)
			if err != nil {
				recordError(s.Name(), err)
				if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrSourceDisabled) {
					outcome.Errors = append(outcome.Errors, err)
				}
				continue
			}
			if o.verifyPatchTitle(p, enrichDraft, verifiedTitle) &&
				!patchConflictsWithSet(p, verifiedPatches, rejectedDOISet, rejectedArXivSet) &&
				!conflictsWithExistingIdentity(p, existingIdentityPaper(existing, rejectedDOISet, rejectedArXivSet)) {
				recordSuccess(p.Source)
				seenSource[p.Source] = true
				verifiedPatches = append(verifiedPatches, p)
			}
		}

		// Optional title-based enrichment (e.g., DBLP canonical venue) when
		// verified identifier match is still a preprint or lacks short venue.
		if verifiedTitle != "" && needsVenueEnrichment(verifiedPatches) {
			titleMeta := privacy.RequestMeta{
				Kind:    privacy.KindScrapeTitle,
				PaperID: baseDraft.PaperID,
				Private: baseDraft.Private,
			}
			if o.cfg.Privacy.Check(titleMeta, nil) == nil {
				td := baseDraft
				td.DOI = ""
				td.ArXivID = ""
				td.Title = verifiedTitle
				for _, s := range o.cfg.Scrapers {
					if s.Sends() != QueryTitle || seenSource[s.Name()] || o.cfg.SkipSources[s.Name()] || skipFallback(s, td, true) {
						continue
					}
					if !s.Applies(td) {
						continue
					}
					recordAttempt(s.Name())
					p, err := s.Scrape(ctx, td)
					if err != nil {
						recordError(s.Name(), err)
						if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrSourceDisabled) {
							outcome.Errors = append(outcome.Errors, err)
						}
						continue
					}
					if TitleSimilarity(p.Title, verifiedTitle) >= 0.90 &&
						!patchConflictsWithSet(p, verifiedPatches, rejectedDOISet, rejectedArXivSet) &&
						!conflictsWithExistingIdentity(p, existingIdentityPaper(existing, rejectedDOISet, rejectedArXivSet)) &&
						creatorsCompatibleWithSet(p.Creators, verifiedPatches) {
						recordSuccess(p.Source)
						seenSource[p.Source] = true
						verifiedPatches = append(verifiedPatches, p)
					}
				}
			}
		}
	}

	// Phase 2: Fallback to title search if no identifier was verified.
	effExisting := existingIdentityPaper(existing, rejectedDOISet, rejectedArXivSet)
	existingRejected := existingIdentityRejected(existing, rejectedDOISet, rejectedArXivSet)
	var lowSimilarityHits bool
	var ambiguousReason string
	if len(verifiedPatches) == 0 && strings.TrimSpace(baseDraft.Title) != "" {
		if !allowTitle {
			// In identifiers-only mode, skip title queries without erroring.
			outcome.PrivacyBlocked = true
			outcome.PrivacyBlockError = titleErr
		} else {
			td := baseDraft
			td.DOI = ""
			td.ArXivID = ""
			var titleAccepted []Patch

			for _, s := range o.cfg.Scrapers {
				if s.Sends() != QueryTitle || o.cfg.SkipSources[s.Name()] || skipFallback(s, td, len(titleAccepted) > 0) || !s.Applies(td) {
					continue
				}
				recordAttempt(s.Name())
				var patches []Patch
				var err error
				if cs, ok := s.(CandidateScraper); ok {
					patches, err = cs.ScrapeCandidates(ctx, td)
				} else {
					var p Patch
					p, err = s.Scrape(ctx, td)
					if err == nil {
						patches = []Patch{p}
					}
				}
				if err != nil {
					recordError(s.Name(), err)
					if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrSourceDisabled) {
						outcome.Errors = append(outcome.Errors, err)
					}
					continue
				}
				for _, p := range patches {
					sim := TitleSimilarity(p.Title, td.Title)
					if sim >= o.cfg.TitleSearchThresh {
						if patchRejectedBySets(p, rejectedDOISet, rejectedArXivSet) {
							lowSimilarityHits = true
							continue
						}
						if conflictsWithExistingIdentity(p, effExisting) {
							recordSuccess(p.Source)
							conflictingExisting = append(conflictingExisting, p)
							continue
						}
						recordSuccess(p.Source)
						titleAccepted = append(titleAccepted, p)
					} else {
						lowSimilarityHits = true
					}
				}
			}

			if len(titleAccepted) > 0 {
				clusters := clusterTitlePatches(titleAccepted, td, effExisting, o.cfg.Merge)
				if len(clusters) == 1 {
					discoveredDOI, discoveredArXiv := clusterIdentifiers(clusters[0].patches, rejectedDOISet, rejectedArXivSet)
					// Enrich title-matched paper by newly discovered DOI/arXiv from formal sources.
					if allowIdentifier && (discoveredDOI != "" || discoveredArXiv != "") {
						seen := make(map[string]bool, len(clusters[0].patches))
						for _, p := range clusters[0].patches {
							seen[p.Source] = true
						}
						ed := baseDraft
						ed.DOI = discoveredDOI
						ed.ArXivID = discoveredArXiv
						var enrichedExtra []Patch
						for _, s := range o.cfg.Scrapers {
							if s.Sends() != QueryIdentifier || seen[s.Name()] || o.cfg.SkipSources[s.Name()] || skipFallback(s, ed, true) || !s.Applies(ed) {
								continue
							}
							recordAttempt(s.Name())
							p, err := s.Scrape(ctx, ed)
							if err != nil {
								recordError(s.Name(), err)
								continue
							}
							if TitleSimilarity(p.Title, td.Title) >= o.cfg.TitleSearchThresh &&
								!patchRejectedBySets(p, rejectedDOISet, rejectedArXivSet) &&
								!conflictsWithExistingIdentity(p, effExisting) {
								recordSuccess(p.Source)
								seen[p.Source] = true
								enrichedExtra = append(enrichedExtra, p)
							}
						}
						if len(enrichedExtra) > 0 {
							combined := make([]Patch, 0, len(clusters[0].patches)+len(enrichedExtra))
							combined = append(combined, clusters[0].patches...)
							combined = append(combined, enrichedExtra...)
							clusters = clusterTitlePatches(combined, td, effExisting, o.cfg.Merge)
						}
					}
				}

				if len(clusters) == 1 && len(conflictingExisting) == 0 {
					verifiedPatches = append(verifiedPatches, clusters[0].patches...)
				} else {
					for _, c := range clusters {
						outcome.Candidates = append(outcome.Candidates, c.merged)
					}
					if len(conflictingExisting) > 0 {
						for _, c := range clusterTitlePatches(conflictingExisting, td, nil, o.cfg.Merge) {
							outcome.Candidates = append(outcome.Candidates, c.merged)
						}
						ambiguousReason = "title search result conflicts with existing paper identifier"
					} else {
						ambiguousReason = conflictReasonForClusters(clusters)
					}
				}
			} else if len(conflictingExisting) > 0 {
				for _, c := range clusterTitlePatches(conflictingExisting, td, nil, o.cfg.Merge) {
					outcome.Candidates = append(outcome.Candidates, c.merged)
				}
				ambiguousReason = "title search result conflicts with existing paper identifier"
			}
		}
	}

	// If the existing paper's reliable identifier was rejected during cross-check
	// and scraping found a replacement candidate, or if conflicting-existing
	// candidates were found in Phase 1/2, do NOT auto-promote to ok; surface clean
	// candidates for explicit review without carrying stale work fields.
	if existingRejected && len(verifiedPatches) > 0 {
		for _, c := range clusterTitlePatches(verifiedPatches, baseDraft, effExisting, o.cfg.Merge) {
			outcome.Candidates = append(outcome.Candidates, c.merged)
		}
		verifiedPatches = nil
		ambiguousReason = "matched work replaces rejected paper identifier"
	}
	if len(verifiedPatches) > 0 && !mergeAdoptsAnyPatch(effExisting, verifiedPatches) {
		for _, c := range clusterTitlePatches(verifiedPatches, baseDraft, nil, o.cfg.Merge) {
			outcome.Candidates = append(outcome.Candidates, c.merged)
		}
		verifiedPatches = nil
		ambiguousReason = "matched patches conflict with existing paper identifier"
	}
	if len(verifiedPatches) == 0 && len(conflictingExisting) > 0 && ambiguousReason == "" {
		for _, c := range clusterTitlePatches(conflictingExisting, baseDraft, nil, o.cfg.Merge) {
			outcome.Candidates = append(outcome.Candidates, c.merged)
		}
		ambiguousReason = "identifier search result conflicts with existing paper identifier"
	}

	// Determine final status and build merged Patch.
	if len(verifiedPatches) > 0 {
		merged := MergePatches(effExisting, verifiedPatches, o.cfg.Merge)
		// Never leak a rejected or unverified identify-sourced identifier onto a status=ok patch.
		if merged.DOI != "" {
			if normDOI, ok := ident.NormalizeDOI(merged.DOI); ok && rejectedDOISet[normDOI] && verifiedDOI != merged.DOI {
				merged.DOI = ""
				merged.ClearDOI = true
				delete(merged.FieldSources, FieldDOI)
			}
		}
		if merged.ArXivID != "" {
			if normAx, _, ok := ident.NormalizeArXiv(merged.ArXivID); ok && rejectedArXivSet[normAx] && verifiedArXiv != merged.ArXivID {
				merged.ArXivID = ""
				merged.ClearArXivID = true
				delete(merged.FieldSources, FieldArXivID)
				delete(merged.Extra, "arxiv_version")
			}
		}
		if existing != nil && existing.DOI != "" && existing.FieldSources[FieldDOI] != SourceUser {
			normExDOI, ok := ident.NormalizeDOI(existing.DOI)
			if existing.FieldSources[FieldDOI] == SourceIdentify || (ok && rejectedDOISet[normExDOI]) {
				normMergedDOI, _ := ident.NormalizeDOI(merged.DOI)
				if merged.DOI == "" || (normMergedDOI == normExDOI && verifiedDOI != merged.DOI) {
					merged.DOI = ""
					merged.ClearDOI = true
					delete(merged.FieldSources, FieldDOI)
				}
			}
		}
		if existing != nil && existing.ArXivID != "" && existing.FieldSources[FieldArXivID] != SourceUser {
			normExAx, _, ok := ident.NormalizeArXiv(existing.ArXivID)
			if existing.FieldSources[FieldArXivID] == SourceIdentify || (ok && rejectedArXivSet[normExAx]) {
				normMergedAx, _, _ := ident.NormalizeArXiv(merged.ArXivID)
				if merged.ArXivID == "" || (normMergedAx == normExAx && verifiedArXiv != merged.ArXivID) {
					merged.ArXivID = ""
					merged.ClearArXivID = true
					delete(merged.FieldSources, FieldArXivID)
					delete(merged.Extra, "arxiv_version")
				}
			}
		}
		merged.ResetExternalFields = existingRejected
		merged.Status = model.StatusOK
		outcome.Status = model.StatusOK
		outcome.Patch = merged
	} else {
		// No verified match. Determine whether status is needs_review or draft.
		status := model.StatusDraft
		var reason string
		switch {
		case ambiguousReason != "":
			status = model.StatusNeedsReview
			reason = ambiguousReason
		case lowSimilarityHits:
			status = model.StatusNeedsReview
			reason = "title search results below similarity threshold"
		case baseDraft.HasPDF && !idRes.HasTextLayer:
			status = model.StatusNeedsReview
			reason = "pdf has no extractable text layer (possible scan)"
		case len(outcome.RejectedDOIs) > 0 || len(outcome.RejectedArXivIDs) > 0:
			status = model.StatusNeedsReview
			reason = "candidate identifiers failed first-page cross-check and no title match found"
		}
		normExDOI, okExDOI := "", false
		if existing != nil && existing.DOI != "" {
			normExDOI, okExDOI = ident.NormalizeDOI(existing.DOI)
		}
		normExAx, _, okExAx := "", "", false
		if existing != nil && existing.ArXivID != "" {
			normExAx, _, okExAx = ident.NormalizeArXiv(existing.ArXivID)
		}
		clearDOI := existing != nil && okExDOI && rejectedDOISet[normExDOI] && existing.FieldSources[FieldDOI] != SourceUser
		clearArXiv := existing != nil && okExAx && rejectedArXivSet[normExAx] && existing.FieldSources[FieldArXivID] != SourceUser
		var reviewExtra map[string]any
		if status == model.StatusNeedsReview && len(outcome.Candidates) > 0 {
			reviewExtra = map[string]any{
				"needs_review_candidates": buildNeedsReviewCandidateRecords(outcome.Candidates, baseDraft.Title),
			}
		}
		outcome.Status = status
		outcome.NeedsReviewReason = reason
		outcome.Patch = Patch{
			Status:              status,
			NeedsReviewReason:   reason,
			ClearDOI:            clearDOI,
			ClearArXivID:        clearArXiv,
			ResetExternalFields: existingRejected,
			Extra:               reviewExtra,
		}
	}

	if o.cfg.Applier != nil && baseDraft.PaperID != "" {
		if !(o.cfg.DeferApplyOnTransient && len(verifiedPatches) == 0 && outcome.HasTransientError()) {
			if err := o.cfg.Applier.ApplyPatch(ctx, baseDraft.PaperID, outcome.Patch); err != nil {
				return outcome, fmt.Errorf("apply patch for %s: %w", baseDraft.PaperID, err)
			}
		}
	}
	return outcome, nil
}

func (o *Orchestrator) queryIdentifierScrapers(ctx context.Context, d Draft, recordAttempt func(string), recordError func(string, error)) ([]Patch, []error) {
	var patches []Patch
	var errs []error
	for _, s := range o.cfg.Scrapers {
		if s.Sends() != QueryIdentifier || o.cfg.SkipSources[s.Name()] || skipFallback(s, d, len(patches) > 0) || !s.Applies(d) {
			continue
		}
		recordAttempt(s.Name())
		p, err := s.Scrape(ctx, d)
		if err != nil {
			recordError(s.Name(), err)
			if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrSourceDisabled) {
				errs = append(errs, err)
			}
			continue
		}
		patches = append(patches, p)
	}
	return patches, errs
}

func (o *Orchestrator) filterCrossChecked(patches []Patch, d Draft) []Patch {
	expectedFormalDOI, _ := normalizeFormalDOI(d.DOI)
	if !d.HasPDF {
		// Direct identifier input (no PDF attached): accept without page-1 cross-check,
		// but reject patches returning a conflicting formal DOI.
		var out []Patch
		for _, p := range patches {
			if pFormalDOI, ok := normalizeFormalDOI(p.DOI); ok && expectedFormalDOI != "" && pFormalDOI != expectedFormalDOI {
				continue
			}
			out = append(out, p)
		}
		return out
	}
	// Scanned PDF (no text layer and no title clue) cannot verify identifiers.
	if strings.TrimSpace(d.FirstPageText) == "" && strings.TrimSpace(d.Title) == "" {
		return nil
	}
	var out []Patch
	for _, p := range patches {
		if pFormalDOI, ok := normalizeFormalDOI(p.DOI); ok && expectedFormalDOI != "" && pFormalDOI != expectedFormalDOI {
			continue
		}
		if _, ok := TitleMatchesFirstPage(p.Title, d.Title, d.FirstPageText, o.cfg.CrossCheckThresh); ok {
			out = append(out, p)
		}
	}
	return out
}

func (o *Orchestrator) verifyPatchTitle(p Patch, d Draft, verifiedTitle string) bool {
	if verifiedTitle != "" && TitleSimilarity(p.Title, verifiedTitle) >= 0.85 {
		return true
	}
	if !d.HasPDF {
		return true
	}
	_, ok := TitleMatchesFirstPage(p.Title, d.Title, d.FirstPageText, o.cfg.CrossCheckThresh)
	return ok
}

func needsVenueEnrichment(patches []Patch) bool {
	hasFormal := false
	hasShort := false
	for _, p := range patches {
		if !p.IsPreprint && p.Type != "preprint" && p.Source != SourceArXiv {
			hasFormal = true
		}
		if p.VenueShort != "" {
			hasShort = true
		}
	}
	return !hasFormal || !hasShort
}

func buildDOICandidates(primary string, list []IdentifierCandidate) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(raw string) {
		if norm, ok := ident.NormalizeDOI(raw); ok && !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	if primary != "" {
		add(primary)
	}
	for _, c := range list {
		if !c.InReferences {
			add(c.Value)
		}
	}
	return out
}

func buildArXivCandidates(primary string, list []IdentifierCandidate) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(raw string) {
		if norm, _, ok := ident.NormalizeArXiv(raw); ok && !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	if primary != "" {
		add(primary)
	}
	for _, c := range list {
		if !c.InReferences {
			add(c.Value)
		}
	}
	return out
}

// FallbackScraper marks a source that is only queried when no other source has
// matched the paper yet, unless the paper already carries that source's own
// identifier (Draft.PMID for PubMed). It keeps niche sources from adding a
// request to every enrichment.
type FallbackScraper interface {
	Scraper
	FallbackOnly() bool
}

// skipFallback reports whether s is a fallback-only source that must stay
// silent because another source already matched (matched) and the draft has
// no identifier of the source's own.
func skipFallback(s Scraper, d Draft, matched bool) bool {
	fs, ok := s.(FallbackScraper)
	return ok && fs.FallbackOnly() && matched && strings.TrimSpace(d.PMID) == ""
}
