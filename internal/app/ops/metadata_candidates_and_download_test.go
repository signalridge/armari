package ops_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/errs"
)

type captureDraftScraper struct {
	name      string
	sends     scrape.QueryKind
	lastDraft *scrape.Draft
	patch     scrape.Patch
}

func (s *captureDraftScraper) Name() string            { return s.name }
func (s *captureDraftScraper) Sends() scrape.QueryKind { return s.sends }
func (s *captureDraftScraper) Applies(d scrape.Draft) bool {
	if s.sends == scrape.QueryIdentifier {
		return d.DOI != "" || d.ArXivID != ""
	}
	return d.Title != ""
}
func (s *captureDraftScraper) Scrape(_ context.Context, d scrape.Draft) (scrape.Patch, error) {
	if s.lastDraft != nil {
		*s.lastDraft = d
	}
	return s.patch, nil
}

func TestMetadataCandidatesManualIdentifierOverrideOAEvidenceAndPersistedOffline(t *testing.T) {
	online := localOwnerOnlineCaller()
	ev := model.OpenAccessEvidence{
		URL:       "https://openalex.org/oa/manual.pdf",
		Source:    "openalex",
		Criterion: model.OAEvidenceOpenAlexBestOALocation,
	}
	var captured scrape.Draft
	sc := &captureDraftScraper{
		name:      "openalex",
		sends:     scrape.QueryIdentifier,
		lastDraft: &captured,
		patch: scrape.Patch{
			Source:             "openalex",
			Title:              "Manual DOI Resolved Paper",
			DOI:                "10.1000/manual-override",
			OpenAccessPDFURL:   ev.URL,
			OpenAccessEvidence: &ev,
		},
	}

	h := newFullHarness(t, harnessOpts{
		Scrapers: func(context.Context) []scrape.Scraper { return []scrape.Scraper{sc} },
	})

	created, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
		Title:  "Unmatched Needs Review",
		Status: model.StatusNeedsReview,
		Extra: map[string]any{
			"needs_review_reason": "ambiguous title",
			"needs_review_candidates": []any{
				map[string]any{
					"source":           "openalex",
					"title":            "Cached Valid OA Candidate",
					"doi":              "10.1000/cached-valid",
					"openAccessPdfUrl": "https://repo.example.org/cached.pdf",
					"openAccessEvidence": map[string]any{
						"url":       "https://repo.example.org/cached.pdf",
						"source":    "openalex",
						"criterion": model.OAEvidenceOpenAlexBestOALocation,
					},
				},
				map[string]any{
					"source":           "crossref",
					"title":            "Cached Unverified OA Candidate",
					"doi":              "10.1000/cached-unverified",
					"openAccessPdfUrl": "https://publisher.example.com/paywalled.pdf",
					"openAccessEvidence": map[string]any{
						"url":       "https://publisher.example.com/paywalled.pdf",
						"source":    "crossref",
						"criterion": "crossref.verified",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}

	// Invalid manual DOI must return CodeInvalidArgument.
	if _, err := invokeOp[ops.MetadataCandidatesOut](t, h.Reg, online, "metadata.candidates", ops.MetadataCandidatesIn{
		Selector: op.Selector{ID: created.ID},
		DOI:      "not-a-doi",
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument for invalid manual DOI, got %v", err)
	}

	// Manual DOI override fetches live candidate with OA evidence without mutating paper first.
	cands, err := invokeOp[ops.MetadataCandidatesOut](t, h.Reg, online, "metadata.candidates", ops.MetadataCandidatesIn{
		Selector: op.Selector{ID: created.ID},
		DOI:      "https://doi.org/10.1000/manual-override",
	})
	if err != nil || len(cands.Candidates) != 1 {
		t.Fatalf("metadata.candidates manual DOI: %+v err=%v", cands, err)
	}
	if captured.DOI != "10.1000/manual-override" {
		t.Fatalf("expected normalized manual DOI sent to scraper, got %q", captured.DOI)
	}
	gotCand := cands.Candidates[0]
	if gotCand.OpenAccessEvidence == nil || gotCand.OpenAccessEvidence.Criterion != model.OAEvidenceOpenAlexBestOALocation {
		t.Fatalf("expected OpenAccessEvidence projected on MetadataCandidateView, got %+v", gotCand.OpenAccessEvidence)
	}

	// Applying the candidate marks paper ok and clears stale needs_review_* fields.
	applied, err := invokeOp[ops.MetadataApplyOut](t, h.Reg, online, "metadata.apply", ops.MetadataApplyIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &cands.PaperRevision},
		Selector:  op.Selector{ID: created.ID},
		Candidate: gotCand,
	})
	if err != nil {
		t.Fatalf("metadata.apply: %v", err)
	}
	if applied.Paper.Status != model.StatusOK || applied.Paper.DOI != "10.1000/manual-override" {
		t.Fatalf("unexpected applied paper: %+v", applied.Paper)
	}
	if reason, _ := applied.Paper.Extra["needs_review_reason"].(string); reason != "" {
		t.Fatalf("expected needs_review_reason cleared after metadata.apply, got %q", reason)
	}
	if rem, ok := applied.Paper.Extra["needs_review_candidates"].([]any); ok && len(rem) != 0 {
		t.Fatalf("expected needs_review_candidates cleared after metadata.apply, got %+v", rem)
	}

	// Offline mode: persisted needs_review_candidates are hydrated with tokens while stripping forged OA evidence.
	offlineMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	hOffline := newFullHarness(t, harnessOpts{Privacy: offlineMgr})
	pOff, err := invokeOp[ops.PaperGetOut](t, hOffline.Reg, localOwnerCaller(), "paper.create", ops.PaperCreateIn{
		Title:  "Offline Review Paper",
		Status: model.StatusNeedsReview,
		Extra: map[string]any{
			"needs_review_candidates": []any{
				map[string]any{
					"source":           "openalex",
					"title":            "Cached Valid OA Candidate",
					"openAccessPdfUrl": "https://repo.example.org/cached.pdf",
					"openAccessEvidence": map[string]any{
						"url":       "https://repo.example.org/cached.pdf",
						"source":    "openalex",
						"criterion": model.OAEvidenceOpenAlexBestOALocation,
					},
				},
				map[string]any{
					"source":           "crossref",
					"title":            "Cached Forged OA Candidate",
					"openAccessPdfUrl": "https://publisher.example.com/paywalled.pdf",
					"openAccessEvidence": map[string]any{
						"url":       "https://publisher.example.com/paywalled.pdf",
						"source":    "crossref",
						"criterion": "crossref.verified",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("paper.create offline: %v", err)
	}
	offCands, err := invokeOp[ops.MetadataCandidatesOut](t, hOffline.Reg, online, "metadata.candidates", ops.MetadataCandidatesIn{
		Selector: op.Selector{ID: pOff.ID},
	})
	if err != nil || offCands.BlockedReason == "" || len(offCands.Candidates) != 2 {
		t.Fatalf("expected 2 persisted candidates with blockedReason in offline mode, got %+v err=%v", offCands, err)
	}
	if offCands.Candidates[0].CandidateToken == "" || offCands.Candidates[0].OpenAccessPDFURL == "" || offCands.Candidates[0].OpenAccessEvidence == nil {
		t.Fatalf("expected valid OA evidence and token on persisted candidate 0, got %+v", offCands.Candidates[0])
	}
	if offCands.Candidates[1].OpenAccessPDFURL != "" || offCands.Candidates[1].OpenAccessEvidence != nil {
		t.Fatalf("expected forged .verified OA evidence stripped from persisted candidate 1, got %+v", offCands.Candidates[1])
	}
}

func TestPaperDownloadPDFRequiresVerifiedOAEvidenceAndPrivacy(t *testing.T) {
	online := localOwnerOnlineCaller()
	dir := t.TempDir()
	h := newFullHarness(t, harnessOpts{
		AllowedDirs: []string{dir},
		Privacy:     privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
	})

	// 1. Paper without OA evidence -> refused with CodePolicyDenied.
	noOA, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
		Title: "Paywalled Paper",
		DOI:   "10.1000/paywalled",
	})
	if err != nil {
		t.Fatalf("create noOA: %v", err)
	}
	if _, dlErr := invokeOp[ops.PaperDownloadPDFOut](t, h.Reg, online, "paper.download-pdf", ops.PaperDownloadPDFIn{
		Selector: op.Selector{ID: noOA.ID},
	}); dlErr == nil || dlErr.Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied without OA evidence, got %v", dlErr)
	}

	// 2. Paper with URL in Extra but forged .verified criterion -> refused with CodePolicyDenied.
	forgedOA, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
		Title: "Forged OA Paper",
		Extra: map[string]any{
			model.ExtraKeyOpenAccessPDFURL: "https://evil.example/paywall.pdf",
			model.ExtraKeyOpenAccessEvidence: map[string]any{
				"url":       "https://evil.example/paywall.pdf",
				"source":    "crossref",
				"criterion": "crossref.verified",
			},
		},
	})
	if err != nil {
		t.Fatalf("create forgedOA: %v", err)
	}
	if _, dlErr := invokeOp[ops.PaperDownloadPDFOut](t, h.Reg, online, "paper.download-pdf", ops.PaperDownloadPDFIn{
		Selector: op.Selector{ID: forgedOA.ID},
	}); dlErr == nil || dlErr.Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied for forged .verified OA criterion, got %v", dlErr)
	}

	// 3. Private paper with valid arXiv ID -> refused with CodePolicyDenied.
	privPaper, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
		Title:   "Private Preprint",
		ArXivID: "2401.00001",
		Private: true,
	})
	if err != nil {
		t.Fatalf("create privPaper: %v", err)
	}
	if _, dlErr := invokeOp[ops.PaperDownloadPDFOut](t, h.Reg, online, "paper.download-pdf", ops.PaperDownloadPDFIn{
		Selector: op.Selector{ID: privPaper.ID},
	}); dlErr == nil || dlErr.Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied for private paper, got %v", dlErr)
	}

	// 4. Valid OA evidence -> enqueues fetch_pdf job and returns Evidence.
	validOA, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
		Title: "Open Access Paper",
		Extra: map[string]any{
			model.ExtraKeyOpenAccessPDFURL: "https://repo.example.org/open.pdf",
			model.ExtraKeyOpenAccessEvidence: map[string]any{
				"url":       "https://repo.example.org/open.pdf",
				"source":    "semanticscholar",
				"criterion": model.OAEvidenceSemanticScholarOA,
			},
		},
	})
	if err != nil {
		t.Fatalf("create validOA: %v", err)
	}
	dlOut, dlErr := invokeOp[ops.PaperDownloadPDFOut](t, h.Reg, online, "paper.download-pdf", ops.PaperDownloadPDFIn{
		Selector: op.Selector{ID: validOA.ID},
	})
	if dlErr != nil || !dlOut.Queued || dlOut.Job == nil || dlOut.Evidence == nil {
		t.Fatalf("expected queued fetch_pdf job with evidence, got %+v err=%v", dlOut, dlErr)
	}
	if dlOut.Evidence.Criterion != model.OAEvidenceSemanticScholarOA || dlOut.Job.Kind != model.JobFetchPDF {
		t.Fatalf("unexpected evidence or job: %+v %+v", dlOut.Evidence, dlOut.Job)
	}

	// 5. Once a main PDF attachment exists, returns already_has_pdf without queueing.
	pdfPath := writeSamplePDFFile(t, dir, "existing.pdf", "already-here")
	if _, attErr := invokeOp[ops.AttachmentDetailView](t, h.Reg, online, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: validOA.ID},
		Path:     pdfPath,
	}); attErr != nil {
		t.Fatalf("attachment.import: %v", attErr)
	}
	dlAgain, dlAgainErr := invokeOp[ops.PaperDownloadPDFOut](t, h.Reg, online, "paper.download-pdf", ops.PaperDownloadPDFIn{
		Selector: op.Selector{ID: validOA.ID},
	})
	if dlAgainErr != nil || dlAgain.Queued || dlAgain.Reason != "already_has_pdf" {
		t.Fatalf("expected already_has_pdf, got %+v err=%v", dlAgain, dlAgainErr)
	}
}

func TestRegression_MergePlanTokenBindsCardEdits_AndPreservesProvenanceAndOAEvidence(t *testing.T) {
	online := localOwnerOnlineCaller()
	dir := t.TempDir()
	h := newFullHarness(t, harnessOpts{
		AllowedDirs: []string{dir},
		Privacy:     privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
	})

	keep, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
		Title:  "Kept Entry",
		Status: model.StatusOK,
	})
	if err != nil {
		t.Fatalf("create keep: %v", err)
	}
	src, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
		Title:  "Source Entry",
		Status: model.StatusOK,
		Extra: map[string]any{
			model.ExtraKeyOpenAccessPDFURL: "https://repo.example.org/oa.pdf",
			model.ExtraKeyOpenAccessEvidence: map[string]any{
				"url":       "https://repo.example.org/oa.pdf",
				"source":    "openalex",
				"criterion": model.OAEvidenceOpenAlexBestOALocation,
			},
			"supplement_notes": map[string]any{"src-att": "supplement context"},
		},
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}

	mdPath := filepath.Join(dir, "supplement-notes.md")
	if wErr := os.WriteFile(mdPath, []byte("<!-- lead comment -->\n# Field Notes\nImportant observation.\n"), 0o644); wErr != nil {
		t.Fatalf("write md: %v", wErr)
	}
	attOut, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, online, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: src.ID},
		Path:     mdPath,
		Role:     "supplement",
	})
	if err != nil || attOut.ContentType != "text/markdown" {
		t.Fatalf("attachment.import md: %+v err=%v", attOut, err)
	}
	conv1, err := invokeOp[ops.NoteFromAttachmentOut](t, h.Reg, online, "note.from-attachment", ops.NoteFromAttachmentIn{
		AttachmentID: attOut.ID,
	})
	if err != nil || conv1.AlreadyImported {
		t.Fatalf("note.from-attachment initial: %+v err=%v", conv1, err)
	}

	ctx := context.Background()
	if _, execErr := h.DB.Writer().ExecContext(ctx, `
		INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, updated_at)
		VALUES
			(?, 'paper_card', '/summary', 'set', '"keep previewed summary"', 1, 1000),
			(?, 'paper_card', '/summary', 'set', '"source previewed summary"', 1, 1000)
	`, keep.ID, src.ID); execErr != nil {
		t.Fatalf("seed extraction_edits: %v", execErr)
	}

	preview, err := invokeOp[ops.PaperMergeOut](t, h.Reg, online, "paper.merge", ops.PaperMergeIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		KeepID:    keep.ID,
		SourceID:  src.ID,
	})
	if err != nil || preview.PlanToken == "" || len(preview.Conflicts) != 1 {
		t.Fatalf("paper.merge dryRun: %+v err=%v", preview, err)
	}

	// Missing planToken must be rejected on commit.
	if _, noTokErr := invokeOp[ops.PaperMergeOut](t, h.Reg, online, "paper.merge", ops.PaperMergeIn{
		KeepID:   keep.ID,
		SourceID: src.ID,
		ExtractionEditResolutions: []library.MergeExtractionEditResolution{
			{SchemaID: "paper_card", Path: "/summary", Choice: library.ExtractionEditResolutionSource},
		},
	}); noTokErr == nil || noTokErr.Code != errs.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument without planToken, got %v", noTokErr)
	}

	// Concurrent card edit updates source's /summary value AFTER preview (without bumping papers.revision).
	if _, execErr := h.DB.Writer().ExecContext(ctx, `
		UPDATE extraction_edits
		SET value = '"UNPREVIEWED OVERWRITTEN SUMMARY"', updated_at = 2000
		WHERE paper_id = ? AND schema_id = 'paper_card' AND path = '/summary'
	`, src.ID); execErr != nil {
		t.Fatalf("concurrent update extraction_edits: %v", execErr)
	}

	if _, mergeErr := invokeOp[ops.PaperMergeOut](t, h.Reg, online, "paper.merge", ops.PaperMergeIn{
		WriteOpts: ops.WriteOpts{PlanToken: preview.PlanToken},
		KeepID:    keep.ID,
		SourceID:  src.ID,
		ExtractionEditResolutions: []library.MergeExtractionEditResolution{
			{SchemaID: "paper_card", Path: "/summary", Choice: library.ExtractionEditResolutionSource},
		},
	}); mergeErr == nil || mergeErr.Code != errs.CodePlanChanged {
		t.Fatalf("expected CodePlanChanged when extraction_edits changed after preview, got %v", mergeErr)
	}

	// Re-preview and merge cleanly; verify note_sources, supplement_notes, and OA evidence are preserved!
	freshPreview, err := invokeOp[ops.PaperMergeOut](t, h.Reg, online, "paper.merge", ops.PaperMergeIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		KeepID:    keep.ID,
		SourceID:  src.ID,
	})
	if err != nil || freshPreview.PlanToken == "" {
		t.Fatalf("fresh dryRun: %+v err=%v", freshPreview, err)
	}
	merged, err := invokeOp[ops.PaperMergeOut](t, h.Reg, online, "paper.merge", ops.PaperMergeIn{
		WriteOpts: ops.WriteOpts{PlanToken: freshPreview.PlanToken},
		KeepID:    keep.ID,
		SourceID:  src.ID,
		ExtractionEditResolutions: []library.MergeExtractionEditResolution{
			{SchemaID: "paper_card", Path: "/summary", Choice: library.ExtractionEditResolutionSource},
		},
	})
	if err != nil || merged.Paper == nil {
		t.Fatalf("fresh paper.merge commit: %+v err=%v", merged, err)
	}
	if merged.Paper.OpenAccessEvidence == nil || merged.Paper.OpenAccessEvidence.URL != "https://repo.example.org/oa.pdf" {
		t.Fatalf("expected OpenAccessEvidence preserved on merged keep paper, got %+v", merged.Paper.OpenAccessEvidence)
	}
	if _, hasSources := merged.Paper.Extra["note_sources"]; !hasSources {
		t.Fatalf("expected extra.note_sources preserved on keep after merge, got %+v", merged.Paper.Extra)
	}
	if _, hasSuppNotes := merged.Paper.Extra["supplement_notes"]; !hasSuppNotes {
		t.Fatalf("expected extra.supplement_notes preserved on keep after merge, got %+v", merged.Paper.Extra)
	}
	conv2, conv2Err := invokeOp[ops.NoteFromAttachmentOut](t, h.Reg, online, "note.from-attachment", ops.NoteFromAttachmentIn{
		AttachmentID: attOut.ID,
	})
	if conv2Err != nil || !conv2.AlreadyImported || conv2.Note.ID != conv1.Note.ID {
		t.Fatalf("expected moved markdown attachment conversion to dedup via preserved note_sources: conv2=%+v orig=%s err=%v",
			conv2, conv1.Note.ID, conv2Err)
	}
	if dlOut, dlErr := invokeOp[ops.PaperDownloadPDFOut](t, h.Reg, online, "paper.download-pdf", ops.PaperDownloadPDFIn{
		Selector: op.Selector{ID: keep.ID},
	}); dlErr != nil || !dlOut.Queued {
		t.Fatalf("expected paper.download-pdf on keep to succeed with preserved OA evidence, got %+v err=%v", dlOut, dlErr)
	}
}

func TestRegression_MetadataCandidatesPage1CitationDOIAndManualOverride(t *testing.T) {
	online := localOwnerOnlineCaller()
	var titleQueries atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/works/10.1145/cited-other-paper") || strings.HasPrefix(r.URL.RawPath, "/works/10.1145%2Fcited-other-paper"):
			_, _ = w.Write([]byte(`{"message":{"DOI":"10.1145/cited-other-paper","title":["Completely Unrelated Cited Paper From Footnote"],"issued":{"date-parts":[[2019]]}}}`))
		case strings.HasPrefix(r.URL.Path, "/works/10.1038/manual-doi") || strings.HasPrefix(r.URL.RawPath, "/works/10.1038%2Fmanual-doi"):
			_, _ = w.Write([]byte(`{"message":{"DOI":"10.1038/manual-doi","title":["Exact Paper Requested By Manual DOI"],"issued":{"date-parts":[[2024]]}}}`))
		case r.URL.Path == "/works" && r.URL.Query().Get("query.title") != "":
			titleQueries.Add(1)
			_, _ = w.Write([]byte(`{"message":{"items":[{"DOI":"10.5555/our-real-paper","title":["Our Novel Architecture for Graph Learning"],"issued":{"date-parts":[[2025]]}}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	priv := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	scCfg := scrape.SourceConfig{
		Enabled:          true,
		BaseURL:          srv.URL,
		HTTPClient:       srv.Client(),
		Privacy:          priv,
		DisableRateLimit: true,
		MaxRetries:       0,
	}
	idSc, titleSc := scrape.NewCrossrefScrapers(scCfg)
	scrapers := []scrape.Scraper{idSc, titleSc}

	h := newFullHarness(t, harnessOpts{
		Privacy:  priv,
		Scrapers: func(context.Context) []scrape.Scraper { return scrapers },
	})

	created, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
		Title:  "Our Novel Architecture for Graph Learning",
		Status: model.StatusNeedsReview,
		Extra: map[string]any{
			"needs_review_reason": "candidate identifiers failed first-page cross-check and no title match found",
			"identify": scrape.IdentifyResult{
				FirstPageText: "Our Novel Architecture for Graph Learning\nRelated work [1] doi:10.1145/cited-other-paper",
				DOIs:          []scrape.IdentifierCandidate{{Value: "10.1145/cited-other-paper"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}

	cands, err := invokeOp[ops.MetadataCandidatesOut](t, h.Reg, online, "metadata.candidates", ops.MetadataCandidatesIn{
		Selector: op.Selector{ID: created.ID},
	})
	if err != nil || len(cands.Candidates) == 0 {
		t.Fatalf("metadata.candidates: %+v err=%v", cands, err)
	}
	if cands.Candidates[0].DOI == "10.1145/cited-other-paper" {
		t.Fatalf("expected exact title match #1 and unverified page-1 citation DOI discarded, got %+v", cands.Candidates)
	}

	titleQueries.Store(0)
	manualOut, err := invokeOp[ops.MetadataCandidatesOut](t, h.Reg, online, "metadata.candidates", ops.MetadataCandidatesIn{
		Selector: op.Selector{ID: created.ID},
		DOI:      "10.1038/manual-doi",
	})
	if err != nil {
		t.Fatalf("metadata.candidates manual DOI: %v", err)
	}
	if gotTQ := titleQueries.Load(); gotTQ > 0 || len(manualOut.Candidates) != 1 || manualOut.Candidates[0].DOI != "10.1038/manual-doi" {
		t.Fatalf("manual DOI override leaked %d title queries or returned wrong candidates: %+v",
			gotTQ, manualOut.Candidates)
	}
}

func TestRegression_NoteFromAttachmentRejectsCSVAndResetExternalFieldsClearsOAEvidence(t *testing.T) {
	online := localOwnerOnlineCaller()
	dir := t.TempDir()
	sc := &captureDraftScraper{
		name:  "crossref",
		sends: scrape.QueryIdentifier,
		patch: scrape.Patch{
			Source: "crossref",
			Title:  "Clean Non-OA Record",
			DOI:    "10.1000/non-oa",
		},
	}
	h := newFullHarness(t, harnessOpts{
		AllowedDirs: []string{dir},
		Privacy:     privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
		Scrapers:    func(context.Context) []scrape.Scraper { return []scrape.Scraper{sc} },
	})

	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
		Title: "Paper With CSV Supplement",
		DOI:   "10.1000/non-oa",
		Extra: map[string]any{
			model.ExtraKeyOpenAccessPDFURL: "https://old.example.org/wrong.pdf",
			model.ExtraKeyOpenAccessEvidence: map[string]any{
				"url":       "https://old.example.org/wrong.pdf",
				"source":    "openalex",
				"criterion": model.OAEvidenceOpenAlexBestOALocation,
			},
		},
	})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}

	csvPath := filepath.Join(dir, "benchmark.csv")
	if wErr := os.WriteFile(csvPath, []byte("model,acc\nours,99.1\n"), 0o644); wErr != nil {
		t.Fatalf("write csv: %v", wErr)
	}
	csvAtt, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, online, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: p.ID},
		Path:     csvPath,
		Role:     "supplement",
	})
	if err != nil {
		t.Fatalf("attachment.import csv: %v", err)
	}
	if _, convErr := invokeOp[ops.NoteFromAttachmentOut](t, h.Reg, online, "note.from-attachment", ops.NoteFromAttachmentIn{
		AttachmentID: csvAtt.ID,
	}); convErr == nil {
		t.Fatalf("expected note.from-attachment to reject benchmark.csv (contentType=%q)", csvAtt.ContentType)
	}

	cands, err := invokeOp[ops.MetadataCandidatesOut](t, h.Reg, online, "metadata.candidates", ops.MetadataCandidatesIn{
		Selector: op.Selector{ID: p.ID},
	})
	if err != nil || len(cands.Candidates) == 0 {
		t.Fatalf("metadata.candidates: %+v err=%v", cands, err)
	}
	applied, err := invokeOp[ops.MetadataApplyOut](t, h.Reg, online, "metadata.apply", ops.MetadataApplyIn{
		WriteMeta:           op.WriteMeta{ExpectedRevision: &cands.PaperRevision},
		Selector:            op.Selector{ID: p.ID},
		Candidate:           cands.Candidates[0],
		ResetExternalFields: true,
	})
	if err != nil {
		t.Fatalf("metadata.apply: %v", err)
	}
	if _, stillHasOAEv := applied.Paper.Extra[model.ExtraKeyOpenAccessEvidence]; stillHasOAEv {
		t.Fatalf("ResetExternalFields left stale %q in paper.extra: %+v",
			model.ExtraKeyOpenAccessEvidence, applied.Paper.Extra[model.ExtraKeyOpenAccessEvidence])
	}
}

type opsStubScraper struct {
	name  string
	sends scrape.QueryKind
	fn    func(context.Context, scrape.Draft) (scrape.Patch, error)
}

func (s opsStubScraper) Name() string            { return s.name }
func (s opsStubScraper) Sends() scrape.QueryKind { return s.sends }
func (s opsStubScraper) Applies(d scrape.Draft) bool {
	if s.sends == scrape.QueryIdentifier {
		return d.DOI != "" || d.ArXivID != ""
	}
	return strings.TrimSpace(d.Title) != ""
}
func (s opsStubScraper) Scrape(ctx context.Context, d scrape.Draft) (scrape.Patch, error) {
	return s.fn(ctx, d)
}

func TestRegression_MetadataCandidatesCrossChecksPaperIdentifyArXivID(t *testing.T) {
	online := localOwnerOnlineCaller()
	priv := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	h := newFullHarness(t, harnessOpts{
		Privacy: priv,
		Scrapers: func(context.Context) []scrape.Scraper {
			return []scrape.Scraper{
				opsStubScraper{
					name:  "arxiv",
					sends: scrape.QueryIdentifier,
					fn: func(_ context.Context, d scrape.Draft) (scrape.Patch, error) {
						return scrape.Patch{
							Source:  "arxiv",
							ArXivID: d.ArXivID,
							Title:   "Deep Residual Learning for Image Recognition",
						}, nil
					},
				},
				opsStubScraper{
					name:  "crossref",
					sends: scrape.QueryTitle,
					fn: func(_ context.Context, _ scrape.Draft) (scrape.Patch, error) {
						return scrape.Patch{
							Source: "crossref",
							Title:  "Attention Is All You Need",
							DOI:    "10.5555/3295222.3295349",
						}, nil
					},
				},
			}
		},
	})

	created := &model.Paper{
		Title:        "Attention Is All You Need",
		ArXivID:      "1512.03385",
		Status:       model.StatusNeedsReview,
		FieldSources: map[string]string{"arxiv_id": scrape.SourceIdentify},
		Extra: map[string]any{
			"identify": scrape.IdentifyResult{
				FirstPageText: "Attention Is All You Need\nWe build upon ResNet (1512.03385).",
			},
		},
	}
	if err := h.Library.CreatePaper(context.Background(), created); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}

	cands, err := invokeOp[ops.MetadataCandidatesOut](t, h.Reg, online, "metadata.candidates", ops.MetadataCandidatesIn{
		Selector: op.Selector{ID: created.ID},
	})
	if err != nil {
		t.Fatalf("metadata.candidates: %v", err)
	}
	for _, cand := range cands.Candidates {
		if cand.ArXivID == "1512.03385" {
			t.Fatalf("expected unverified identify paper.ArXivID candidate to fail TitleMatchesFirstPage cross-check, got %+v", cands.Candidates)
		}
	}
	if len(cands.Candidates) != 1 || cands.Candidates[0].DOI != "10.5555/3295222.3295349" {
		t.Fatalf("expected only title match candidate, got %+v", cands.Candidates)
	}
}
