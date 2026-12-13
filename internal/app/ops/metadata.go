package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/errs"
)

// MetadataDeps configures metadata.* operation dependencies.
type MetadataDeps struct {
	CommonDeps
	Papers   *library.Store
	Scrapers func(ctx context.Context) []scrape.Scraper
}

// MetadataCandidateView represents one candidate metadata patch retrieved from
// upstream bibliographic sources, with optional per-field provenance (B-03).
type MetadataCandidateView struct {
	Source             string                    `json:"source"`
	QueryKind          string                    `json:"queryKind,omitzero"`
	Type               string                    `json:"type,omitzero"`
	Title              string                    `json:"title"`
	Abstract           string                    `json:"abstract,omitzero"`
	Year               *int                      `json:"year,omitzero"`
	Date               string                    `json:"date,omitzero"`
	Venue              string                    `json:"venue,omitzero"`
	VenueShort         string                    `json:"venueShort,omitzero"`
	Volume             string                    `json:"volume,omitzero"`
	Issue              string                    `json:"issue,omitzero"`
	Pages              string                    `json:"pages,omitzero"`
	Publisher          string                    `json:"publisher,omitzero"`
	DOI                string                    `json:"doi,omitzero"`
	ArXivID            string                    `json:"arxivId,omitzero"`
	PMID               string                    `json:"pmid,omitzero"`
	URL                string                    `json:"url,omitzero"`
	Language           string                    `json:"language,omitzero"`
	Creators           []CreatorInput            `json:"creators,omitzero"`
	FieldSources       map[string]string         `json:"fieldSources,omitzero"`
	OpenAccessPDFURL   string                    `json:"openAccessPdfUrl,omitzero"`
	OpenAccessEvidence *model.OpenAccessEvidence `json:"openAccessEvidence,omitzero"`
	CandidateToken     string                    `json:"candidateToken,omitzero"`
	Similarity         float64                   `json:"similarity"`
}

const (
	maxCachedCandidates = 2048
	candidateTokenTTL   = 30 * time.Minute
)

type cachedCandidateEntry struct {
	token         string
	paperID       string
	paperRevision int64
	candidate     MetadataCandidateView
	oaEvidence    *model.OpenAccessEvidence
	createdAt     time.Time
}

type candidateTokenCache struct {
	mu      sync.Mutex
	entries map[string]cachedCandidateEntry
	order   []string
}

func newCandidateTokenCache() *candidateTokenCache {
	return &candidateTokenCache{
		entries: make(map[string]cachedCandidateEntry),
	}
}

func (c *candidateTokenCache) put(paperID string, paperRevision int64, cand MetadataCandidateView, oaEv *model.OpenAccessEvidence, now time.Time) (string, error) {
	u, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	tok := u.String()
	cand.CandidateToken = tok

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.order) >= maxCachedCandidates {
		evict := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, evict)
	}
	var evCopy *model.OpenAccessEvidence
	if oaEv != nil {
		cp := *oaEv
		evCopy = &cp
	}
	c.entries[tok] = cachedCandidateEntry{
		token:         tok,
		paperID:       paperID,
		paperRevision: paperRevision,
		candidate:     cand,
		oaEvidence:    evCopy,
		createdAt:     now,
	}
	c.order = append(c.order, tok)
	return tok, nil
}

func (c *candidateTokenCache) lookup(tok string, now time.Time) (cachedCandidateEntry, bool) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return cachedCandidateEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[tok]
	if !ok {
		return cachedCandidateEntry{}, false
	}
	if !e.createdAt.IsZero() && now.Sub(e.createdAt) > candidateTokenTTL {
		delete(c.entries, tok)
		return cachedCandidateEntry{}, false
	}
	return e, true
}

// MetadataCandidatesIn fetches interactive metadata match candidates for a paper.
type MetadataCandidatesIn struct {
	Selector   op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
	QueryTitle string      `json:"queryTitle,omitzero" jsonschema:"Optional user-supplied search title override"`
	DOI        string      `json:"doi,omitzero" jsonschema:"Optional user-supplied DOI override for re-fetching candidates"`
	ArXivID    string      `json:"arxivId,omitzero" jsonschema:"Optional user-supplied arXiv ID override for re-fetching candidates"`
}

// MetadataCandidatesOut returns ranked metadata candidates alongside paperRevision.
type MetadataCandidatesOut struct {
	PaperID            string                  `json:"paperId"`
	PaperRevision      int64                   `json:"paperRevision"`
	BlockedReason      string                  `json:"blockedReason,omitzero"`
	TitleSearchSkipped bool                    `json:"titleSearchSkipped,omitzero"`
	SourcesAttempted   []string                `json:"sourcesAttempted"`
	Warnings           []string                `json:"warnings,omitzero"`
	Candidates         []MetadataCandidateView `json:"candidates"`
	ScholarFallback    *ScholarFallbackHint    `json:"scholarFallback,omitzero"`
}

// MetadataApplyIn applies a candidate or per-field enrichment patch to a paper
// while recording per-field provenance in field_sources (B-03) and syncing FTS,
// abstract chunks, background jobs, and idempotency in one transaction (E-05).
type MetadataApplyIn struct {
	op.WriteMeta
	Selector            op.Selector           `json:"selector" jsonschema:"Target visible paper selector"`
	CandidateToken      string                `json:"candidateToken,omitzero" jsonschema:"Server-issued candidate token returned by metadata.candidates"`
	Source              string                `json:"source,omitzero" jsonschema:"Fallback enrichment source name (cannot be 'user')"`
	Candidate           MetadataCandidateView `json:"candidate" jsonschema:"Candidate metadata payload to apply"`
	FieldSources        map[string]string     `json:"fieldSources,omitzero" jsonschema:"Optional per-field provenance overrides (keyed by SQL column name)"`
	ResetExternalFields bool                  `json:"resetExternalFields,omitzero" jsonschema:"Clear existing non-user metadata fields prior to applying candidate"`
	Status              string                `json:"status,omitzero" jsonschema:"Target status (defaults to 'ok')"`
}

// MetadataApplyOut summarizes the updated paper and queued follow-up jobs.
type MetadataApplyOut struct {
	Paper      PaperGetOut `json:"paper"`
	QueuedJobs []model.Job `json:"queuedJobs,omitzero"`
}

// RegisterMetadata registers metadata.* operations on r.
func RegisterMetadata(r *op.Registry, deps MetadataDeps) error {
	cache := newCandidateTokenCache()
	if err := op.Register(r, op.Spec{
		Name:        "metadata.candidates",
		Description: "Query configured metadata sources for interactive candidate selection, gated on privacy rules and bound to paperRevision.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect:         op.EffectNetwork,
		LongRunning:    true,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in MetadataCandidatesIn) (MetadataCandidatesOut, error) {
		return handleMetadataCandidates(ctx, deps, cache, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:        "metadata.apply",
		Description: "Apply a selected metadata candidate while respecting 'user' locks, recording per-field provenance (B-03), and atomically committing chunks and jobs (E-05).",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:                  op.EffectWrite,
		RequiresDesktopRevision: true,
		RequiredScopes:          []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in MetadataApplyIn) (MetadataApplyOut, error) {
		return handleMetadataApply(ctx, deps, cache, caller, in)
	})
}

func handleMetadataCandidates(ctx context.Context, deps MetadataDeps, cache *candidateTokenCache, caller op.Caller, in MetadataCandidatesIn) (MetadataCandidatesOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return MetadataCandidatesOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	kind, val, err := in.Selector.Validate()
	if err != nil {
		return MetadataCandidatesOut{}, err
	}
	rec, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (paperRecord, error) {
		pid, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), false)
		if err != nil {
			return paperRecord{}, err
		}
		rec, err := loadPaperRecordInTx(ctx, tx, pid)
		if err != nil {
			return paperRecord{}, mapDomainError(err)
		}
		return rec, nil
	})
	if err != nil {
		return MetadataCandidatesOut{}, err
	}

	out := MetadataCandidatesOut{
		PaperID:          rec.paper.ID,
		PaperRevision:    rec.revision,
		SourcesAttempted: []string{},
		Candidates:       []MetadataCandidateView{},
	}

	if rec.paper.Private {
		out.BlockedReason = "private paper cannot send external metadata queries"
		return out, nil
	}

	manualDOI := strings.TrimSpace(in.DOI)
	manualArXiv := strings.TrimSpace(in.ArXivID)
	manualTitle := strings.TrimSpace(in.QueryTitle)
	hasManualID := manualDOI != "" || manualArXiv != ""
	hasManualOverride := hasManualID || manualTitle != ""

	var overrideDOI, overrideArXiv string
	if manualDOI != "" {
		norm, ok := ident.NormalizeDOI(manualDOI)
		if !ok {
			return MetadataCandidatesOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid doi %q", in.DOI))
		}
		overrideDOI = norm
	}
	if manualArXiv != "" {
		norm, _, ok := ident.NormalizeArXiv(manualArXiv)
		if !ok {
			return MetadataCandidatesOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid arxivId %q", in.ArXivID))
		}
		overrideArXiv = norm
	}

	issueCandidateTokens := func(items []candidateWithEvidence) []MetadataCandidateView {
		views := make([]MetadataCandidateView, 0, len(items))
		now := deps.nowFunc()()
		for _, c := range items {
			v := c.view
			if tok, err := cache.put(rec.paper.ID, rec.revision, v, c.oaEvidence, now); err == nil {
				v.CandidateToken = tok
			}
			views = append(views, v)
		}
		return views
	}

	idErr := deps.checkPrivacy(privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier, PaperID: rec.paper.ID, Private: rec.paper.Private}, nil)
	titleErr := deps.checkPrivacy(privacy.RequestMeta{Kind: privacy.KindScrapeTitle, PaperID: rec.paper.ID, Private: rec.paper.Private}, nil)
	allowID := idErr == nil
	allowTitle := titleErr == nil
	if hasManualID && manualTitle == "" {
		// Manual identifier lookup must not leak title searches for an unrelated draft title.
		allowTitle = false
	}
	if !allowID && !allowTitle {
		out.BlockedReason = idErr.Error()
		if !hasManualOverride {
			if persisted := persistedCandidatesFromExtra(rec.paper.Extra); len(persisted) > 0 {
				out.Candidates = issueCandidateTokens(persisted)
			}
		}
		return out, nil
	}
	if !allowTitle && !(hasManualID && manualTitle == "") {
		out.TitleSearchSkipped = true
	}

	if deps.Scrapers == nil {
		if !hasManualOverride {
			if persisted := persistedCandidatesFromExtra(rec.paper.Extra); len(persisted) > 0 {
				out.Candidates = issueCandidateTokens(persisted)
			}
		}
		return out, nil
	}
	scrapers := deps.Scrapers(ctx)
	draft := scrape.Draft{
		PaperID: rec.paper.ID,
		Private: rec.paper.Private,
	}
	idFromIdentify := false
	if !hasManualOverride {
		draft.DOI = rec.paper.DOI
		draft.ArXivID = rec.paper.ArXivID
		draft.Title = rec.paper.Title
		if (draft.DOI != "" && rec.paper.FieldSources["doi"] == scrape.SourceIdentify) ||
			(draft.ArXivID != "" && rec.paper.FieldSources["arxiv_id"] == scrape.SourceIdentify) {
			idFromIdentify = true
		}
	}
	if rec.paper.Year != nil {
		draft.Year = *rec.paper.Year
	}
	for _, cr := range rec.paper.Creators {
		if cr.Family != "" {
			draft.Authors = append(draft.Authors, cr.Family)
		} else if cr.Literal != "" {
			draft.Authors = append(draft.Authors, cr.Literal)
		}
	}
	if rawID, ok := rec.paper.Extra["identify"]; ok {
		if b, mErr := json.Marshal(rawID); mErr == nil {
			var idRes scrape.IdentifyResult
			if uErr := json.Unmarshal(b, &idRes); uErr == nil {
				draft.HasPDF = true
				draft.FirstPageText = idRes.FirstPageText
				if !hasManualOverride {
					if draft.DOI == "" {
						if pDOI := idRes.PrimaryDOI(); pDOI != "" {
							draft.DOI = pDOI
							idFromIdentify = true
						}
					}
					if draft.ArXivID == "" {
						if pArXiv := idRes.PrimaryArXiv(); pArXiv != "" {
							draft.ArXivID = pArXiv
							idFromIdentify = true
						}
					}
					if draft.Title == "" {
						draft.Title = idRes.BestTitle()
					}
				}
			}
		}
	}
	if hasManualID {
		draft.DOI = overrideDOI
		draft.ArXivID = overrideArXiv
		idFromIdentify = false
	}
	if manualTitle != "" {
		draft.Title = manualTitle
	}
	scoreTitle := draft.Title
	if hasManualID && manualTitle == "" {
		scoreTitle = ""
	}

	var (
		mu         sync.Mutex
		wg         sync.WaitGroup
		candidates []candidateWithEvidence
		attempted  = map[string]bool{}
		warnings   []string
	)
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	for _, sc := range scrapers {
		s := sc
		if s.Sends() == scrape.QueryIdentifier && !allowID {
			continue
		}
		if s.Sends() == scrape.QueryTitle && !allowTitle {
			continue
		}
		if !s.Applies(draft) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			mu.Lock()
			attempted[s.Name()] = true
			mu.Unlock()

			var patches []scrape.Patch
			var err error
			if cs, ok := s.(scrape.CandidateScraper); ok {
				patches, err = cs.ScrapeCandidates(queryCtx, draft)
			} else {
				var p scrape.Patch
				p, err = s.Scrape(queryCtx, draft)
				if err == nil {
					patches = []scrape.Patch{p}
				}
			}
			if err != nil {
				if !errorsIsBenignScrape(err) {
					mu.Lock()
					warnings = append(warnings, fmt.Sprintf("%s: %v", s.Name(), err))
					mu.Unlock()
				}
				return
			}
			var local []candidateWithEvidence
			for _, patch := range patches {
				if strings.TrimSpace(patch.Title) == "" {
					continue
				}
				if s.Sends() == scrape.QueryIdentifier && idFromIdentify {
					// spec.md §6.2: never resurrect unverified page-1 citation identifiers.
					if _, matched := scrape.TitleMatchesFirstPage(patch.Title, draft.Title, draft.FirstPageText, 0); !matched {
						continue
					}
				}
				sim := 0.0
				if strings.TrimSpace(scoreTitle) != "" {
					sim = scrape.TitleSimilarity(patch.Title, scoreTitle)
				}
				creators := make([]CreatorInput, 0, len(patch.Creators))
				for _, cr := range patch.Creators {
					creators = append(creators, CreatorInput{
						Family:  cr.Family,
						Given:   cr.Given,
						Literal: cr.Literal,
						ORCID:   cr.ORCID,
						Role:    cr.Role,
					})
				}
				src := strings.TrimSpace(patch.Source)
				if src == "" {
					src = s.Name()
				}
				fs := maps.Clone(patch.FieldSources)
				var oaEv *model.OpenAccessEvidence
				oaURL := ""
				if ev, ok := model.VerifiedExtraOpenAccessEvidence(patch.OpenAccessPDFURL, patch.Extra, patch.OpenAccessEvidence); ok {
					oaURL = ev.URL
					oaEv = &ev
				}
				view := MetadataCandidateView{
					Source:             src,
					QueryKind:          string(s.Sends()),
					Type:               patch.Type,
					Title:              patch.Title,
					Abstract:           patch.Abstract,
					Year:               patch.Year,
					Date:               patch.Date,
					Venue:              patch.Venue,
					VenueShort:         patch.VenueShort,
					Volume:             patch.Volume,
					Issue:              patch.Issue,
					Pages:              patch.Pages,
					Publisher:          patch.Publisher,
					DOI:                patch.DOI,
					ArXivID:            patch.ArXivID,
					PMID:               patch.PMID,
					URL:                patch.URL,
					Language:           patch.Language,
					Creators:           creators,
					FieldSources:       fs,
					OpenAccessPDFURL:   oaURL,
					OpenAccessEvidence: oaEv,
					Similarity:         sim,
				}
				local = append(local, candidateWithEvidence{
					view:       view,
					oaEvidence: oaEv,
				})
			}
			if len(local) > 0 {
				mu.Lock()
				candidates = append(candidates, local...)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	for name := range attempted {
		out.SourcesAttempted = append(out.SourcesAttempted, name)
	}
	sort.Strings(out.SourcesAttempted)
	out.Warnings = warnings
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].view.Similarity != candidates[j].view.Similarity {
			return candidates[i].view.Similarity > candidates[j].view.Similarity
		}
		if candidates[i].view.QueryKind != candidates[j].view.QueryKind {
			return candidates[i].view.QueryKind == string(scrape.QueryIdentifier)
		}
		return candidates[i].view.Title < candidates[j].view.Title
	})
	if len(candidates) == 0 && !hasManualOverride {
		candidates = persistedCandidatesFromExtra(rec.paper.Extra)
	}
	out.Candidates = issueCandidateTokens(candidates)
	if len(out.Candidates) == 0 && deps.Privacy != nil && allowTitle && !rec.paper.Private && strings.TrimSpace(draft.Title) != "" {
		out.ScholarFallback = &ScholarFallbackHint{
			Available:     true,
			Title:         draft.Title,
			Disclosure:    scrape.ScholarDisclosure(),
			DisclosureKey: scrape.ScholarDisclosureKey,
		}
	}
	return out, nil
}

func persistedCandidatesFromExtra(extra map[string]any) []candidateWithEvidence {
	if extra == nil {
		return nil
	}
	raw, ok := extra["needs_review_candidates"]
	if !ok || raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var recs []MetadataCandidateView
	if err := json.Unmarshal(encoded, &recs); err != nil {
		return nil
	}
	out := make([]candidateWithEvidence, 0, len(recs))
	for _, r := range recs {
		if strings.TrimSpace(r.Title) == "" {
			continue
		}
		var oaEv *model.OpenAccessEvidence
		oaURL := ""
		if ev, ok := model.IsVerifiedOpenAccessEvidence(r.OpenAccessPDFURL, r.OpenAccessEvidence); ok {
			oaURL = ev.URL
			oaEv = &ev
		}
		r.OpenAccessPDFURL = oaURL
		r.OpenAccessEvidence = oaEv
		r.CandidateToken = ""
		out = append(out, candidateWithEvidence{
			view:       r,
			oaEvidence: oaEv,
		})
	}
	return out
}

type candidateWithEvidence struct {
	view       MetadataCandidateView
	oaEvidence *model.OpenAccessEvidence
}

func errorsIsBenignScrape(err error) bool {
	return errors.Is(err, scrape.ErrNotFound) ||
		errors.Is(err, scrape.ErrSourceDisabled) ||
		errors.Is(err, scrape.ErrInvalidInput)
}

func handleMetadataApply(ctx context.Context, deps MetadataDeps, cache *candidateTokenCache, caller op.Caller, in MetadataApplyIn) (MetadataApplyOut, error) {
	if deps.Papers == nil {
		return MetadataApplyOut{}, errs.New(errs.CodeUnavailable, "library store is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	kind, val, err := in.Selector.Validate()
	if err != nil {
		return MetadataApplyOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}

	candToken := strings.TrimSpace(in.CandidateToken)
	if candToken == "" {
		candToken = strings.TrimSpace(in.Candidate.CandidateToken)
	}
	cached, ok := cache.lookup(candToken, deps.nowFunc()())
	if !ok {
		return MetadataApplyOut{}, errs.New(errs.CodeInvalidArgument, "valid candidateToken from metadata.candidates is required").WithCommitState(errs.CommitNotCommitted)
	}
	if reqOA := strings.TrimSpace(in.Candidate.OpenAccessPDFURL); reqOA != "" && reqOA != cached.candidate.OpenAccessPDFURL {
		return MetadataApplyOut{}, errs.New(errs.CodePolicyDenied, "openAccessPdfUrl must match verified server candidate").WithCommitState(errs.CommitNotCommitted)
	}
	cand := in.Candidate
	if strings.TrimSpace(cand.Title) == "" && strings.TrimSpace(cand.DOI) == "" && strings.TrimSpace(cand.ArXivID) == "" {
		cand = cached.candidate
	}
	cand.OpenAccessPDFURL = cached.candidate.OpenAccessPDFURL
	cand.CandidateToken = candToken

	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = strings.TrimSpace(cand.Source)
	}
	if source == "" {
		source = strings.TrimSpace(cached.candidate.Source)
	}
	if source == "" {
		source = "scrape"
	}
	if strings.EqualFold(source, "user") {
		return MetadataApplyOut{}, errs.New(errs.CodeInvalidArgument, "enrichment source cannot be 'user'").WithCommitState(errs.CommitNotCommitted)
	}

	targetStatus := strings.TrimSpace(in.Status)
	if targetStatus == "" {
		targetStatus = model.StatusOK
	}

	// Merge candidate FieldSources with explicit top-level FieldSources overrides (B-03).
	fieldSources := make(map[string]string)
	for k, v := range cand.FieldSources {
		if strings.TrimSpace(v) != "" && !strings.EqualFold(strings.TrimSpace(v), "user") {
			fieldSources[k] = strings.TrimSpace(v)
		}
	}
	for k, v := range in.FieldSources {
		if strings.TrimSpace(v) != "" && !strings.EqualFold(strings.TrimSpace(v), "user") {
			fieldSources[k] = strings.TrimSpace(v)
		}
	}

	type applyRef struct {
		PaperID    string      `json:"paperId"`
		QueuedJobs []model.Job `json:"queuedJobs,omitzero"`
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	var removedAbstractIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "metadata.apply", in.RequestID, hashIn,
		func(tx *sql.Tx) (applyRef, error) {
			paperID, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), false)
			if err != nil {
				return applyRef{}, err
			}
			if cached.paperID != paperID {
				return applyRef{}, errs.New(errs.CodeInvalidArgument, "candidateToken does not belong to target paper").WithCommitState(errs.CommitNotCommitted)
			}
			rec, err := loadPaperRecordInTx(ctx, tx, paperID)
			if err != nil {
				return applyRef{}, mapDomainError(err)
			}
			if cached.paperRevision != rec.revision {
				return applyRef{}, errs.New(errs.CodePlanChanged, "paper changed since metadata candidates were fetched").WithCommitState(errs.CommitNotCommitted)
			}
			if err := op.CheckRevision(in.ExpectedRevision, rec.revision); err != nil {
				return applyRef{}, err
			}

			extraPatch := map[string]any{}
			verifiedOAURL := ""
			if cached.candidate.OpenAccessPDFURL != "" && cached.oaEvidence != nil {
				verifiedOAURL = cached.candidate.OpenAccessPDFURL
				extraPatch[model.ExtraKeyOpenAccessPDFURL] = verifiedOAURL
				extraPatch[model.ExtraKeyOpenAccessEvidence] = *cached.oaEvidence
			}
			if targetStatus == model.StatusOK && rec.paper.Extra != nil {
				if _, hasReason := rec.paper.Extra["needs_review_reason"]; hasReason {
					extraPatch["needs_review_reason"] = ""
				}
				if _, hasCands := rec.paper.Extra["needs_review_candidates"]; hasCands {
					extraPatch["needs_review_candidates"] = []any{}
				}
			}

			patch := library.EnrichmentPatch{
				Status:              &targetStatus,
				Year:                cand.Year,
				Extra:               extraPatch,
				FieldSources:        fieldSources,
				ResetExternalFields: in.ResetExternalFields,
			}
			setIfNonEmpty := func(val string, dst **string) {
				if v := strings.TrimSpace(val); v != "" {
					*dst = &v
				}
			}
			setIfNonEmpty(cand.Type, &patch.Type)
			setIfNonEmpty(cand.Title, &patch.Title)
			setIfNonEmpty(cand.Abstract, &patch.Abstract)
			setIfNonEmpty(cand.Date, &patch.Date)
			setIfNonEmpty(cand.Venue, &patch.Venue)
			setIfNonEmpty(cand.VenueShort, &patch.VenueShort)
			setIfNonEmpty(cand.Volume, &patch.Volume)
			setIfNonEmpty(cand.Issue, &patch.Issue)
			setIfNonEmpty(cand.Pages, &patch.Pages)
			setIfNonEmpty(cand.Publisher, &patch.Publisher)
			setIfNonEmpty(cand.DOI, &patch.DOI)
			setIfNonEmpty(cand.ArXivID, &patch.ArXivID)
			setIfNonEmpty(cand.PMID, &patch.PMID)
			setIfNonEmpty(cand.URL, &patch.URL)
			setIfNonEmpty(cand.Language, &patch.Language)
			if len(cand.Creators) > 0 {
				crs := creatorsFromInputs(cand.Creators)
				patch.Creators = &crs
			}

			updated, err := deps.Papers.ApplyEnrichmentTx(ctx, tx, paperID, source, patch)
			if err != nil {
				return applyRef{}, mapDomainError(err)
			}

			if strings.TrimSpace(updated.Abstract) != "" || patch.Abstract != nil {
				beforeIDs, _ := collectChunkIDsWhereTx(ctx, tx, `paper_id = ? AND kind = ?`, updated.ID, chunk.KindAbstract)
				if _, err := chunk.ReplacePaperAbstractTx(ctx, tx, updated.ID, updated.Abstract, chunk.Options{}); err != nil {
					return applyRef{}, errs.Wrap(errs.CodeInternal, "replace abstract chunks", err)
				}
				removedAbstractIDs = beforeIDs
			}

			var jobs []model.Job
			if j, ok, err := deps.enqueueEmbedTx(ctx, tx, updated.ID); err != nil {
				return applyRef{}, err
			} else if ok {
				jobs = append(jobs, j)
			}

			if err := deps.enqueueRematchRefsTx(ctx, tx); err != nil {
				return applyRef{}, err
			}

			if !updated.Private {
				if fetchEv, hasOA := model.VerifiedPaperOpenAccessEvidence(updated); hasOA {
					var hasMain int
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM attachments WHERE paper_id = ? AND role = 'main')`, updated.ID).Scan(&hasMain); err != nil {
						return applyRef{}, errs.Wrap(errs.CodeInternal, "check main attachment", err)
					}
					if hasMain == 0 {
						if targetURL, pErr := url.Parse(fetchEv.URL); pErr == nil && deps.checkPrivacy(privacy.RequestMeta{
							Kind:    privacy.KindFetchPDF,
							PaperID: updated.ID,
							Private: updated.Private,
							Source:  fetchEv.Source,
						}, targetURL) == nil {
							fetchPayload, _ := json.Marshal(struct {
								PaperID string `json:"paper_id"`
								ArXivID string `json:"arxiv_id,omitempty"`
								OAURL   string `json:"open_access_pdf_url,omitempty"`
							}{
								PaperID: updated.ID,
								ArXivID: updated.ArXivID,
								OAURL:   verifiedOAURL,
							})
							if j, ok, err := deps.enqueueTx(ctx, tx, TxEnqueueRequest{
								Kind:      model.JobFetchPDF,
								PaperID:   updated.ID,
								Payload:   fetchPayload,
								DedupeKey: fmt.Sprintf("%s:%s:apply", model.JobFetchPDF, updated.ID),
							}); err != nil {
								return applyRef{}, err
							} else if ok && j.ID != "" {
								jobs = append(jobs, j)
							}
						}
					}
				}
			}

			return applyRef{PaperID: updated.ID, QueuedJobs: jobs}, nil
		},
		func(ctx context.Context, ref applyRef, replayed bool) (MetadataApplyOut, error) {
			if !replayed {
				deps.deleteVectors(removedAbstractIDs)
				deps.publishPaper(ref.PaperID)
				if len(ref.QueuedJobs) > 0 {
					jids := make([]string, 0, len(ref.QueuedJobs))
					for _, j := range ref.QueuedJobs {
						jids = append(jids, j.ID)
					}
					deps.publishJob(jids...)
				}
			}
			paper, err := loadPaperGetOutInReadTx(ctx, deps.DB, deps.libraryDir(ctx), caller, ref.PaperID, false)
			if err != nil {
				return MetadataApplyOut{}, err
			}
			return MetadataApplyOut{
				Paper:      paper,
				QueuedJobs: ref.QueuedJobs,
			}, nil
		},
	)
}
