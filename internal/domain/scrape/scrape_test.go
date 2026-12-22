package scrape

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func samplePDFPath(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
}

func TestIdentifySamplePDFAndIdlePDFium(t *testing.T) {
	ctx := context.Background()
	ext := NewIdlePDFium(60 * time.Millisecond)
	defer func() {
		if err := ext.Close(); err != nil {
			t.Errorf("IdlePDFium.Close: %v", err)
		}
	}()

	res, err := Identify(ctx, ext, samplePDFPath(t), IdentifyOptions{})
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if !res.HasTextLayer {
		t.Fatalf("HasTextLayer = false, want true")
	}
	if res.PageCount != 2 {
		t.Errorf("PageCount = %d, want 2", res.PageCount)
	}
	if res.PrimaryDOI() != "10.1145/3442188.3445922" {
		t.Errorf("PrimaryDOI() = %q, want 10.1145/3442188.3445922", res.PrimaryDOI())
	}
	if res.PrimaryArXiv() != "2401.12345" {
		t.Errorf("PrimaryArXiv() = %q, want 2401.12345", res.PrimaryArXiv())
	}
	wantTitle := "Efficient Pure-Go Extraction of Academic Identifiers from PDFs"
	if res.BestTitle() != wantTitle {
		t.Errorf("BestTitle() = %q, want %q", res.BestTitle(), wantTitle)
	}

	// Verify IdlePDFium automatically closes after idle timeout.
	deadline := time.Now().Add(2 * time.Second)
	for ext.Active() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if ext.Active() {
		t.Fatalf("IdlePDFium remained active past idle timeout")
	}
}

func TestIdentifyFilenameFallback(t *testing.T) {
	page := pdftext.Page{
		Number: 1,
		Text:   "Some paper without watermark in text.\n1 Introduction\nWe study attention.",
	}
	res := IdentifyFromPage("2401.12345v2.pdf", page, pdftext.DocumentMetadata{}, 8)
	if res.PrimaryArXiv() != "2401.12345" {
		t.Fatalf("PrimaryArXiv() = %q, want 2401.12345", res.PrimaryArXiv())
	}
	if len(res.ArXivIDs) == 0 || res.ArXivIDs[0].Origin != OriginFilename {
		t.Errorf("expected OriginFilename, got %+v", res.ArXivIDs)
	}
}

func TestTitleSimilarityAndCrossCheck(t *testing.T) {
	if sim := TitleSimilarity("Attention Is All You Need", "Attention Is All You Need*"); sim < 0.99 {
		t.Errorf("expected ~1.0, got %f", sim)
	}
	if sim := TitleSimilarity("Efﬁcient Self-\nSupervised Learning", "Efficient Self-Supervised Learning"); sim < 0.95 {
		t.Errorf("expected >= 0.95 with ligature/hyphen fix, got %f", sim)
	}

	// Wrong cited DOI on page 1 must fail cross-check against paper's actual title.
	page1 := "Deep Residual Learning for Image Recognition\nKaiming He, Xiangyu Zhang\nAbstract\nIn this paper we compare with prior work (doi: 10.1000/other).\n"
	score, ok := TitleMatchesFirstPage("Unrelated Genomics Survey", "Deep Residual Learning for Image Recognition", page1, DefaultIdentifierCrossCheckThreshold)
	if ok {
		t.Fatalf("expected unrelated title to fail cross-check, got score=%f", score)
	}

	// Valid title matches even if GuessTitle was empty, when present at top of page 1.
	score, ok = TitleMatchesFirstPage("Deep Residual Learning for Image Recognition", "", page1, DefaultIdentifierCrossCheckThreshold)
	if !ok {
		t.Fatalf("expected valid title to match top of page 1, got score=%f", score)
	}
}

func TestMergePatchesRules(t *testing.T) {
	y2023 := 2023
	y2024 := 2024
	existing := &model.Paper{
		ID:    "p1",
		Type:  "preprint",
		Title: "My Custom Locked Title",
		Year:  &y2023,
		Venue: "arXiv",
		FieldSources: map[string]string{
			FieldTitle: SourceUser,
			FieldYear:  SourceArXiv,
			FieldVenue: SourceArXiv,
		},
	}

	arxivPatch := Patch{
		Source:     SourceArXiv,
		IsPreprint: true,
		Type:       "preprint",
		Title:      "Original Preprint Title",
		Abstract:   "An informative abstract.",
		Year:       &y2023,
		Venue:      "arXiv",
		ArXivID:    "2301.00001",
		DOI:        "10.1145/1234567",
	}
	crossrefPatch := Patch{
		Source:    SourceCrossref,
		Type:      "conference",
		Title:     "Published Conference Title",
		Year:      &y2024,
		Date:      "2024-06-01",
		Venue:     "Proceedings of the ACM Conference",
		Pages:     "10-20",
		Publisher: "ACM",
		DOI:       "10.1145/1234567",
		Creators: []model.Creator{
			{Family: "He", Given: "Kaiming", Role: "author"},
		},
	}

	merged := MergePatches(existing, []Patch{arxivPatch, crossrefPatch}, DefaultMergeConfig())

	// User-locked title must not be overwritten.
	if merged.Title != "My Custom Locked Title" {
		t.Errorf("Title = %q, want user-locked value preserved", merged.Title)
	}
	if merged.FieldSources[FieldTitle] != SourceUser {
		t.Errorf("FieldSources[title] = %q, want user", merged.FieldSources[FieldTitle])
	}

	// Formal publication fields from Crossref override arXiv preprint fields.
	if merged.Type != "conference" || merged.Venue != "Proceedings of the ACM Conference" {
		t.Errorf("Type/Venue = %q/%q, want conference/ACM proceedings", merged.Type, merged.Venue)
	}
	if merged.Year == nil || *merged.Year != 2024 {
		t.Errorf("Year = %v, want 2024", merged.Year)
	}
	if merged.FieldSources[FieldVenue] != SourceCrossref || merged.FieldSources[FieldYear] != SourceCrossref {
		t.Errorf("expected crossref in FieldSources, got %+v", merged.FieldSources)
	}

	// Abstract comes from arXiv because Crossref omitted it.
	if merged.Abstract != "An informative abstract." || merged.FieldSources[FieldAbstract] != SourceArXiv {
		t.Errorf("Abstract = %q (src=%q), want arXiv abstract", merged.Abstract, merged.FieldSources[FieldAbstract])
	}

	// arXiv ID is preserved even after formal publication update.
	if merged.ArXivID != "2301.00001" {
		t.Errorf("ArXivID = %q, want 2301.00001 preserved", merged.ArXivID)
	}
}

type memApplier struct {
	calls int
	last  Patch
}

func (m *memApplier) ApplyPatch(_ context.Context, _ string, patch Patch) error {
	m.calls++
	m.last = patch
	return nil
}

func TestArXivAndCrossrefOrchestratorFlow(t *testing.T) {
	var hits atomic.Int64
	var sawMailto atomic.Bool

	arxivSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2305.01234v2</id>
    <published>2023-05-02T10:00:00Z</published>
    <title>Graph Retrieval for Scientific Literature</title>
    <summary>We propose graph retrieval.</summary>
    <author><name>Ada Lovelace</name></author>
    <arxiv:doi>10.1145/9999999</arxiv:doi>
    <link title="pdf" href="https://arxiv.org/pdf/2305.01234v2" type="application/pdf"/>
  </entry>
</feed>`)
	}))
	defer arxivSrv.Close()

	var crossrefCalls atomic.Int64
	crossrefSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		n := crossrefCalls.Add(1)
		if r.URL.Query().Get("mailto") != "" {
			sawMailto.Store(true)
		}
		// Simulate one transient 429 before succeeding.
		if n == 1 && r.URL.Path == "/works/10.1145/9999999" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		switch r.URL.Path {
		case "/works/10.1000/wrong":
			_, _ = fmt.Fprint(w, `{"status":"ok","message":{"DOI":"10.1000/wrong","type":"journal-article","title":["Completely Different Biology Paper"],"issued":{"date-parts":[[2018]]}}}`)
		case "/works/10.1145/9999999":
			_, _ = fmt.Fprint(w, `{"status":"ok","message":{"DOI":"10.1145/9999999","type":"proceedings-paper","title":["Graph Retrieval for Scientific Literature"],"container-title":["Proceedings of SIGIR 2024"],"short-container-title":["SIGIR"],"publisher":"ACM","page":"1-10","issued":{"date-parts":[[2024,7,14]]},"author":[{"given":"Ada","family":"Lovelace"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer crossrefSrv.Close()

	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	applier := &memApplier{}

	arxivID, arxivTitle := NewArXivScrapers(SourceConfig{
		Enabled:     true,
		BaseURL:     arxivSrv.URL,
		MinInterval: time.Millisecond,
		MaxRetries:  1,
		BaseBackoff: 5 * time.Millisecond,
		Privacy:     mgr,
	})
	crID, crTitle := NewCrossrefScrapers(SourceConfig{
		Enabled:     true,
		BaseURL:     crossrefSrv.URL,
		MinInterval: time.Millisecond,
		MaxRetries:  2,
		BaseBackoff: 5 * time.Millisecond,
		Privacy:     mgr,
	})

	orch := NewOrchestrator(OrchestratorConfig{
		Privacy:  mgr,
		Scrapers: []Scraper{crID, arxivID, crTitle, arxivTitle},
		Applier:  applier,
	})

	// 1. Offline mode: zero HTTP requests, stays draft.
	mgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeOffline))
	idRes := IdentifyFromPage("2305.01234.pdf", pdftext.Page{
		Number: 1,
		Text:   "Graph Retrieval for Scientific Literature\nAda Lovelace\nWe cite prior work 10.1000/wrong.\n",
		Lines: []pdftext.Line{
			{Text: "Graph Retrieval for Scientific Literature", FontSize: 18, Rect: pdftext.Rect{Top: 700, Bottom: 682}},
		},
	}, pdftext.DocumentMetadata{}, 10)

	outOffline, err := orch.ScrapeIdentified(context.Background(), idRes, &model.Paper{ID: "p-off"})
	if err != nil {
		t.Fatalf("offline ScrapeIdentified: %v", err)
	}
	if !outOffline.PrivacyBlocked || outOffline.Status != model.StatusDraft || hits.Load() != 0 {
		t.Fatalf("expected offline block with 0 hits, got blocked=%v status=%s hits=%d", outOffline.PrivacyBlocked, outOffline.Status, hits.Load())
	}

	// 2. Private paper in IdentifiersAndTitle: zero HTTP requests.
	mgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	beforeHits := hits.Load()
	outPriv, err := orch.ScrapeIdentified(context.Background(), idRes, &model.Paper{ID: "p-priv", Private: true})
	if err != nil {
		t.Fatalf("private ScrapeIdentified: %v", err)
	}
	if !outPriv.PrivacyBlocked || hits.Load() != beforeHits {
		t.Fatalf("expected private paper blocked with 0 hits")
	}

	// 3. Online: wrong DOI on page 1 is rejected; arXiv ID succeeds and discovers real DOI;
	// Crossref recovers from 429 and upgrades venue/year while preserving arxiv_id.
	outOK, err := orch.ScrapeIdentified(context.Background(), idRes, &model.Paper{ID: "p-ok"})
	if err != nil {
		t.Fatalf("online ScrapeIdentified: %v", err)
	}
	if outOK.Status != model.StatusOK {
		t.Fatalf("Status = %q, want ok (reason=%q)", outOK.Status, outOK.NeedsReviewReason)
	}
	if len(outOK.RejectedDOIs) != 1 || outOK.RejectedDOIs[0] != "10.1000/wrong" {
		t.Errorf("RejectedDOIs = %v, want [10.1000/wrong]", outOK.RejectedDOIs)
	}
	if outOK.Patch.DOI != "10.1145/9999999" {
		t.Errorf("DOI = %q, want 10.1145/9999999", outOK.Patch.DOI)
	}
	if outOK.Patch.ArXivID != "2305.01234" {
		t.Errorf("ArXivID = %q, want 2305.01234", outOK.Patch.ArXivID)
	}
	if outOK.Patch.VenueShort != "SIGIR" || outOK.Patch.Year == nil || *outOK.Patch.Year != 2024 {
		t.Errorf("expected SIGIR 2024, got venueShort=%q year=%v", outOK.Patch.VenueShort, outOK.Patch.Year)
	}
	if sawMailto.Load() {
		t.Errorf("Crossref request unexpectedly included mailto parameter")
	}
	if applier.calls != 1 {
		t.Errorf("applier.calls = %d, want 1", applier.calls)
	}

	// 4. Scanned PDF with filename arXiv ID must NOT auto-match.
	scanID := IdentifyFromPage("2305.01234.pdf", pdftext.Page{Number: 1, Text: ""}, pdftext.DocumentMetadata{}, 5)
	outScan, err := orch.ScrapeIdentified(context.Background(), scanID, &model.Paper{ID: "p-scan"})
	if err != nil {
		t.Fatalf("scan ScrapeIdentified: %v", err)
	}
	if outScan.Status == model.StatusOK {
		t.Fatalf("scanned PDF must not auto-match to ok")
	}

	// 5. IdentifiersOnly mode must skip title-only search.
	mgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	noIdentID := IdentifyFromPage("paper.pdf", pdftext.Page{
		Number: 1,
		Text:   "Graph Retrieval for Scientific Literature\nAbstract\nNo DOI or arXiv here.",
		Lines: []pdftext.Line{
			{Text: "Graph Retrieval for Scientific Literature", FontSize: 18, Rect: pdftext.Rect{Top: 700, Bottom: 682}},
		},
	}, pdftext.DocumentMetadata{}, 4)
	beforeHits = hits.Load()
	outIDOnly, err := orch.ScrapeIdentified(context.Background(), noIdentID, &model.Paper{ID: "p-idonly"})
	if err != nil {
		t.Fatalf("identifiers-only ScrapeIdentified: %v", err)
	}
	if hits.Load() != beforeHits {
		t.Errorf("identifiers-only mode sent %d title requests, want 0", hits.Load()-beforeHits)
	}
	if outIDOnly.Status == model.StatusOK {
		t.Errorf("expected non-ok status in identifiers-only without identifiers, got %q", outIDOnly.Status)
	}

	// Error classification check (401 -> needs_user, 404 -> permanent).
	if got := ErrorClass(&ScrapeError{Class: model.ErrNeedsUser, Code: 401}); got != model.ErrNeedsUser {
		t.Errorf("ErrorClass(401) = %q, want needs_user", got)
	}
	if got := ErrorClass(errors.Join(ErrNotFound)); got != model.ErrPermanent {
		t.Errorf("ErrorClass(ErrNotFound) = %q, want permanent", got)
	}
}

func TestMergePatchesFormalClearsPreprintShortAndKeepsFullAuthors(t *testing.T) {
	y2015 := 2015
	y2016 := 2016
	// Simulate 150 authors from arXiv vs truncated 100 authors from OpenAlex.
	fullAuthors := make([]model.Creator, 150)
	for i := range fullAuthors {
		fullAuthors[i] = model.Creator{Family: fmt.Sprintf("Author%d", i), Given: "A", Role: "author"}
	}
	truncatedAuthors := fullAuthors[:100]

	arx := Patch{
		Source:     SourceArXiv,
		IsPreprint: true,
		Type:       "preprint",
		Title:      "Deep Residual Learning",
		Year:       &y2015,
		Venue:      "arXiv",
		VenueShort: "arXiv",
		ArXivID:    "1512.03385",
		Creators:   fullAuthors,
	}
	oa := Patch{
		Source:   SourceOpenAlex,
		Type:     "preprint",
		Venue:    "arXiv",
		Creators: truncatedAuthors,
	}
	cr := Patch{
		Source:   SourceCrossref,
		Type:     "conference",
		Title:    "Deep Residual Learning",
		Year:     &y2016,
		Venue:    "2016 IEEE Conference on Computer Vision and Pattern Recognition (CVPR)",
		DOI:      "10.1109/cvpr.2016.90",
		Creators: fullAuthors,
	}

	merged := MergePatches(nil, []Patch{arx, oa, cr}, DefaultMergeConfig())
	if merged.VenueShort != "" {
		t.Errorf("VenueShort = %q, want cleared after formal venue replaced arXiv", merged.VenueShort)
	}
	if _, ok := merged.FieldSources[FieldVenueShort]; ok {
		t.Errorf("FieldSources[venue_short] should be deleted, got %q", merged.FieldSources[FieldVenueShort])
	}
	if len(merged.Creators) != 150 {
		t.Errorf("len(Creators) = %d, want 150 (must not truncate to OpenAlex's 100)", len(merged.Creators))
	}
}

type staticTitleScraper struct {
	name  string
	kind  QueryKind
	patch Patch
	err   error
}

func (s *staticTitleScraper) Name() string     { return s.name }
func (s *staticTitleScraper) Sends() QueryKind { return s.kind }
func (s *staticTitleScraper) Applies(d Draft) bool {
	if s.kind == QueryIdentifier {
		return d.DOI != "" || d.ArXivID != ""
	}
	return d.Title != ""
}
func (s *staticTitleScraper) Scrape(_ context.Context, _ Draft) (Patch, error) {
	if s.err != nil {
		return Patch{}, s.err
	}
	return s.patch, nil
}

func TestK04_TitleSearchConflictingDOIsMustNotMerge(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	y2023 := 2023
	y2024 := 2024

	crTitle := &staticTitleScraper{
		name: SourceCrossref,
		kind: QueryTitle,
		patch: Patch{
			Source: SourceCrossref,
			Type:   "article",
			Title:  "Graph Neural Reasoning",
			Year:   &y2023,
			Venue:  "Journal A",
			DOI:    "10.1000/a",
		},
	}
	s2Title := &staticTitleScraper{
		name: SourceSemanticScholar,
		kind: QueryTitle,
		patch: Patch{
			Source:   SourceSemanticScholar,
			Type:     "article",
			Title:    "Graph Neural Reasoning",
			Year:     &y2024,
			Abstract: "Abstract of work B",
			DOI:      "10.1000/b",
		},
	}
	applier := &memApplier{}
	orch := NewOrchestrator(OrchestratorConfig{
		Privacy:  mgr,
		Scrapers: []Scraper{crTitle, s2Title},
		Applier:  applier,
	})

	out, err := orch.ScrapeDraft(context.Background(), Draft{
		PaperID: "p-conflict",
		Title:   "Graph Neural Reasoning",
	}, &model.Paper{ID: "p-conflict", Title: "Graph Neural Reasoning", Status: model.StatusDraft})
	if err != nil {
		t.Fatalf("ScrapeDraft: %v", err)
	}
	if out.Status != model.StatusNeedsReview {
		t.Fatalf("Status = %q (doi=%q venue=%q abstract=%q), want %q",
			out.Status, out.Patch.DOI, out.Patch.Venue, out.Patch.Abstract, model.StatusNeedsReview)
	}
	if out.Patch.DOI != "" || out.Patch.Venue != "" || out.Patch.Abstract != "" {
		t.Fatalf("conflicting works leaked into merged Patch: %+v", out.Patch)
	}
	if out.NeedsReviewReason == "" {
		t.Fatalf("expected NeedsReviewReason to be set")
	}

	// Direct MergePatches must also refuse to mix patches with conflicting formal DOIs.
	merged := MergePatches(nil, []Patch{crTitle.patch, s2Title.patch}, DefaultMergeConfig())
	if merged.Abstract != "" {
		t.Fatalf("MergePatches mixed abstract from conflicting DOI 10.1000/b into 10.1000/a: %+v", merged)
	}

	// Conflicting arXiv IDs with identical title must also stay needs_review.
	ax1 := &staticTitleScraper{
		name: SourceArXiv,
		kind: QueryTitle,
		patch: Patch{
			Source:     SourceArXiv,
			Type:       "preprint",
			IsPreprint: true,
			Title:      "Homonymous Preprint",
			ArXivID:    "2301.00001",
			Venue:      "arXiv",
		},
	}
	s2Ax2 := &staticTitleScraper{
		name: SourceSemanticScholar,
		kind: QueryTitle,
		patch: Patch{
			Source:     SourceSemanticScholar,
			Type:       "preprint",
			IsPreprint: true,
			Title:      "Homonymous Preprint",
			ArXivID:    "2405.99999",
			Abstract:   "Second paper abstract",
		},
	}
	orchAx := NewOrchestrator(OrchestratorConfig{
		Privacy:  mgr,
		Scrapers: []Scraper{ax1, s2Ax2},
	})
	outAx, err := orchAx.ScrapeDraft(context.Background(), Draft{Title: "Homonymous Preprint"}, nil)
	if err != nil {
		t.Fatalf("ScrapeDraft arXiv conflict: %v", err)
	}
	if outAx.Status != model.StatusNeedsReview || outAx.Patch.Abstract != "" {
		t.Fatalf("conflicting arXiv IDs merged: status=%q patch=%+v", outAx.Status, outAx.Patch)
	}

	// Phase 1C venue enrichment must not merge a homonym with a conflicting formal DOI.
	arxID := &staticTitleScraper{
		name: SourceArXiv,
		kind: QueryIdentifier,
		patch: Patch{
			Source:     SourceArXiv,
			Type:       "preprint",
			IsPreprint: true,
			Title:      "Exact Title Match",
			ArXivID:    "2305.01234",
			DOI:        "10.1000/a",
			Creators:   []model.Creator{{Family: "Smith", Given: "Alice", Role: "author"}},
		},
	}
	dblpHomonym := &staticTitleScraper{
		name: SourceDBLP,
		kind: QueryTitle,
		patch: Patch{
			Source:     SourceDBLP,
			Type:       "conference",
			Title:      "Exact Title Match",
			Venue:      "Wrong Conference",
			VenueShort: "WRONG",
			DOI:        "10.1000/b",
			Creators:   []model.Creator{{Family: "Jones", Given: "Bob", Role: "author"}},
		},
	}
	orch1C := NewOrchestrator(OrchestratorConfig{
		Privacy:  mgr,
		Scrapers: []Scraper{arxID, dblpHomonym},
	})
	out1C, err := orch1C.ScrapeDraft(context.Background(), Draft{ArXivID: "2305.01234", Title: "Exact Title Match"}, nil)
	if err != nil {
		t.Fatalf("ScrapeDraft Phase 1C: %v", err)
	}
	if out1C.Patch.DOI != "10.1000/a" || out1C.Patch.VenueShort == "WRONG" {
		t.Fatalf("Phase 1C merged homonym with conflicting DOI: %+v", out1C.Patch)
	}

	// Verify Candidates on ScrapeOutcome contains the 2 distinct clusters uncontaminated.
	if len(out.Candidates) != 2 {
		t.Fatalf("len(out.Candidates) = %d, want 2", len(out.Candidates))
	}
	for _, c := range out.Candidates {
		switch c.DOI {
		case "10.1000/a":
			if c.Venue != "Journal A" || c.Abstract != "" {
				t.Errorf("candidate 10.1000/a contaminated: %+v", c)
			}
		case "10.1000/b":
			if c.Abstract != "Abstract of work B" || c.Venue != "" {
				t.Errorf("candidate 10.1000/b contaminated: %+v", c)
			}
		default:
			t.Errorf("unexpected candidate DOI %q", c.DOI)
		}
	}

	// Positive: same paper (arXiv preprint + Crossref formal with matching authors) merges to ok.
	preTitle := &staticTitleScraper{
		name: SourceArXiv,
		kind: QueryTitle,
		patch: Patch{
			Source:     SourceArXiv,
			Type:       "preprint",
			IsPreprint: true,
			Title:      "Unified Graph Learning",
			Year:       &y2023,
			Venue:      "arXiv",
			ArXivID:    "2305.01234",
			Abstract:   "Preprint abstract",
			Creators:   []model.Creator{{Family: "Lovelace", Given: "Ada", Role: "author"}},
		},
	}
	pubTitle := &staticTitleScraper{
		name: SourceCrossref,
		kind: QueryTitle,
		patch: Patch{
			Source:   SourceCrossref,
			Type:     "conference",
			Title:    "Unified Graph Learning",
			Year:     &y2024,
			Venue:    "SIGIR",
			DOI:      "10.1145/9999999",
			Creators: []model.Creator{{Family: "Lovelace", Given: "Ada", Role: "author"}},
		},
	}
	for _, order := range [][]Scraper{{preTitle, pubTitle}, {pubTitle, preTitle}} {
		orchSame := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: order})
		outSame, err := orchSame.ScrapeDraft(context.Background(), Draft{Title: "Unified Graph Learning"}, nil)
		if err != nil {
			t.Fatalf("ScrapeDraft same work: %v", err)
		}
		if outSame.Status != model.StatusOK || outSame.Patch.DOI != "10.1145/9999999" ||
			outSame.Patch.ArXivID != "2305.01234" || outSame.Patch.Abstract != "Preprint abstract" ||
			outSame.Patch.Venue != "SIGIR" {
			t.Fatalf("expected clean merge of preprint+formal, got status=%q patch=%+v", outSame.Status, outSame.Patch)
		}
	}

	// Identifier-less homonyms with disjoint authors must NOT merge.
	noID1 := &staticTitleScraper{
		name: SourceDBLP,
		kind: QueryTitle,
		patch: Patch{
			Source:   SourceDBLP,
			Type:     "conference",
			Title:    "Ambiguous No-ID Title",
			Year:     &y2023,
			Venue:    "Conf A",
			Creators: []model.Creator{{Family: "Smith", Given: "Alice", Role: "author"}},
		},
	}
	noID2 := &staticTitleScraper{
		name: SourceSemanticScholar,
		kind: QueryTitle,
		patch: Patch{
			Source:   SourceSemanticScholar,
			Type:     "article",
			Title:    "Ambiguous No-ID Title",
			Year:     &y2023,
			Abstract: "Abstract B",
			Creators: []model.Creator{{Family: "Jones", Given: "Bob", Role: "author"}},
		},
	}
	orchNoID := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: []Scraper{noID1, noID2}})
	outNoID, err := orchNoID.ScrapeDraft(context.Background(), Draft{Title: "Ambiguous No-ID Title"}, nil)
	if err != nil {
		t.Fatalf("ScrapeDraft no-ID conflict: %v", err)
	}
	if outNoID.Status != model.StatusNeedsReview || len(outNoID.Candidates) != 2 {
		t.Fatalf("expected needs_review with 2 candidates for disjoint-author homonyms, got status=%q candidates=%d", outNoID.Status, len(outNoID.Candidates))
	}
}

func TestS1_ExistingReliableIdentifiersParticipateInConflictCheck(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	title := "Sample publication"

	// 1. Existing Crossref DOI (not user-locked) + conflicting title hit B -> must NOT mix Venue A with Abstract B.
	existingDOI := &model.Paper{
		ID:           "p-doi",
		Title:        title,
		DOI:          "10.1000/a",
		Venue:        "Venue A",
		Status:       model.StatusOK,
		FieldSources: map[string]string{FieldDOI: SourceCrossref, FieldVenue: SourceCrossref},
	}
	scB := &staticTitleScraper{
		name: SourceSemanticScholar,
		kind: QueryTitle,
		patch: Patch{
			Source:   SourceSemanticScholar,
			Title:    title,
			DOI:      "10.1000/b",
			Abstract: "Abstract B",
		},
	}
	orchDOI := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: []Scraper{scB}})
	outDOI, err := orchDOI.ScrapeDraft(context.Background(), Draft{PaperID: "p-doi", Title: title, DOI: existingDOI.DOI}, existingDOI)
	if err != nil {
		t.Fatalf("ScrapeDraft existing DOI: %v", err)
	}
	if outDOI.Status != model.StatusNeedsReview {
		t.Fatalf("existing DOI conflict: status=%q doi=%q venue=%q abstract=%q, want needs_review",
			outDOI.Status, outDOI.Patch.DOI, outDOI.Patch.Venue, outDOI.Patch.Abstract)
	}
	if outDOI.Patch.Abstract != "" || outDOI.Patch.DOI != "" || outDOI.Patch.Venue != "" {
		t.Fatalf("existing DOI conflict leaked fields into patch: %+v", outDOI.Patch)
	}
	if len(outDOI.Candidates) != 1 || outDOI.Candidates[0].DOI != "10.1000/b" || outDOI.Candidates[0].Venue != "" {
		t.Fatalf("expected isolated replacement candidate for 10.1000/b without Venue A, got %+v", outDOI.Candidates)
	}

	// Direct MergePatches must also guard reliable existing DOI/arXiv/PMID.
	mergedDirect := MergePatches(existingDOI, []Patch{scB.patch}, DefaultMergeConfig())
	if mergedDirect.Abstract != "" {
		t.Fatalf("MergePatches mixed Abstract B into existing non-user Crossref DOI 10.1000/a: %+v", mergedDirect)
	}

	// 2. Existing arXiv ID (not user-locked) vs conflicting arXiv ID.
	existingAx := &model.Paper{
		ID:           "p-ax",
		Title:        title,
		ArXivID:      "2301.00001",
		Venue:        "arXiv",
		FieldSources: map[string]string{FieldArXivID: SourceArXiv, FieldVenue: SourceArXiv},
	}
	scAx2 := &staticTitleScraper{
		name: SourceOpenAlex,
		kind: QueryTitle,
		patch: Patch{
			Source:   SourceOpenAlex,
			Title:    title,
			ArXivID:  "2402.00002",
			Abstract: "Different arXiv abstract",
		},
	}
	orchAx := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: []Scraper{scAx2}})
	outAx, err := orchAx.ScrapeDraft(context.Background(), Draft{PaperID: "p-ax", Title: title, ArXivID: existingAx.ArXivID}, existingAx)
	if err != nil {
		t.Fatalf("ScrapeDraft existing arXiv: %v", err)
	}
	if outAx.Status != model.StatusNeedsReview || outAx.Patch.Abstract != "" {
		t.Fatalf("existing arXiv conflict merged: status=%q patch=%+v", outAx.Status, outAx.Patch)
	}

	// 3. Existing PMID (not user-locked) vs conflicting PMID.
	existingPMID := &model.Paper{
		ID:           "p-pmid",
		Title:        title,
		PMID:         "111111",
		Venue:        "Journal A",
		FieldSources: map[string]string{FieldPMID: SourceOpenAlex, FieldVenue: SourceOpenAlex},
	}
	scPMID2 := &staticTitleScraper{
		name: SourceSemanticScholar,
		kind: QueryTitle,
		patch: Patch{
			Source:   SourceSemanticScholar,
			Title:    title,
			PMID:     "222222",
			Abstract: "Different PMID abstract",
		},
	}
	orchPMID := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: []Scraper{scPMID2}})
	outPMID, err := orchPMID.ScrapeDraft(context.Background(), Draft{PaperID: "p-pmid", Title: title}, existingPMID)
	if err != nil {
		t.Fatalf("ScrapeDraft existing PMID: %v", err)
	}
	if outPMID.Status != model.StatusNeedsReview || outPMID.Patch.Abstract != "" {
		t.Fatalf("existing PMID conflict merged: status=%q patch=%+v", outPMID.Status, outPMID.Patch)
	}
}

func TestS2_SingleSourceTiedConflictingCandidatesPreserved(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	const title = "Identical Homonymous Monograph"

	for _, reversed := range []bool{false, true} {
		items := []string{
			`{"DOI":"10.1000/a","type":"journal-article","title":["Identical Homonymous Monograph"],"container-title":["Venue A"],"issued":{"date-parts":[[2024]]}}`,
			`{"DOI":"10.1000/b","type":"journal-article","title":["Identical Homonymous Monograph"],"abstract":"Abstract B","issued":{"date-parts":[[2024]]}}`,
		}
		if reversed {
			items[0], items[1] = items[1], items[0]
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/works" {
				_, _ = fmt.Fprintf(w, `{"status":"ok","message":{"items":[%s,%s]}}`, items[0], items[1])
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))

		crID, crTitle := NewCrossrefScrapers(SourceConfig{
			Enabled:          true,
			BaseURL:          srv.URL,
			DisableRateLimit: true,
			MaxRetries:       0,
			Privacy:          mgr,
		})
		orch := NewOrchestrator(OrchestratorConfig{
			Privacy:  mgr,
			Scrapers: []Scraper{crID, crTitle},
		})
		out, err := orch.ScrapeDraft(context.Background(), Draft{Title: title}, nil)
		srv.Close()
		if err != nil {
			t.Fatalf("reversed=%v ScrapeDraft: %v", reversed, err)
		}
		if out.Status != model.StatusNeedsReview {
			t.Fatalf("reversed=%v Status = %q (doi=%q), want needs_review when single source returns tied conflicting DOIs",
				reversed, out.Status, out.Patch.DOI)
		}
		if len(out.Candidates) != 2 {
			t.Fatalf("reversed=%v len(Candidates) = %d, want 2 (%+v)", reversed, len(out.Candidates), out.Candidates)
		}
		gotDOIs := map[string]bool{}
		for _, c := range out.Candidates {
			gotDOIs[c.DOI] = true
		}
		if !gotDOIs["10.1000/a"] || !gotDOIs["10.1000/b"] {
			t.Fatalf("reversed=%v expected both 10.1000/a and 10.1000/b in Candidates, got %+v", reversed, out.Candidates)
		}
	}
}

func TestS3_MultiSourceAndNonTransitiveClustering(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	const title = "Sample publication"
	y2024 := 2024

	// 1. Three compatible sources with no strong identifiers must merge to ok.
	var threeSources []Scraper
	for _, src := range []string{SourceCrossref, SourceDBLP, SourceOpenAlex} {
		threeSources = append(threeSources, &staticTitleScraper{
			name: src,
			kind: QueryTitle,
			patch: Patch{
				Source:   src,
				Title:    title,
				Year:     &y2024,
				Creators: []model.Creator{{Given: "Ada", Family: "Lee", Role: "author"}},
			},
		})
	}
	orch3 := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: threeSources})
	out3, err := orch3.ScrapeDraft(context.Background(), Draft{Title: title}, nil)
	if err != nil {
		t.Fatalf("three sources ScrapeDraft: %v", err)
	}
	if out3.Status != model.StatusOK {
		t.Fatalf("three compatible sources: status=%q candidates=%d reason=%q, want ok",
			out3.Status, len(out3.Candidates), out3.NeedsReviewReason)
	}

	// 2. Non-transitive author bridge (A~B, B~C, A!~C) must stay needs_review in all permutations.
	a := &staticTitleScraper{name: SourceCrossref, kind: QueryTitle, patch: Patch{Source: SourceCrossref, Title: title, Year: &y2024, Creators: []model.Creator{{Given: "Alice", Family: "Smith", Role: "author"}}}}
	b := &staticTitleScraper{name: SourceDBLP, kind: QueryTitle, patch: Patch{Source: SourceDBLP, Title: title, Year: &y2024}}
	c := &staticTitleScraper{name: SourceOpenAlex, kind: QueryTitle, patch: Patch{Source: SourceOpenAlex, Title: title, Year: &y2024, Creators: []model.Creator{{Given: "Bob", Family: "Jones", Role: "author"}}}}
	perms := [][]Scraper{
		{a, b, c}, {a, c, b}, {b, a, c}, {b, c, a}, {c, a, b}, {c, b, a},
	}
	for i, perm := range perms {
		orchNT := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: perm})
		outNT, err := orchNT.ScrapeDraft(context.Background(), Draft{Title: title}, nil)
		if err != nil {
			t.Fatalf("perm %d ScrapeDraft: %v", i, err)
		}
		if outNT.Status != model.StatusNeedsReview {
			t.Fatalf("perm %d non-transitive author bridge: status=%q, want needs_review", i, outNT.Status)
		}
	}

	// 3. Non-transitive DOI bridge (A has DOI a, B has no DOI, C has DOI b; same author) must stay needs_review.
	da := &staticTitleScraper{name: SourceCrossref, kind: QueryTitle, patch: Patch{Source: SourceCrossref, Title: title, DOI: "10.1000/a", Year: &y2024, Creators: []model.Creator{{Given: "Ada", Family: "Lee", Role: "author"}}}}
	db := &staticTitleScraper{name: SourceDBLP, kind: QueryTitle, patch: Patch{Source: SourceDBLP, Title: title, VenueShort: "CONF", Year: &y2024, Creators: []model.Creator{{Given: "Ada", Family: "Lee", Role: "author"}}}}
	dc := &staticTitleScraper{name: SourceSemanticScholar, kind: QueryTitle, patch: Patch{Source: SourceSemanticScholar, Title: title, DOI: "10.1000/b", Abstract: "B", Year: &y2024, Creators: []model.Creator{{Given: "Ada", Family: "Lee", Role: "author"}}}}
	for i, perm := range [][]Scraper{{da, db, dc}, {db, da, dc}, {dc, db, da}} {
		orchIDNT := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: perm})
		outIDNT, err := orchIDNT.ScrapeDraft(context.Background(), Draft{Title: title}, nil)
		if err != nil {
			t.Fatalf("id perm %d ScrapeDraft: %v", i, err)
		}
		if outIDNT.Status != model.StatusNeedsReview {
			t.Fatalf("id perm %d non-transitive DOI bridge: status=%q, want needs_review", i, outIDNT.Status)
		}
	}

	// 4. Non-transitive year chain (2020 ~ 2022 ~ 2024, 2020 !~ 2024) must stay needs_review.
	y2020, y2022 := 2020, 2022
	ya := &staticTitleScraper{name: SourceCrossref, kind: QueryTitle, patch: Patch{Source: SourceCrossref, Type: "article", Title: title, Year: &y2020, Creators: []model.Creator{{Given: "Ada", Family: "Lee", Role: "author"}}}}
	yb := &staticTitleScraper{name: SourceDBLP, kind: QueryTitle, patch: Patch{Source: SourceDBLP, Type: "article", Title: title, Year: &y2022, Creators: []model.Creator{{Given: "Ada", Family: "Lee", Role: "author"}}}}
	yc := &staticTitleScraper{name: SourceOpenAlex, kind: QueryTitle, patch: Patch{Source: SourceOpenAlex, Type: "article", Title: title, Year: &y2024, Creators: []model.Creator{{Given: "Ada", Family: "Lee", Role: "author"}}}}
	orchYear := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: []Scraper{ya, yb, yc}})
	outYear, err := orchYear.ScrapeDraft(context.Background(), Draft{Title: title}, nil)
	if err != nil {
		t.Fatalf("year chain ScrapeDraft: %v", err)
	}
	if outYear.Status != model.StatusNeedsReview {
		t.Fatalf("year chain status=%q, want needs_review", outYear.Status)
	}
}

func TestR2_RejectedExistingDOIDoesNotLeakPriorWorkFields(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	const title = "Sample publication"

	t.Run("rejected_existing_doi_does_not_carry_old_venue", func(t *testing.T) {
		existing := &model.Paper{
			ID:           "p",
			Title:        title,
			DOI:          "10.1000/a",
			Venue:        "Venue A",
			FieldSources: map[string]string{FieldDOI: SourceCrossref, FieldVenue: SourceCrossref},
		}
		other := &staticTitleScraper{
			name:  SourceCrossref,
			kind:  QueryIdentifier,
			patch: Patch{Source: SourceCrossref, Title: "Radically different unrelated work", DOI: "10.1000/a"},
		}
		sc := &staticTitleScraper{
			name:  SourceSemanticScholar,
			kind:  QueryTitle,
			patch: Patch{Source: SourceSemanticScholar, Title: title, DOI: "10.1000/b", Abstract: "Abstract B"},
		}
		o := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: []Scraper{sc, other}})
		out, err := o.ScrapeDraft(context.Background(), Draft{
			PaperID:       "p",
			Title:         title,
			DOI:           existing.DOI,
			HasPDF:        true,
			FirstPageText: title,
		}, existing)
		if err != nil {
			t.Fatal(err)
		}
		if out.Status == model.StatusOK && out.Patch.Abstract == "Abstract B" && out.Patch.Venue == "Venue A" {
			t.Fatalf("status=%s doi=%s venue=%s abstract=%s", out.Status, out.Patch.DOI, out.Patch.Venue, out.Patch.Abstract)
		}
		if out.Status != model.StatusNeedsReview {
			t.Fatalf("Status = %q, want needs_review on identity switch after existing DOI rejection (patch=%+v)", out.Status, out.Patch)
		}
		if len(out.Candidates) != 1 || out.Candidates[0].DOI != "10.1000/b" || out.Candidates[0].Venue == "Venue A" {
			t.Fatalf("unexpected candidates: %+v", out.Candidates)
		}
	})

	t.Run("conflicting_identifier_match_phase1a", func(t *testing.T) {
		ex := &model.Paper{
			ID:           "p",
			Title:        title,
			DOI:          "10.1000/a",
			Status:       model.StatusNeedsReview,
			FieldSources: map[string]string{FieldDOI: SourceCrossref},
		}
		sc := &staticTitleScraper{
			name:  SourceCrossref,
			kind:  QueryIdentifier,
			patch: Patch{Title: title, Source: SourceCrossref, DOI: "10.1000/b", Abstract: "B abstract"},
		}
		o := NewOrchestrator(OrchestratorConfig{Privacy: mgr, Scrapers: []Scraper{sc}})
		out, err := o.ScrapeDraft(context.Background(), Draft{PaperID: "p", DOI: "10.1000/b", Title: title}, ex)
		if err != nil {
			t.Fatal(err)
		}
		if out.Status == model.StatusOK {
			t.Fatalf("status=%s DOI=%s abstract=%q candidates=%d", out.Status, out.Patch.DOI, out.Patch.Abstract, len(out.Candidates))
		}
		if out.Status != model.StatusNeedsReview || len(out.Candidates) == 0 {
			t.Fatalf("want needs_review with conflicting candidate surfaced, got status=%s candidates=%d", out.Status, len(out.Candidates))
		}
	})
}

func TestR2_SourceTypesTiedConflictingCandidatesPreserved(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	t.Run("selectTitleCandidates_missing_authors_other_vs_article", func(t *testing.T) {
		c := []Patch{
			{Source: SourceOpenAlex, Type: "other", Title: "Shared title", DOI: "10.1000/a"},
			{Source: SourceOpenAlex, Type: "article", Title: "Shared title", DOI: "10.1000/b"},
		}
		out := selectTitleCandidates(Draft{Title: "Shared title"}, c)
		if len(out) != 2 {
			t.Fatalf("missing authors and years, two distinct DOIs: kept %d; first DOI=%s", len(out), out[0].DOI)
		}
	})

	t.Run("crossref_dataset_vs_article_both_orders", func(t *testing.T) {
		const title = "Identical Homonymous Monograph"
		for _, reversed := range []bool{false, true} {
			items := []string{
				`{"DOI":"10.1000/a","type":"dataset","title":["Identical Homonymous Monograph"],"container-title":["Venue A"],"issued":{"date-parts":[[2024]]}}`,
				`{"DOI":"10.1000/b","type":"journal-article","title":["Identical Homonymous Monograph"],"abstract":"Abstract B","issued":{"date-parts":[[2024]]}}`,
			}
			if reversed {
				items[0], items[1] = items[1], items[0]
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/works" {
					_, _ = fmt.Fprintf(w, `{"status":"ok","message":{"items":[%s,%s]}}`, items[0], items[1])
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))

			crID, crTitle := NewCrossrefScrapers(SourceConfig{
				Enabled:          true,
				BaseURL:          srv.URL,
				DisableRateLimit: true,
				MaxRetries:       0,
				Privacy:          mgr,
			})
			orch := NewOrchestrator(OrchestratorConfig{
				Privacy:  mgr,
				Scrapers: []Scraper{crID, crTitle},
			})
			out, err := orch.ScrapeDraft(context.Background(), Draft{Title: title}, nil)
			srv.Close()
			if err != nil {
				t.Fatalf("reversed=%v ScrapeDraft: %v", reversed, err)
			}
			if out.Status != model.StatusNeedsReview {
				t.Fatalf("reversed=%v Status = %q (doi=%q), want needs_review when single source returns tied conflicting DOIs",
					reversed, out.Status, out.Patch.DOI)
			}
			if len(out.Candidates) != 2 {
				t.Fatalf("reversed=%v len(Candidates) = %d, want 2 (%+v)", reversed, len(out.Candidates), out.Candidates)
			}
			gotDOIs := map[string]bool{}
			for _, c := range out.Candidates {
				gotDOIs[c.DOI] = true
			}
			if !gotDOIs["10.1000/a"] || !gotDOIs["10.1000/b"] {
				t.Fatalf("reversed=%v expected both 10.1000/a and 10.1000/b in Candidates, got %+v", reversed, out.Candidates)
			}
		}
	})
}

func TestR3_SameSurnameDifferentGivenConflictingDOIsPreserved(t *testing.T) {
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	const title = "Identical Homonymous Monograph"

	for _, reversed := range []bool{false, true} {
		items := []string{
			`{"DOI":"10.1000/a","type":"dataset","author":[{"given":"Alice","family":"Smith"}],"title":["Identical Homonymous Monograph"],"container-title":["Venue A"],"issued":{"date-parts":[[2024]]}}`,
			`{"DOI":"10.1000/b","type":"journal-article","author":[{"given":"Bob","family":"Smith"}],"title":["Identical Homonymous Monograph"],"abstract":"Abstract B","issued":{"date-parts":[[2024]]}}`,
		}
		if reversed {
			items[0], items[1] = items[1], items[0]
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/works" {
				_, _ = fmt.Fprintf(w, `{"status":"ok","message":{"items":[%s,%s]}}`, items[0], items[1])
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))

		crID, crTitle := NewCrossrefScrapers(SourceConfig{
			Enabled:          true,
			BaseURL:          srv.URL,
			DisableRateLimit: true,
			MaxRetries:       0,
			Privacy:          mgr,
		})
		orch := NewOrchestrator(OrchestratorConfig{
			Privacy:  mgr,
			Scrapers: []Scraper{crID, crTitle},
		})
		out, err := orch.ScrapeDraft(context.Background(), Draft{Title: title}, nil)
		srv.Close()
		if err != nil {
			t.Fatalf("reversed=%v ScrapeDraft: %v", reversed, err)
		}
		if out.Status != model.StatusNeedsReview {
			t.Fatalf("reversed=%v Status = %q (doi=%q), want needs_review when distinct formal DOIs have different authors sharing a surname",
				reversed, out.Status, out.Patch.DOI)
		}
		if len(out.Candidates) != 2 {
			t.Fatalf("reversed=%v len(Candidates) = %d, want 2 (%+v)", reversed, len(out.Candidates), out.Candidates)
		}
		gotDOIs := map[string]bool{}
		for _, c := range out.Candidates {
			gotDOIs[c.DOI] = true
		}
		if !gotDOIs["10.1000/a"] || !gotDOIs["10.1000/b"] {
			t.Fatalf("reversed=%v expected both 10.1000/a and 10.1000/b in Candidates, got %+v", reversed, out.Candidates)
		}
	}
}

type inspectCountingExtractor struct {
	inspectCalls      int
	inspectMaxPages   int
	extractPagesCalls int
	pageCountCalls    int
	metadataCalls     int
	result            pdftext.InspectResult
}

func (m *inspectCountingExtractor) Inspect(_ context.Context, _ string, maxPages int) (pdftext.InspectResult, error) {
	m.inspectCalls++
	m.inspectMaxPages = maxPages
	return m.result, nil
}

func (m *inspectCountingExtractor) ExtractPages(_ context.Context, _ string, _ int) ([]pdftext.Page, error) {
	m.extractPagesCalls++
	return m.result.Pages, nil
}

func (m *inspectCountingExtractor) PageCount(_ context.Context, _ string) (int, error) {
	m.pageCountCalls++
	return m.result.PageCount, nil
}

func (m *inspectCountingExtractor) ExtractMetadata(_ context.Context, _ string) (pdftext.DocumentMetadata, error) {
	m.metadataCalls++
	return m.result.Metadata, nil
}

type fallbackOnlyExtractor struct {
	extractPagesCalls int
	pageCountCalls    int
	metadataCalls     int
	result            pdftext.InspectResult
}

func (m *fallbackOnlyExtractor) ExtractPages(_ context.Context, _ string, _ int) ([]pdftext.Page, error) {
	m.extractPagesCalls++
	return m.result.Pages, nil
}

func (m *fallbackOnlyExtractor) PageCount(_ context.Context, _ string) (int, error) {
	m.pageCountCalls++
	return m.result.PageCount, nil
}

func (m *fallbackOnlyExtractor) ExtractMetadata(_ context.Context, _ string) (pdftext.DocumentMetadata, error) {
	m.metadataCalls++
	return m.result.Metadata, nil
}

func TestIdentifyUsesInspectorSingleCall(t *testing.T) {
	ctx := context.Background()
	want := pdftext.InspectResult{
		PageCount: 5,
		Metadata:  pdftext.DocumentMetadata{Title: "Inspected Single Call Title"},
		Pages: []pdftext.Page{{
			Number: 1,
			Text:   "Inspected Single Call Title\nDOI: 10.1000/inspect-single\n",
		}},
	}

	insp := &inspectCountingExtractor{result: want}
	res, err := Identify(ctx, insp, "/tmp/sample.pdf", IdentifyOptions{})
	if err != nil {
		t.Fatalf("Identify with Inspector: %v", err)
	}
	if insp.inspectCalls != 1 || insp.inspectMaxPages != 1 {
		t.Fatalf("Inspect calls=%d maxPages=%d, want 1 and 1", insp.inspectCalls, insp.inspectMaxPages)
	}
	if insp.extractPagesCalls != 0 || insp.pageCountCalls != 0 || insp.metadataCalls != 0 {
		t.Fatalf("expected 0 fallback RPCs when Inspector is implemented, got pages=%d count=%d meta=%d",
			insp.extractPagesCalls, insp.pageCountCalls, insp.metadataCalls)
	}
	if res.PageCount != 5 || res.PrimaryDOI() != "10.1000/inspect-single" || res.BestTitle() != "Inspected Single Call Title" {
		t.Fatalf("unexpected Identify result from Inspector: %+v", res)
	}

	fb := &fallbackOnlyExtractor{result: want}
	resFB, err := Identify(ctx, fb, "/tmp/sample.pdf", IdentifyOptions{})
	if err != nil {
		t.Fatalf("Identify fallback: %v", err)
	}
	if fb.extractPagesCalls != 1 || fb.pageCountCalls != 1 || fb.metadataCalls != 1 {
		t.Fatalf("expected 1 call each in fallback mode, got pages=%d count=%d meta=%d",
			fb.extractPagesCalls, fb.pageCountCalls, fb.metadataCalls)
	}
	if resFB.PageCount != 5 || resFB.PrimaryDOI() != "10.1000/inspect-single" {
		t.Fatalf("unexpected fallback Identify result: %+v", resFB)
	}

	var _ pdftext.Inspector = (*IdlePDFium)(nil)
}

// DBLP lists arXiv papers under the venue "CoRR". A stored CoRR venue and year
// must give way to the published version even though its source is not a preprint
// server.
func TestMergePatchesFormalReplacesStoredPreprintVenue(t *testing.T) {
	y2023, y2024 := 2023, 2024
	existing := &model.Paper{
		Type: "article", Title: "A Paper", Venue: "CoRR", VenueShort: "CoRR", Year: &y2023,
		FieldSources: map[string]string{FieldVenue: SourceDBLP, FieldVenueShort: SourceDBLP, FieldYear: SourceDBLP},
	}
	formal := Patch{
		Source: SourceCrossref, Type: "conference", Title: "A Paper", Year: &y2024,
		Venue: "Proceedings of the 41st International Conference on Machine Learning", DOI: "10.1000/icml",
	}
	merged := MergePatches(existing, []Patch{formal}, DefaultMergeConfig())
	if merged.Venue != formal.Venue || merged.Year == nil || *merged.Year != 2024 || merged.VenueShort != "" {
		t.Fatalf("venue=%q short=%q year=%v, want the published version", merged.Venue, merged.VenueShort, merged.Year)
	}
}
