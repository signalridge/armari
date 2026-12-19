package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/sched"
)

func (d Deps) runIdentifyStage(ctx context.Context, job *river.Job[IdentifyJobArgs]) error {
	args := job.Args
	if args.PaperID == "" {
		return sched.PermanentError(errors.New("identify: paper_id is required"))
	}
	paper, err := d.Library.GetPaper(ctx, args.PaperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, args.PaperID, nil))
		}
		return sched.TransientError(err)
	}

	var (
		hasIdentified bool
		pdfPageCount  *int
		pdfHasText    bool
		enrichPatch   library.EnrichmentPatch
	)
	att, absPath, err := d.resolvePaperPDF(ctx, paper, args.AttachmentID)
	if err == nil && absPath != "" {
		origFilename := strings.TrimSpace(args.Filename)
		if origFilename == "" && att != nil {
			origFilename = filepath.Base(att.Path)
		}
		idRes, idErr := scrape.Identify(ctx, d.IdlePDFium, absPath, scrape.IdentifyOptions{Filename: origFilename, HeaderParser: d.grobidHeaderParser(ctx, paper)})
		if idErr != nil {
			if ctx.Err() != nil {
				return sched.TransientError(ctx.Err())
			}
			if errors.Is(idErr, scrape.ErrIdlePDFiumClosed) {
				return sched.TransientError(idErr)
			}
			d.logger().Warn("identify: pdf extraction failed; continuing to scrape", "paper_id", paper.ID, "error", idErr)
		} else {
			hasIdentified = true
			if idRes.PageCount > 0 {
				v := idRes.PageCount
				pdfPageCount = &v
			}
			pdfHasText = idRes.HasTextLayer
			enrichPatch = buildIdentifyEnrichmentPatch(paper, idRes)
		}
	}

	// Persist identify metadata and enqueue downstream stages atomically inside the fenced tx (C8, spec.md §8.1).
	var runTag string
	if args.Force {
		runTag = fmt.Sprintf("identify:%d", job.ID)
	}
	err = CompleteTx(ctx, d.Sched, job, paper.ID, func(tx *sql.Tx) error {
		if hasIdentified {
			if err := files.UpdatePDFMetaTx(ctx, tx, att.ID, pdfPageCount, &pdfHasText); err != nil {
				return fmt.Errorf("identify: update pdf meta: %w", err)
			}
			if _, err := d.Library.ApplyEnrichmentTx(ctx, tx, paper.ID, "identify", enrichPatch); err != nil {
				if errors.Is(err, library.ErrNotFound) {
					return nil
				}
				return fmt.Errorf("identify: apply enrichment: %w", err)
			}
		}
		scrapeArgs := ScrapeJobArgs{
			PaperID:      paper.ID,
			AttachmentID: args.AttachmentID,
			Force:        args.Force,
			RunTag:       runTag,
		}
		if _, err := d.Sched.InsertTx(ctx, tx, scrapeArgs, sched.JobMeta{
			PaperID:   paper.ID,
			DocKey:    scrapeArgs.GetDocKey(),
			DedupeKey: sched.DedupeKey(KindScrape, paper.ID, "from-identify", runTag),
			Priority:  job.Priority,
		}, nil); err != nil && !errors.Is(err, sched.ErrCanceled) {
			return fmt.Errorf("identify: enqueue scrape: %w", err)
		}
		if att != nil {
			if err := d.enqueueExternalParsersTx(ctx, tx, paper.ID, att.ID, att.SHA256, job.Priority); err != nil {
				return fmt.Errorf("identify: enqueue external parsers: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return WrapStageWriteErr(err)
	}
	return nil
}

func (d Deps) enqueueExternalParsersTx(ctx context.Context, tx *sql.Tx, paperID, attachmentID, sha string, priority int) error {
	if d.Sched == nil {
		return nil
	}
	if st, ok := d.ServiceMgr.Status(parse.ServiceGROBID); ok && st.Enabled {
		gArgs := ParseGROBIDJobArgs{
			PaperID:          paperID,
			AttachmentID:     attachmentID,
			AttachmentSHA256: sha,
			Parser:           "grobid",
		}
		if _, err := d.Sched.InsertTx(ctx, tx, gArgs, sched.JobMeta{
			PaperID:   paperID,
			DocKey:    gArgs.GetDocKey(),
			DedupeKey: sched.DedupeKey(KindParseGROBID, attachmentID, sha),
			Priority:  priority,
		}, d.JobLaneOpts(KindParseGROBID)); err != nil && !errors.Is(err, sched.ErrCanceled) {
			return fmt.Errorf("enqueue grobid job: %w", err)
		}
	}
	docEnabled := false
	if st, ok := d.ServiceMgr.Status(parse.ServiceDocling); ok && st.Enabled {
		docEnabled = true
	}
	if st, ok := d.ServiceMgr.Status(parse.ServiceMinerU); ok && st.Enabled {
		docEnabled = true
	}
	if st, ok := d.ServiceMgr.Status(parse.ServicePaddleOCR); ok && st.Enabled {
		docEnabled = true
	}
	if docEnabled {
		lArgs := ParseLayoutJobArgs{
			PaperID:          paperID,
			AttachmentID:     attachmentID,
			AttachmentSHA256: sha,
			Parser:           "layout",
		}
		if _, err := d.Sched.InsertTx(ctx, tx, lArgs, sched.JobMeta{
			PaperID:   paperID,
			DocKey:    lArgs.GetDocKey(),
			DedupeKey: sched.DedupeKey(KindParseLayout, attachmentID, sha),
			Priority:  priority,
		}, d.JobLaneOpts(KindParseLayout)); err != nil && !errors.Is(err, sched.ErrCanceled) {
			return fmt.Errorf("enqueue layout job: %w", err)
		}
	}
	return nil
}

func (d Deps) runScrapeStage(ctx context.Context, job *river.Job[ScrapeJobArgs]) error {
	args := job.Args
	if args.PaperID == "" {
		return sched.PermanentError(errors.New("scrape: paper_id is required"))
	}
	scrapers := filterScrapersBySource(d.Host.BuildScrapers(ctx), args.Sources)
	if len(args.Sources) > 0 && len(scrapers) == 0 {
		return sched.PermanentError(fmt.Errorf("scrape: no scrapers match requested sources %v", args.Sources))
	}
	outcome, patches, att, handled, err := d.scrapeOnePaper(ctx, args.PaperID, args.AttachmentID, job.ID, job.Attempt, job.Priority, scrapers)
	if err != nil {
		return err
	}
	if !handled {
		return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, args.PaperID, nil))
	}
	var runTag string
	if args.Force {
		runTag = fmt.Sprintf("scrape:%d", job.ID)
	}
	applier := &libraryPatchApplier{lib: d.Library, db: d.DB}
	embedModelID := d.Host.EmbedModelID()
	embedPrio := d.Host.BackgroundEmbedPriority()
	if job.Priority <= sched.PriorityInteractive {
		embedPrio = sched.PriorityInteractive
	}
	var dupNotifyIDs []string
	var delta VecDelta
	err = CompleteTx(ctx, d.Sched, job, args.PaperID, func(tx *sql.Tx) error {
		var preStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM papers WHERE id = ?`, args.PaperID).Scan(&preStatus); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("scrape: read pre-commit status for %s: %w", args.PaperID, err)
		}
		wasDraft := preStatus == model.StatusDraft

		var needsEmbed bool
		for _, cp := range patches {
			eff, err := applier.ApplyPatchTx(ctx, tx, cp.paperID, cp.patch, &delta)
			if err != nil {
				return err
			}
			if eff.AbstractReplaced || eff.TitleChanged {
				needsEmbed = true
			}
		}

		dupRes, notifyIDs, err := library.ResolveDuplicateDraftTx(ctx, tx, time.Now().UnixMilli(), args.PaperID, wasDraft)
		if err != nil && !errors.Is(err, library.ErrNotFound) {
			return fmt.Errorf("scrape: resolve duplicate draft %s: %w", args.PaperID, err)
		}
		dupNotifyIDs = notifyIDs
		if dupRes.RemovedDraftSeq > 0 {
			delta.AddRemoved(dupRes.RemovedDraftSeq)
		}

		if d.Sched != nil && isSemanticEnabledTx(ctx, tx) {
			if dupRes.AutoMerged {
				if err := d.Host.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{
					PaperID: dupRes.KeptPaperID,
					ModelID: embedModelID,
				}, embedPrio); err != nil && !errors.Is(err, sched.ErrCanceled) {
					return fmt.Errorf("scrape: enqueue embed for kept paper %s: %w", dupRes.KeptPaperID, err)
				}
			} else if needsEmbed {
				if err := d.Host.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{
					PaperID: args.PaperID,
					ModelID: embedModelID,
				}, embedPrio); err != nil && !errors.Is(err, sched.ErrCanceled) {
					return fmt.Errorf("scrape: enqueue embed for %s: %w", args.PaperID, err)
				}
			}
		}

		if !dupRes.AutoMerged && att == nil && (hasVerifiedPatchOA(outcome.Patch) || outcome.Patch.ArXivID != "") {
			fetchArgs := FetchPDFJobArgs{
				PaperID: args.PaperID,
				ArXivID: outcome.Patch.ArXivID,
				Force:   args.Force,
				RunTag:  runTag,
			}
			if _, err := d.Sched.InsertTx(ctx, tx, fetchArgs, sched.JobMeta{
				PaperID:   args.PaperID,
				DocKey:    fetchArgs.GetDocKey(),
				DedupeKey: sched.DedupeKey(KindFetchPDF, args.PaperID, "from-scrape", runTag),
				Priority:  job.Priority,
			}, nil); err != nil && !errors.Is(err, sched.ErrCanceled) {
				return fmt.Errorf("scrape: enqueue fetch_pdf: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return WrapStageWriteErr(err)
	}
	delta.Apply(d.Host.VecIndex())
	if len(dupNotifyIDs) > 0 {
		if n := d.Host.Notifier(); n != nil {
			n.PapersChanged(dupNotifyIDs)
		}
	}
	return nil
}

type collectedScrapePatch struct {
	paperID string
	patch   scrape.Patch
}

type collectingPatchApplier struct {
	patches []collectedScrapePatch
}

func (a *collectingPatchApplier) ApplyPatch(_ context.Context, paperID string, patch scrape.Patch) error {
	a.patches = append(a.patches, collectedScrapePatch{paperID: paperID, patch: patch})
	return nil
}

func filterScrapersBySource(scrapers []scrape.Scraper, requested []string) []scrape.Scraper {
	if len(requested) == 0 {
		return scrapers
	}
	allowed := make(map[string]bool, len(requested))
	for _, s := range requested {
		if trimmed := strings.ToLower(strings.TrimSpace(s)); trimmed != "" {
			allowed[trimmed] = true
		}
	}
	if len(allowed) == 0 {
		return scrapers
	}
	filtered := make([]scrape.Scraper, 0, len(scrapers))
	for _, sc := range scrapers {
		if sc != nil && allowed[strings.ToLower(sc.Name())] {
			filtered = append(filtered, sc)
		}
	}
	return filtered
}

func (d Deps) scrapeOnePaper(
	ctx context.Context,
	paperID, attachmentID string,
	jobID int64,
	attempt, priority int,
	scrapers []scrape.Scraper,
) (scrape.ScrapeOutcome, []collectedScrapePatch, *model.Attachment, bool, error) {
	paper, err := d.Library.GetPaper(ctx, paperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return scrape.ScrapeOutcome{}, nil, nil, false, nil
		}
		return scrape.ScrapeOutcome{}, nil, nil, false, sched.TransientError(err)
	}
	if paper.Private {
		return scrape.ScrapeOutcome{}, nil, nil, false, sched.SkipError("private paper cannot trigger external scrape")
	}
	idErr := d.Privacy.Check(privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		PaperID: paper.ID,
		Private: paper.Private,
	}, nil)
	titleErr := d.Privacy.Check(privacy.RequestMeta{
		Kind:    privacy.KindScrapeTitle,
		PaperID: paper.ID,
		Private: paper.Private,
	}, nil)
	if idErr != nil && titleErr != nil {
		return scrape.ScrapeOutcome{}, nil, nil, false, sched.SkipError(idErr.Error())
	}

	jobIDStr := strconv.FormatInt(jobID, 10)
	priorState, skipSources := loadScrapeRetryState(paper.Extra, jobIDStr, attempt)

	collector := &collectingPatchApplier{}
	orch := scrape.NewOrchestrator(scrape.OrchestratorConfig{
		Privacy:               d.Privacy,
		Scrapers:              scrapers,
		Applier:               collector,
		SkipSources:           skipSources,
		DeferApplyOnTransient: true,
	})

	att, absPath, attErr := d.resolvePaperPDF(ctx, paper, attachmentID)
	var idRes scrape.IdentifyResult
	hasIdentified := false
	if attErr == nil && att != nil && absPath != "" {
		if rawID, ok := paper.Extra["identify"]; ok {
			if b, mErr := json.Marshal(rawID); mErr == nil {
				if uErr := json.Unmarshal(b, &idRes); uErr == nil {
					hasIdentified = true
				}
			}
		}
		if !hasIdentified {
			var idErr error
			idRes, idErr = scrape.Identify(ctx, d.IdlePDFium, absPath, scrape.IdentifyOptions{Filename: filepath.Base(att.Path), HeaderParser: d.grobidHeaderParser(ctx, paper)})
			if idErr != nil {
				return scrape.ScrapeOutcome{}, nil, nil, false, mapScrapeError(idErr)
			}
			hasIdentified = true
		}
	}

	releasePool, poolErr := d.acquirePool(ctx, "scrape", priority)
	if poolErr != nil {
		var pausedErr *sched.PoolPausedError
		if errors.As(poolErr, &pausedErr) {
			return scrape.ScrapeOutcome{}, nil, nil, false, sched.DeferError(pausedErr.RetryAfter, pausedErr)
		}
		return scrape.ScrapeOutcome{}, nil, nil, false, sched.TransientError(poolErr)
	}

	var (
		outcome scrape.ScrapeOutcome
		runErr  error
	)
	if hasIdentified {
		outcome, runErr = orch.ScrapeIdentified(ctx, idRes, &paper)
	} else {
		var authors []string
		for _, cr := range paper.Creators {
			if cr.Family != "" {
				authors = append(authors, cr.Family)
			} else if cr.Literal != "" {
				authors = append(authors, cr.Literal)
			}
		}
		year := 0
		if paper.Year != nil {
			year = *paper.Year
		}
		draft := scrape.Draft{
			PaperID: paper.ID,
			Private: paper.Private,
			HasPDF:  false,
			DOI:     paper.DOI,
			ArXivID: paper.ArXivID,
			Title:   paper.Title,
			Authors: authors,
			Year:    year,
		}
		outcome, runErr = orch.ScrapeDraft(ctx, draft, &paper)
	}

	if runErr != nil {
		var se *scrape.ScrapeError
		if errors.As(runErr, &se) && se.Code == 429 && d.Sched != nil {
			delay := se.RetryAfter
			if delay <= 0 {
				delay = sched.DefaultProviderPause
			}
			d.Sched.Pool().Pause("scrape", delay)
			releasePool()
			return scrape.ScrapeOutcome{}, nil, nil, false, sched.DeferError(delay, runErr)
		}
		releasePool()
		if errors.Is(runErr, sched.ErrAttemptFenced) || errors.Is(runErr, sched.ErrCanceled) {
			return scrape.ScrapeOutcome{}, nil, nil, false, runErr
		}
		return scrape.ScrapeOutcome{}, nil, nil, false, mapScrapeError(runErr)
	}
	releasePool()

	if len(outcome.SourcesSucceeded) == 0 {
		if rateErr, retryAfter := firstRateLimitScrapeError(outcome.Errors); rateErr != nil {
			if delay := retryAfter; d.Sched != nil {
				if delay <= 0 {
					delay = sched.DefaultProviderPause
				}
				d.Sched.Pool().Pause("scrape", delay)
				return scrape.ScrapeOutcome{}, nil, nil, false, sched.DeferError(delay, rateErr)
			}
		}
		mergedOutcomes := mergeScrapeSourceOutcomes(priorState.Sources, outcome.SourceOutcomes)
		if transientErr := firstTransientScrapeError(outcome.Errors); transientErr != nil {
			if saveErr := d.saveScrapeRetryStateFenced(ctx, paper.ID, jobIDStr, mergedOutcomes); saveErr != nil {
				if errors.Is(saveErr, sched.ErrAttemptFenced) || errors.Is(saveErr, sched.ErrCanceled) {
					return scrape.ScrapeOutcome{}, nil, nil, false, saveErr
				}
				d.logger().Warn("scrape: save retry state failed", "paper_id", paper.ID, "error", saveErr)
			}
			return scrape.ScrapeOutcome{}, nil, nil, false, sched.TransientError(transientErr)
		}
		if needsUserErr := firstNeedsUserScrapeError(outcome.Errors, mergedOutcomes); needsUserErr != nil {
			if saveErr := d.saveScrapeRetryStateFenced(ctx, paper.ID, jobIDStr, mergedOutcomes); saveErr != nil {
				if errors.Is(saveErr, sched.ErrAttemptFenced) || errors.Is(saveErr, sched.ErrCanceled) {
					return scrape.ScrapeOutcome{}, nil, nil, false, saveErr
				}
				d.logger().Warn("scrape: save source outcomes failed", "paper_id", paper.ID, "error", saveErr)
			}
			return scrape.ScrapeOutcome{}, nil, nil, false, sched.NeedsUserError(needsUserErr)
		}
		if outcome.PrivacyBlocked {
			reason := "privacy policy blocked scrape"
			if outcome.PrivacyBlockError != nil {
				reason = outcome.PrivacyBlockError.Error()
			}
			return scrape.ScrapeOutcome{}, nil, nil, false, sched.SkipError(reason)
		}
		if len(outcome.Errors) > 0 && outcome.Status == model.StatusDraft {
			return scrape.ScrapeOutcome{}, nil, nil, false, sched.PermanentError(outcome.Errors[0])
		}
	}
	if outcome.Patch.ArXivID == "" && !outcome.Patch.ClearArXivID && paper.ArXivID != "" {
		outcome.Patch.ArXivID = paper.ArXivID
	}
	return outcome, collector.patches, att, true, nil
}

func mapScrapeError(err error) error {
	if errors.Is(err, privacy.ErrDenied) {
		return sched.SkipError(err.Error())
	}
	switch scrape.ErrorClass(err) {
	case model.ErrTransient:
		return sched.TransientError(err)
	case model.ErrNeedsUser:
		return sched.NeedsUserError(err)
	default:
		return sched.PermanentError(err)
	}
}

func firstRateLimitScrapeError(errs []error) (error, time.Duration) {
	for _, err := range errs {
		var se *scrape.ScrapeError
		if errors.As(err, &se) && se.Code == 429 {
			return err, se.RetryAfter
		}
	}
	return nil, 0
}

func extractVerifiedPatchOA(p scrape.Patch) (model.OpenAccessEvidence, bool) {
	return model.VerifiedExtraOpenAccessEvidence(p.OpenAccessPDFURL, p.Extra, p.OpenAccessEvidence)
}

func hasVerifiedPatchOA(p scrape.Patch) bool {
	_, ok := extractVerifiedPatchOA(p)
	return ok
}

func cloneMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

const extraKeyScrapeSourceOutcomes = "scrape_source_outcomes"

type scrapeRetryState struct {
	JobID   string                          `json:"jobId"`
	Sources map[string]scrape.SourceOutcome `json:"sources"`
}

func loadScrapeRetryState(extra map[string]any, jobID string, attempts int) (scrapeRetryState, map[string]bool) {
	empty := scrapeRetryState{
		JobID:   jobID,
		Sources: make(map[string]scrape.SourceOutcome),
	}
	if attempts <= 0 || jobID == "" || extra == nil {
		return empty, nil
	}
	raw, ok := extra[extraKeyScrapeSourceOutcomes]
	if !ok || raw == nil {
		return empty, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return empty, nil
	}
	var st scrapeRetryState
	if err := json.Unmarshal(b, &st); err != nil || st.JobID != jobID || len(st.Sources) == 0 {
		return empty, nil
	}
	skip := make(map[string]bool)
	for src, out := range st.Sources {
		if out.Status != scrape.SourceStatusTransient {
			skip[src] = true
		}
	}
	return st, skip
}

func mergeScrapeSourceOutcomes(prior, current map[string]scrape.SourceOutcome) map[string]scrape.SourceOutcome {
	out := make(map[string]scrape.SourceOutcome, len(prior)+len(current))
	for k, v := range prior {
		out[k] = v
	}
	for k, v := range current {
		out[k] = v
	}
	return out
}

func (d Deps) saveScrapeRetryStateFenced(ctx context.Context, paperID, jobID string, sources map[string]scrape.SourceOutcome) error {
	if d.Library == nil || paperID == "" || jobID == "" {
		return nil
	}
	return RunFencedPaperTx(ctx, d.Sched, paperID, func(tx *sql.Tx) error {
		_, err := d.Library.ApplyEnrichmentTx(ctx, tx, paperID, "scrape", library.EnrichmentPatch{
			Extra: map[string]any{
				extraKeyScrapeSourceOutcomes: scrapeRetryState{
					JobID:   jobID,
					Sources: sources,
				},
			},
		})
		return err
	})
}

func firstTransientScrapeError(errs []error) error {
	for _, err := range errs {
		if scrape.ErrorClass(err) == model.ErrTransient {
			return err
		}
	}
	return nil
}

func firstNeedsUserScrapeError(errs []error, outcomes map[string]scrape.SourceOutcome) error {
	for _, err := range errs {
		if scrape.ErrorClass(err) == model.ErrNeedsUser {
			return err
		}
	}
	names := make([]string, 0, len(outcomes))
	for k, o := range outcomes {
		if o.Status == scrape.SourceStatusNeedsUser {
			names = append(names, k)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	o := outcomes[names[0]]
	msg := strings.TrimSpace(o.Message)
	if msg == "" {
		msg = fmt.Sprintf("scrape[%s] requires user action", o.Source)
	}
	return errors.New(msg)
}

// layoutServices lists the layout parsers in the order the layout stage picks one.
var layoutServices = []parse.ServiceKind{parse.ServiceMinerU, parse.ServicePaddleOCR, parse.ServiceDocling}

// serviceQueue returns the lane of a parse job that goes to service: the remote
// lane when the work happens on another machine (a cloud mode, or an address
// that is not loopback), else the local one.
func (d Deps) serviceQueue(kind parse.ServiceKind) string {
	st, ok := d.ServiceMgr.Status(kind)
	if ok && st.Enabled && (st.Mode == parse.ServiceModeCloud || !st.Loopback) {
		return sched.QueueParseRemote
	}
	return sched.QueueParse
}

// layoutParseQueue returns the lane of a layout parse job. The job runs on the
// first enabled and available layout parser (the layout stage's own choice), so
// that parser decides the lane; with none available, the first enabled one.
func (d Deps) layoutParseQueue() string {
	first := parse.ServiceKind("")
	for _, kind := range layoutServices {
		st, ok := d.ServiceMgr.Status(kind)
		if !ok || !st.Enabled {
			continue
		}
		if st.Available {
			return d.serviceQueue(kind)
		}
		if first == "" {
			first = kind
		}
	}
	if first != "" {
		return d.serviceQueue(first)
	}
	return sched.QueueParse
}

// JobLaneOpts returns the insert options of a job kind that goes to a service:
// the remote lane for work that happens on another machine. The automatic
// pipeline and the manual, CLI and MCP enqueues all call it; nil means the
// kind's default lane. The lane is fixed when the job is inserted.
func (d Deps) JobLaneOpts(kind string) *river.InsertOpts {
	if d.ServiceMgr == nil {
		return nil
	}
	switch kind {
	case KindParseLayout:
		return d.laneOpts(d.layoutParseQueue())
	case KindParseGROBID:
		return d.laneOpts(d.serviceQueue(parse.ServiceGROBID))
	}
	return nil
}

// laneOpts returns insert options that move a job off its kind's default lane,
// or nil for the default one.
func (d Deps) laneOpts(queue string) *river.InsertOpts {
	if queue == sched.QueueParse {
		return nil
	}
	return &river.InsertOpts{Queue: queue}
}

// grobidHeaderParser returns the GROBID header-only hook for identify
// (spec.md §6.2 step 4), or nil when the service is not enabled, not
// available, or sending this paper is not allowed by the privacy gate. Any
// later failure degrades silently: Identify ignores header errors.
func (d Deps) grobidHeaderParser(ctx context.Context, paper model.Paper) scrape.HeaderParser {
	if d.ServiceMgr == nil {
		return nil
	}
	st, ok := d.ServiceMgr.Status(parse.ServiceGROBID)
	if !ok || !st.Enabled || !st.Available {
		return nil
	}
	if err := d.ServiceMgr.CheckSendAllowed(ctx, parse.ServiceGROBID, paper.Private); err != nil {
		return nil
	}
	return grobidHeaderAdapter{
		parser: parse.NewGROBIDParser(parse.GROBIDConfig{
			BaseURL:          st.URL,
			AllowNonLoopback: st.Confirmed,
			HTTPClient:       privacy.WrapClient(nil, d.Privacy),
		}),
		meta: privacy.RequestMeta{Kind: privacy.KindParse, PaperID: paper.ID, Private: paper.Private, Source: "grobid"},
	}
}

// grobidHeaderAdapter implements scrape.HeaderParser on top of GROBIDParser.
type grobidHeaderAdapter struct {
	parser *parse.GROBIDParser
	meta   privacy.RequestMeta
}

// ParseHeader implements scrape.HeaderParser.
func (a grobidHeaderAdapter) ParseHeader(ctx context.Context, pdfPath string) (*scrape.HeaderClue, error) {
	h, err := a.parser.ParseHeader(privacy.WithRequestMeta(ctx, a.meta), pdfPath)
	if err != nil {
		return nil, err
	}
	clue := &scrape.HeaderClue{Title: h.Title, DOI: h.DOI, ArXivID: h.ArXivID}
	if h.Year != nil {
		clue.Year = *h.Year
	}
	for _, c := range h.Authors {
		name := strings.TrimSpace(c.Literal)
		if name == "" {
			name = strings.TrimSpace(c.Given + " " + c.Family)
		}
		if name != "" {
			clue.Authors = append(clue.Authors, name)
		}
	}
	return clue, nil
}
