package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/sched"
)

// cloudBaseTransport returns the transport under the privacy-checked client of a
// cloud parse job. The upload and download hosts come from the service's answers
// (presigned object storage, a CDN), so a hostname the service names could
// resolve to a private or loopback address. The shared hardened transport
// resolves every hostname once, refuses non-public addresses and dials the
// validated address (no DNS-rebinding window). A transport that is not an
// *http.Transport (a test stand-in) is used as it is.
func cloudBaseTransport(base http.RoundTripper) http.RoundTripper {
	switch t := base.(type) {
	case nil:
		return modelstore.NewHardenedTransport(nil, false)
	case *http.Transport:
		return modelstore.NewHardenedTransport(t, false)
	}
	return base
}

func (d Deps) runFetchPDFStage(ctx context.Context, job *river.Job[FetchPDFJobArgs]) error {
	args := job.Args
	if args.PaperID == "" {
		return sched.PermanentError(errors.New("fetch_pdf: paper_id is required"))
	}
	paper, err := d.Library.GetPaper(ctx, args.PaperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, args.PaperID, nil))
		}
		return sched.TransientError(err)
	}
	if att, _, err := d.resolvePaperPDF(ctx, paper, ""); err == nil && att != nil {
		err = CompleteTx(ctx, d.Sched, job, paper.ID, func(tx *sql.Tx) error {
			return d.ensureAttachmentParseJobsTx(ctx, tx, paper.ID, att.ID, att.SHA256, job.Priority)
		})
		if err != nil {
			return WrapStageWriteErr(fmt.Errorf("fetch_pdf: ensure parse jobs: %w", err))
		}
		return nil
	}
	if paper.Private {
		return sched.SkipError("private paper cannot download external PDF")
	}
	recordFetchPDFReason := func(reason string) error {
		return RunFencedPaperTx(ctx, d.Sched, paper.ID, func(tx *sql.Tx) error {
			if _, enrichErr := d.Library.ApplyEnrichmentTx(ctx, tx, paper.ID, "fetch_pdf", library.EnrichmentPatch{
				Extra: map[string]any{"fetch_pdf_reason": reason},
			}); enrichErr != nil && !errors.Is(enrichErr, library.ErrNotFound) {
				return enrichErr
			}
			return nil
		})
	}
	if err := d.Privacy.Check(privacy.RequestMeta{
		Kind:    privacy.KindFetchPDF,
		PaperID: paper.ID,
		Private: paper.Private,
	}, nil); err != nil {
		if fenceErr := recordFetchPDFReason(scrape.FetchReasonPrivacyDenied); fenceErr != nil {
			if errors.Is(fenceErr, sched.ErrAttemptFenced) || errors.Is(fenceErr, sched.ErrCanceled) {
				return fenceErr
			}
			d.logger().Warn("fetch_pdf: record privacy_denied reason failed", "paper_id", paper.ID, "error", fenceErr)
		}
		return sched.SkipError(err.Error())
	}

	tmpDir, err := os.MkdirTemp("", "armari-fetch-*")
	if err != nil {
		return sched.TransientError(err)
	}
	defer os.RemoveAll(tmpDir)
	dstPath := filepath.Join(tmpDir, "paper.pdf")

	oaEv, hasOA := model.VerifiedPaperOpenAccessEvidence(model.Paper{Extra: paper.Extra})
	if !hasOA && strings.TrimSpace(paper.ArXivID) == "" {
		return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paper.ID, func(tx *sql.Tx) error {
			if _, enrichErr := d.Library.ApplyEnrichmentTx(ctx, tx, paper.ID, "fetch_pdf", library.EnrichmentPatch{
				Extra: map[string]any{"fetch_pdf_reason": scrape.FetchReasonNoOpenAccess},
			}); enrichErr != nil && !errors.Is(enrichErr, library.ErrNotFound) {
				return enrichErr
			}
			return nil
		}))
	}

	releasePool, poolErr := d.acquirePool(ctx, "fetch_pdf", job.Priority)
	if poolErr != nil {
		var pausedErr *sched.PoolPausedError
		if errors.As(poolErr, &pausedErr) {
			return sched.DeferError(pausedErr.RetryAfter, pausedErr)
		}
		return sched.TransientError(poolErr)
	}

	var fetchRes scrape.FetchResult
	if hasOA {
		fetchRes, err = d.PDFFetcher.FetchURL(ctx, paper.ID, paper.Private, oaEv.URL, dstPath)
	} else {
		fetchRes, err = d.PDFFetcher.FetchArXivPDF(ctx, paper.ID, paper.Private, paper.ArXivID, dstPath)
	}
	if err != nil {
		var se *scrape.ScrapeError
		if errors.As(err, &se) && se.Code == 429 && d.Sched != nil {
			delay := se.RetryAfter
			if delay <= 0 {
				delay = sched.DefaultProviderPause
			}
			d.Sched.Pool().Pause("fetch_pdf", delay)
			releasePool()
			return sched.DeferError(delay, err)
		}
		releasePool()
		if errors.Is(err, privacy.ErrDenied) {
			if fenceErr := recordFetchPDFReason(scrape.FetchReasonPrivacyDenied); fenceErr != nil {
				if errors.Is(fenceErr, sched.ErrAttemptFenced) || errors.Is(fenceErr, sched.ErrCanceled) {
					return fenceErr
				}
				d.logger().Warn("fetch_pdf: record privacy_denied reason failed", "paper_id", paper.ID, "error", fenceErr)
			}
			return sched.SkipError(err.Error())
		}
		if errors.Is(err, scrape.ErrNoOpenAccess) {
			if fenceErr := RunFencedPaperTx(ctx, d.Sched, paper.ID, func(tx *sql.Tx) error {
				if _, enrichErr := d.Library.ApplyEnrichmentTx(ctx, tx, paper.ID, "fetch_pdf", library.EnrichmentPatch{
					Extra: map[string]any{"fetch_pdf_reason": scrape.FetchReasonNoOpenAccess},
				}); enrichErr != nil && !errors.Is(enrichErr, library.ErrNotFound) {
					return enrichErr
				}
				return nil
			}); fenceErr != nil {
				if errors.Is(fenceErr, sched.ErrAttemptFenced) || errors.Is(fenceErr, sched.ErrCanceled) {
					return fenceErr
				}
				d.logger().Warn("fetch_pdf: record no_open_access reason failed", "paper_id", paper.ID, "error", fenceErr)
			}
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paper.ID, nil))
		}
		reason := scrape.FetchReason(err)
		if fenceErr := RunFencedPaperTx(ctx, d.Sched, paper.ID, func(tx *sql.Tx) error {
			_, enrichErr := d.Library.ApplyEnrichmentTx(ctx, tx, paper.ID, "fetch_pdf", library.EnrichmentPatch{
				Extra: map[string]any{"fetch_pdf_reason": reason},
			})
			if errors.Is(enrichErr, library.ErrNotFound) {
				return nil
			}
			return enrichErr
		}); fenceErr != nil {
			if errors.Is(fenceErr, sched.ErrAttemptFenced) || errors.Is(fenceErr, sched.ErrCanceled) {
				return fenceErr
			}
			d.logger().Warn("fetch_pdf: record failure reason failed", "paper_id", paper.ID, "error", fenceErr)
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
	releasePool()

	if d.DB != nil {
		defer d.DB.RLockLibraryRoot()()
	}
	libDir, err := d.Host.LibraryDir(ctx)
	if err != nil {
		return sched.PermanentError(err)
	}
	tmpl, tErr := d.Host.LibraryFilenameTemplate(ctx)
	if tErr != nil {
		return sched.TransientError(fmt.Errorf("fetch_pdf: load filename template: %w", tErr))
	}
	att, copiedRel, err := files.PrepareAttachment(libDir, files.ImportOptions{
		PaperID:    paper.ID,
		Role:       files.RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: fetchRes.Path,
		Meta:       files.NameMetaFromPaper(paper),
		Template:   tmpl,
	})
	if err != nil {
		return sched.PermanentError(err)
	}

	err = CompleteTx(ctx, d.Sched, job, paper.ID, func(tx *sql.Tx) error {
		if err := files.InsertAttachmentTx(ctx, tx, *att); err != nil {
			return err
		}
		if _, hasReason := paper.Extra["fetch_pdf_reason"]; hasReason {
			if _, enrichErr := d.Library.ApplyEnrichmentTx(ctx, tx, paper.ID, "fetch_pdf", library.EnrichmentPatch{
				Extra: map[string]any{"fetch_pdf_reason": ""},
			}); enrichErr != nil && !errors.Is(enrichErr, library.ErrNotFound) {
				return enrichErr
			}
		}
		parseArgs := ParseBuiltinJobArgs{
			PaperID:          paper.ID,
			AttachmentID:     att.ID,
			AttachmentSHA256: att.SHA256,
			Parser:           "builtin",
		}
		if _, err := d.Sched.InsertTx(ctx, tx, parseArgs, sched.JobMeta{
			PaperID:   paper.ID,
			DocKey:    parseArgs.GetDocKey(),
			DedupeKey: sched.DedupeKey(KindParseBuiltin, att.ID, att.SHA256),
			Priority:  job.Priority,
		}, nil); err != nil && !errors.Is(err, sched.ErrCanceled) {
			return fmt.Errorf("fetch_pdf: enqueue parse.builtin: %w", err)
		}
		if err := d.enqueueExternalParsersTx(ctx, tx, paper.ID, att.ID, att.SHA256, job.Priority); err != nil {
			return fmt.Errorf("fetch_pdf: enqueue external parsers: %w", err)
		}
		return nil
	})
	if err != nil {
		if copiedRel != "" {
			_ = files.DeleteManagedFile(libDir, copiedRel)
		}
		return WrapStageWriteErr(err)
	}
	if n := d.Host.Notifier(); n != nil {
		n.PapersChanged([]string{paper.ID})
	}
	return nil
}

func (d Deps) ensureAttachmentParseJobsTx(ctx context.Context, tx *sql.Tx, paperID, attID, sha string, priority int) error {
	if d.Sched == nil {
		return nil
	}
	var hasOK int
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM paper_docs
			WHERE attachment_id = ? AND status = 'ok'
		)
	`, attID).Scan(&hasOK); err != nil {
		return fmt.Errorf("check existing paper_docs: %w", err)
	}
	if hasOK == 0 {
		parseArgs := ParseBuiltinJobArgs{
			PaperID:          paperID,
			AttachmentID:     attID,
			AttachmentSHA256: sha,
			Parser:           "builtin",
		}
		if _, err := d.Sched.InsertTx(ctx, tx, parseArgs, sched.JobMeta{
			PaperID:   paperID,
			DocKey:    parseArgs.GetDocKey(),
			DedupeKey: sched.DedupeKey(KindParseBuiltin, attID, sha),
			Priority:  priority,
		}, nil); err != nil && !errors.Is(err, sched.ErrCanceled) {
			return fmt.Errorf("enqueue parse.builtin: %w", err)
		}
	}
	return d.enqueueExternalParsersTx(ctx, tx, paperID, attID, sha, priority)
}

func (d Deps) runParseBuiltinStage(ctx context.Context, job *river.Job[ParseBuiltinJobArgs]) error {
	parser := parse.NewBuiltin(d.IdlePDFium)
	return runParseWithParser(d, ctx, job, job.Args.PaperID, job.Args.AttachmentID, job.Priority, parser, false, "", 0)
}

func (d Deps) runParseGROBIDStage(ctx context.Context, job *river.Job[ParseGROBIDJobArgs]) error {
	st, ok := d.ServiceMgr.Status(parse.ServiceGROBID)
	if !ok || !st.Enabled || !st.Available {
		return sched.SkipError("grobid service unavailable")
	}

	args := job.Args
	paper, err := d.Library.GetPaper(ctx, args.PaperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, args.PaperID, nil))
		}
		return sched.TransientError(err)
	}
	if err := d.ServiceMgr.CheckSendAllowed(ctx, parse.ServiceGROBID, paper.Private); err != nil {
		return sched.SkipError(err.Error())
	}

	parser := parse.NewGROBIDParser(parse.GROBIDConfig{
		BaseURL:          st.URL,
		AllowNonLoopback: st.Confirmed,
		HTTPClient:       privacy.WrapClient(nil, d.Privacy),
	})
	ctx = privacy.WithRequestMeta(ctx, privacy.RequestMeta{
		Kind:    privacy.KindParse,
		PaperID: paper.ID,
		Private: paper.Private,
		Source:  "grobid",
	})
	return runParseWithParser(d, ctx, job, args.PaperID, args.AttachmentID, job.Priority, parser, true, "parse:grobid", d.parseSlotLimit(parse.ServiceGROBID))
}

// LayoutService returns the external layout parser a parse.layout job would use now:
// the first enabled and available of MinerU, PaddleOCR and Docling (spec §8.3 order).
// ok is false when none qualifies.
func (d Deps) LayoutService() (kind parse.ServiceKind, st parse.ServiceStatus, ok bool) {
	return d.LayoutServiceFor("")
}

// LayoutServiceFor is LayoutService for a job that may pin its service (the name chosen by
// attachment.parse). A pinned service that is not enabled and available is not replaced by
// another one, so the privacy decision and the "remote" note shown to the user stay true.
// Any other pin value (the legacy "layout" label or empty) falls back to the spec order.
func (d Deps) LayoutServiceFor(pinned string) (kind parse.ServiceKind, st parse.ServiceStatus, ok bool) {
	if d.ServiceMgr == nil {
		return "", parse.ServiceStatus{}, false
	}
	switch k := parse.ServiceKind(pinned); k {
	case parse.ServiceMinerU, parse.ServicePaddleOCR, parse.ServiceDocling:
		if s, found := d.ServiceMgr.Status(k); found && s.Enabled && s.Available {
			return k, s, true
		}
		return "", parse.ServiceStatus{}, false
	}
	for _, k := range []parse.ServiceKind{parse.ServiceMinerU, parse.ServicePaddleOCR, parse.ServiceDocling} {
		if s, found := d.ServiceMgr.Status(k); found && s.Enabled && s.Available {
			return k, s, true
		}
	}
	return "", parse.ServiceStatus{}, false
}

func (d Deps) runParseLayoutStage(ctx context.Context, job *river.Job[ParseLayoutJobArgs]) error {
	var parser parse.Parser
	args := job.Args
	kind, st, found := d.LayoutServiceFor(args.Parser)
	if !found {
		if args.Parser != "" && args.Parser != "layout" {
			return sched.SkipError("the layout parser chosen for this job (" + args.Parser + ") is not available")
		}
		return sched.SkipError("no external layout parser (mineru/paddleocr/docling) available")
	}

	paper, err := d.Library.GetPaper(ctx, args.PaperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, args.PaperID, nil))
		}
		return sched.TransientError(err)
	}
	if err := d.ServiceMgr.CheckSendAllowed(ctx, kind, paper.Private); err != nil {
		return sched.SkipError(err.Error())
	}

	privClient := privacy.WrapClient(&http.Client{Transport: d.HTTPTransport}, d.Privacy)
	if kind == parse.ServiceMinerU {
		mcfg := parse.MinerUConfig{
			BaseURL:          st.URL,
			AllowNonLoopback: st.Confirmed,
			HTTPClient:       privClient,
		}
		if st.Mode == parse.ServiceModeCloud {
			// The whole PDF goes to mineru.net. The approved origin is st.URL; the
			// upload and download hosts it names are authorized per job.
			svcCfg, _ := d.ServiceMgr.Config(parse.ServiceMinerU)
			cloudClient := privacy.WrapClient(&http.Client{Transport: cloudBaseTransport(d.HTTPTransport)}, d.Privacy)
			paperID := paper.ID
			mcfg = parse.MinerUConfig{
				HTTPClient: cloudClient,
				Cloud: &parse.MinerUCloudConfig{
					APIBase:       strings.TrimRight(st.URL, "/") + parse.MinerUCloudAPIPath,
					Token:         d.ServiceMgr.MinerUCloudToken,
					ModelVersion:  svcCfg.Model,
					WithJobOrigin: privacy.WithJobOrigin,
					JobTimeout:    d.MinerUCloudJobTimeout,
					Resume:        d.resumeStore(),
					// The batch is created before the upload; the approval is
					// read again right before the PDF leaves, so a revoke (or a
					// paper made private) in between wins.
					RecheckApproval: func(ctx context.Context) error {
						p, err := d.Library.GetPaper(ctx, paperID)
						if err != nil {
							return fmt.Errorf("%w: mineru cloud: cannot re-read the paper before upload: %v", privacy.ErrDenied, err)
						}
						if err := d.ServiceMgr.CheckSendAllowed(ctx, kind, p.Private); err != nil {
							return fmt.Errorf("%w: mineru cloud: %v", privacy.ErrDenied, err)
						}
						return nil
					},
				},
			}
		}
		parser = parse.NewMinerUParser(mcfg)
	} else if kind == parse.ServicePaddleOCR {
		parser = d.newPaddleOCRParser(st, paper.ID, kind, privClient)
	} else {
		parser = parse.NewDoclingParser(parse.DoclingConfig{
			BaseURL:          st.URL,
			AllowNonLoopback: st.Confirmed,
			HTTPClient:       privClient,
		})
	}
	ctx = privacy.WithRequestMeta(ctx, privacy.RequestMeta{
		Kind:    privacy.KindParse,
		PaperID: paper.ID,
		Private: paper.Private,
		Source:  string(kind),
		Purpose: privacy.PurposeParse,
	})
	return runParseWithParser(d, ctx, job, args.PaperID, args.AttachmentID, job.Priority, parser, true, "parse:"+string(kind), d.parseSlotLimit(kind))
}

func isParseServiceUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, parse.ErrServiceUnavailable) || errors.Is(err, privacy.ErrDenied) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr)
}

func runParseWithParser[T river.JobArgs](
	d Deps,
	ctx context.Context,
	job *river.Job[T],
	paperID, attachmentID string,
	priority int,
	parser parse.Parser,
	skipOnConnectErr bool,
	poolProvider string,
	poolLimit int,
) error {
	if paperID == "" && attachmentID == "" {
		return sched.PermanentError(errors.New("parse: paper_id or attachment_id is required"))
	}

	var att *model.Attachment
	if attachmentID != "" {
		a, err := files.GetAttachment(ctx, d.DB, attachmentID)
		if err != nil {
			if errors.Is(err, files.ErrNotFound) {
				return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paperID, nil))
			}
			return sched.TransientError(err)
		}
		att = a
	} else {
		paper, err := d.Library.GetPaper(ctx, paperID)
		if err != nil {
			if errors.Is(err, library.ErrNotFound) {
				return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paperID, nil))
			}
			return sched.TransientError(err)
		}
		a, _, err := d.resolvePaperPDF(ctx, paper, "")
		if err != nil || a == nil {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, paperID, nil))
		}
		att = a
	}

	// Helper for P1-9: persist a StatusFailed paper_docs row inside a fenced
	// transaction so permanent path/timeout/validation errors stop the 5m
	// reconcile loop from re-enqueuing the same broken PDF forever.
	persistFailedDoc := func(saveCtx context.Context, reason string) {
		if att == nil || att.SHA256 == "" || d.Sched == nil || parser == nil {
			return
		}
		ver := ""
		if v, vErr := parser.Version(saveCtx); vErr == nil {
			ver = v
		}
		if ver == "" && parser.Name() == parse.BuiltinName {
			ver = parse.BuiltinVersion
		}
		failedPrep := paperdoc.PrepareFailure(
			att.PaperID, att.ID, att.SHA256,
			parser.Name(), ver, parser.ConfigHash(),
			paperdoc.StatusFailed, reason, 0, time.Now().UnixMilli(),
		)
		_ = RunFencedPaperTx(saveCtx, d.Sched, att.PaperID, func(tx *sql.Tx) error {
			_, _, uErr := paperdoc.UpsertTx(saveCtx, tx, failedPrep)
			return uErr
		})
	}

	// Hold RLockLibraryRoot only while resolving paths and running local
	// builtin parsing; release before external/cloud parser network calls so
	// 35-minute cloud jobs never block library directory migration.
	var unlockRoot func()
	if d.DB != nil {
		unlockRoot = d.DB.RLockLibraryRoot()
	}
	releaseRoot := func() {
		if unlockRoot != nil {
			unlockRoot()
			unlockRoot = nil
		}
	}
	defer releaseRoot()

	libDir, err := d.Host.LibraryDir(ctx)
	if err != nil {
		return sched.PermanentError(err)
	}
	absPath, err := files.ResolvePath(*att, libDir)
	if err != nil {
		persistFailedDoc(ctx, fmt.Sprintf("resolve attachment path: %v", err))
		return sched.PermanentError(err)
	}

	// A managed file still under its pending name (publish failed, or the
	// process died between commit and publish): verify and publish it here
	// rather than failing the parse for good. Only a copy that fails
	// verification leaves the file missing, and then the parse fails as before.
	if _, statErr := os.Stat(absPath); errors.Is(statErr, os.ErrNotExist) && att.LinkMode == model.LinkManaged {
		if _, pErr := os.Stat(absPath + files.PendingSuffix); pErr == nil {
			if _, cErr := files.CheckAndUpdateAttachment(ctx, d.DB, libDir, att.ID); cErr != nil && ctx.Err() != nil {
				return sched.TransientError(ctx.Err())
			}
		}
	}
	if parser.Name() != parse.BuiltinName {
		releaseRoot()
	}

	var releasePool func()
	if poolProvider != "" {
		var poolErr error
		var pool *sched.ProviderPool
		if d.Sched != nil {
			pool = d.Sched.Pool()
		}
		releasePool, poolErr = acquireParseSlot(ctx, pool, poolProvider, poolLimit, priority)
		if poolErr != nil {
			if errors.Is(poolErr, errParseSlotBusy) {
				return sched.DeferError(parseSlotRetry, poolErr)
			}
			var pausedErr *sched.PoolPausedError
			if errors.As(poolErr, &pausedErr) {
				return sched.DeferError(pausedErr.RetryAfter, pausedErr)
			}
			return sched.TransientError(poolErr)
		}
	}

	var (
		res      *parse.Result
		refs     []parse.RefEntry
		refsRaw  bool
		parseErr error
	)
	if dp, ok := parser.(parse.DetailedParser); ok {
		out, err := dp.ParseDetailed(ctx, absPath)
		parseErr = err
		if out != nil {
			res = out.Result
			refs = out.References
			refsRaw = out.RefsRawOnly
		}
	} else {
		res, parseErr = parser.Parse(ctx, absPath)
	}

	if ctx.Err() != nil {
		if releasePool != nil {
			releasePool()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			persistFailedDoc(saveCtx, fmt.Sprintf("parse timed out: %v", ctx.Err()))
			cancel()
		}
		return ctx.Err()
	}

	if releasePool != nil {
		var hsErr *parse.HTTPStatusError
		if parseErr != nil && errors.As(parseErr, &hsErr) &&
			(hsErr.StatusCode == http.StatusTooManyRequests || hsErr.StatusCode == http.StatusServiceUnavailable) {
			delay := hsErr.RetryAfter
			if delay <= 0 {
				if hsErr.StatusCode == http.StatusServiceUnavailable {
					delay = 10 * time.Second
				} else {
					delay = sched.DefaultProviderPause
				}
			}
			if hsErr.StatusCode == http.StatusTooManyRequests && d.Sched != nil {
				d.Sched.Pool().Pause(poolProvider, delay)
			}
			releasePool()
			return sched.DeferError(delay, parseErr)
		}
		releasePool()
	}

	if errors.Is(parseErr, parse.ErrCloudResumePending) {
		// The remote job id is stored: ask again later and keep polling it.
		return sched.DeferError(cloudResumeRetry, parseErr)
	}
	if errors.Is(parseErr, parse.ErrMinerUCloudAuth) || errors.Is(parseErr, parse.ErrPaddleOCRCloudAuth) {
		// A missing or rejected token: only the user can fix it.
		return sched.NeedsUserError(parseErr)
	}
	// A document the service refuses for good is not retried: it would only spend quota.
	if parseErr != nil && skipOnConnectErr && !errors.Is(parseErr, parse.ErrParseRejected) {
		if isParseServiceUnavailable(parseErr) {
			return sched.SkipError(parseErr.Error())
		}
		return sched.TransientError(parseErr)
	}

	embedPrio := sched.PriorityBackground
	if d.Host != nil {
		embedPrio = d.Host.BackgroundEmbedPriority()
	}
	if priority <= sched.PriorityInteractive {
		embedPrio = sched.PriorityInteractive
	}

	saveOpts := parse.SaveOptions{
		OnIndexed: func(ctx context.Context, tx *sql.Tx, indexedPaperID, _ string) error {
			if d.Sched == nil || d.Host == nil || indexedPaperID == "" {
				return nil
			}
			if !isSemanticEnabledTx(ctx, tx) {
				return nil
			}
			return d.Host.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{
				PaperID: indexedPaperID,
				ModelID: d.Host.EmbedModelID(),
			}, embedPrio)
		},
	}
	prep, prepErr := parse.PrepareOutcome(ctx, libDir, att.ID, att.SHA256, parser, res, parseErr, saveOpts)
	if prepErr != nil {
		persistFailedDoc(ctx, fmt.Sprintf("prepare parse outcome: %v", prepErr))
		return sched.PermanentError(prepErr)
	}

	if parseErr != nil {
		if err := RunFencedPaperTx(ctx, d.Sched, att.PaperID, func(tx *sql.Tx) error {
			_, _, err := parse.SavePreparedTx(ctx, tx, prep, saveOpts)
			return err
		}); err != nil {
			return WrapStageWriteErr(err)
		}
		return sched.PermanentError(parseErr)
	}

	if err := CompleteTx(ctx, d.Sched, job, att.PaperID, func(tx *sql.Tx) error {
		if _, _, err := parse.SavePreparedTx(ctx, tx, prep, saveOpts); err != nil {
			return err
		}
		if len(refs) > 0 {
			if err := d.saveParsedRefsTx(ctx, tx, att.PaperID, refs, refsRaw); err != nil {
				return fmt.Errorf("parse: save refs: %w", err)
			}
		}
		return nil
	}); err != nil {
		return WrapStageWriteErr(err)
	}

	if n := d.Host.Notifier(); n != nil {
		n.PapersChanged([]string{att.PaperID})
	}
	return nil
}

// newPaddleOCRParser builds the PaddleOCR adapter for one job: a service the
// user runs, or AI Studio with the approved origin and a per-job result host.
func (d Deps) newPaddleOCRParser(st parse.ServiceStatus, paperID string, kind parse.ServiceKind, privClient *http.Client) parse.Parser {
	svcCfg, _ := d.ServiceMgr.Config(parse.ServicePaddleOCR)
	cfg := parse.PaddleOCRConfig{
		BaseURL:          st.URL,
		AllowNonLoopback: st.Confirmed,
		HTTPClient:       privClient,
		Options:          svcCfg.PaddleOCR,
		Version:          st.Version,
	}
	if st.Mode == parse.ServiceModeCloud {
		cfg = parse.PaddleOCRConfig{
			HTTPClient: privacy.WrapClient(&http.Client{Transport: cloudBaseTransport(d.HTTPTransport)}, d.Privacy),
			Options:    svcCfg.PaddleOCR,
			Cloud: &parse.PaddleOCRCloudConfig{
				APIBase:       strings.TrimRight(st.URL, "/") + parse.PaddleOCRCloudJobsPath,
				Token:         d.ServiceMgr.PaddleOCRCloudToken,
				Model:         svcCfg.Model,
				WithJobOrigin: privacy.WithJobOrigin,
				JobTimeout:    d.PaddleOCRCloudJobTimeout,
				Resume:        d.resumeStore(),
				// The approval is read again right before the PDF leaves, so a
				// revoke (or a paper made private) since the job started wins.
				RecheckApproval: func(ctx context.Context) error {
					p, err := d.Library.GetPaper(ctx, paperID)
					if err != nil {
						return fmt.Errorf("%w: paddleocr cloud: cannot re-read the paper before upload: %v", privacy.ErrDenied, err)
					}
					if err := d.ServiceMgr.CheckSendAllowed(ctx, kind, p.Private); err != nil {
						return fmt.Errorf("%w: paddleocr cloud: %v", privacy.ErrDenied, err)
					}
					return nil
				},
			},
		}
	}
	return parse.NewPaddleOCRParser(cfg)
}

// parseSlotWait bounds how long a parse job waits for its provider slot. The
// job deadline (35 minutes for a cloud parse) starts when the worker picks the
// job up, so a long wait would eat it; after this the job gives its lane
// worker back and is deferred, with no attempt used.
var parseSlotWait = 20 * time.Second

// parseSlotRetry is the delay before a deferred job asks for its slot again.
const parseSlotRetry = 15 * time.Second

var errParseSlotBusy = errors.New("parse: provider slots are busy")

// parseSlotLimit is how many jobs may use one parse provider at once: the
// width of the remote lane when the work happens on another machine, else 1
// (a local parser is CPU-bound).
func (d Deps) parseSlotLimit(kind parse.ServiceKind) int {
	if d.serviceQueue(kind) != sched.QueueParseRemote {
		return 1
	}
	if d.ParseRemoteConcurrency > 0 {
		return d.ParseRemoteConcurrency
	}
	return sched.DefaultParseRemoteWorkers
}

// acquireParseSlot takes one slot of provider after setting its limit, waiting
// at most parseSlotWait (errParseSlotBusy afterwards).
func acquireParseSlot(ctx context.Context, pool *sched.ProviderPool, provider string, limit, priority int) (func(), error) {
	if pool == nil || provider == "" {
		return func() {}, nil
	}
	if limit > 0 {
		pool.SetLimit(provider, limit)
	}
	if priority <= 0 {
		priority = sched.PriorityBackground
	}
	wctx, cancel := context.WithTimeout(ctx, parseSlotWait)
	defer cancel()
	rel, err := pool.Acquire(wctx, provider, priority)
	if err != nil && ctx.Err() == nil && errors.Is(wctx.Err(), context.DeadlineExceeded) {
		return nil, errParseSlotBusy
	}
	return rel, err
}
