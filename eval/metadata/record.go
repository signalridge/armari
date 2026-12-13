//go:build recording

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/eval/metadataeval"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
)

func init() {
	recordHook = runRecording
}

type sourceSpec struct {
	ID         string
	Category   metadataeval.Category
	PDFURL     string
	MetaURL    string // Highwire HTML page for CVF/PMLR/JMLR
	DOI        string
	ArXivID    string
	VenueHint  []string
	IsPreprint bool
}

var recordingSpecs = []sourceSpec{
	// --- 20 arXiv papers (10 with published DOIs in arXiv metadata, 10 preprints/classic ML) ---
	{ID: "arxiv_01", Category: metadataeval.CatPositiveArXiv, ArXivID: "2610.19681", PDFURL: "https://arxiv.org/pdf/2610.19681.pdf"},
	{ID: "arxiv_02", Category: metadataeval.CatPositiveArXiv, ArXivID: "2608.21189", PDFURL: "https://arxiv.org/pdf/2608.21189.pdf"},
	{ID: "arxiv_03", Category: metadataeval.CatPositiveArXiv, ArXivID: "2607.03869", PDFURL: "https://arxiv.org/pdf/2607.03869.pdf"},
	{ID: "arxiv_04", Category: metadataeval.CatPositiveArXiv, ArXivID: "2606.25324", PDFURL: "https://arxiv.org/pdf/2606.25324.pdf"},
	{ID: "arxiv_05", Category: metadataeval.CatPositiveArXiv, ArXivID: "2604.23426", PDFURL: "https://arxiv.org/pdf/2604.23426.pdf"},
	{ID: "arxiv_06", Category: metadataeval.CatPositiveArXiv, ArXivID: "2603.15497", PDFURL: "https://arxiv.org/pdf/2603.15497.pdf"},
	{ID: "arxiv_07", Category: metadataeval.CatPositiveArXiv, ArXivID: "2602.23894", PDFURL: "https://arxiv.org/pdf/2602.23894.pdf"},
	{ID: "arxiv_08", Category: metadataeval.CatPositiveArXiv, ArXivID: "2612.03477", PDFURL: "https://arxiv.org/pdf/2612.03477.pdf"},
	{ID: "arxiv_09", Category: metadataeval.CatPositiveArXiv, ArXivID: "2611.41444", PDFURL: "https://arxiv.org/pdf/2611.41444.pdf"},
	{ID: "arxiv_10", Category: metadataeval.CatPositiveArXiv, ArXivID: "1909.05088", PDFURL: "https://arxiv.org/pdf/1909.05088.pdf"},
	{ID: "arxiv_11", Category: metadataeval.CatPositiveArXiv, ArXivID: "2310.06825", PDFURL: "https://arxiv.org/pdf/2310.06825.pdf", VenueHint: []string{"arXiv"}, IsPreprint: true},
	{ID: "arxiv_12", Category: metadataeval.CatPositiveArXiv, ArXivID: "2401.04088", PDFURL: "https://arxiv.org/pdf/2401.04088.pdf", VenueHint: []string{"arXiv"}, IsPreprint: true},
	{ID: "arxiv_13", Category: metadataeval.CatPositiveArXiv, ArXivID: "2402.17764", PDFURL: "https://arxiv.org/pdf/2402.17764.pdf", VenueHint: []string{"arXiv"}, IsPreprint: true},
	{ID: "arxiv_14", Category: metadataeval.CatPositiveArXiv, ArXivID: "2303.08774", PDFURL: "https://arxiv.org/pdf/2303.08774.pdf", VenueHint: []string{"arXiv"}, IsPreprint: true},
	{ID: "arxiv_15", Category: metadataeval.CatPositiveArXiv, ArXivID: "2305.10601", PDFURL: "https://arxiv.org/pdf/2305.10601.pdf", VenueHint: []string{"arXiv", "NeurIPS", "Neural Information Processing Systems"}},
	{ID: "arxiv_16", Category: metadataeval.CatPositiveArXiv, ArXivID: "1512.03385", DOI: "10.1109/CVPR.2016.90", PDFURL: "https://arxiv.org/pdf/1512.03385.pdf", VenueHint: []string{"CVPR", "Computer Vision and Pattern Recognition"}},
	{ID: "arxiv_17", Category: metadataeval.CatPositiveArXiv, ArXivID: "1608.06993", DOI: "10.1109/CVPR.2017.243", PDFURL: "https://arxiv.org/pdf/1608.06993.pdf", VenueHint: []string{"CVPR", "Computer Vision and Pattern Recognition"}},
	{ID: "arxiv_18", Category: metadataeval.CatPositiveArXiv, ArXivID: "1810.04805", DOI: "10.18653/v1/N19-1423", PDFURL: "https://arxiv.org/pdf/1810.04805.pdf", VenueHint: []string{"NAACL", "Association for Computational Linguistics"}},
	{ID: "arxiv_19", Category: metadataeval.CatPositiveArXiv, ArXivID: "2103.14030", PDFURL: "https://arxiv.org/pdf/2103.14030.pdf", VenueHint: []string{"ICCV", "Computer Vision", "arXiv"}},
	{ID: "arxiv_20", Category: metadataeval.CatPositiveArXiv, ArXivID: "2111.06377", DOI: "10.1109/CVPR52688.2022.01553", PDFURL: "https://arxiv.org/pdf/2111.06377.pdf", VenueHint: []string{"CVPR", "Computer Vision and Pattern Recognition"}},

	// --- 15 Conference papers (without arXiv watermark) ---
	// 5 CVF CVPR 2023
	{
		ID: "conf_cvf_01", Category: metadataeval.CatPositiveConference,
		PDFURL:    "https://openaccess.thecvf.com/content/CVPR2023/papers/Ci_GFPose_Learning_3D_Human_Pose_Prior_With_Gradient_Fields_CVPR_2023_paper.pdf",
		MetaURL:   "https://openaccess.thecvf.com/content/CVPR2023/html/Ci_GFPose_Learning_3D_Human_Pose_Prior_With_Gradient_Fields_CVPR_2023_paper.html",
		VenueHint: []string{"CVPR", "Proceedings of the IEEE/CVF Conference on Computer Vision and Pattern Recognition", "IEEE/CVF Conference on Computer Vision and Pattern Recognition"},
	},
	{
		ID: "conf_cvf_02", Category: metadataeval.CatPositiveConference,
		PDFURL:    "https://openaccess.thecvf.com/content/CVPR2023/papers/Xu_CXTrack_Improving_3D_Point_Cloud_Tracking_With_Contextual_Information_CVPR_2023_paper.pdf",
		MetaURL:   "https://openaccess.thecvf.com/content/CVPR2023/html/Xu_CXTrack_Improving_3D_Point_Cloud_Tracking_With_Contextual_Information_CVPR_2023_paper.html",
		VenueHint: []string{"CVPR", "Proceedings of the IEEE/CVF Conference on Computer Vision and Pattern Recognition", "IEEE/CVF Conference on Computer Vision and Pattern Recognition"},
	},
	{
		ID: "conf_cvf_03", Category: metadataeval.CatPositiveConference,
		PDFURL:    "https://openaccess.thecvf.com/content/CVPR2023/papers/Lin_Deep_Frequency_Filtering_for_Domain_Generalization_CVPR_2023_paper.pdf",
		MetaURL:   "https://openaccess.thecvf.com/content/CVPR2023/html/Lin_Deep_Frequency_Filtering_for_Domain_Generalization_CVPR_2023_paper.html",
		VenueHint: []string{"CVPR", "Proceedings of the IEEE/CVF Conference on Computer Vision and Pattern Recognition", "IEEE/CVF Conference on Computer Vision and Pattern Recognition"},
	},
	{
		ID: "conf_cvf_04", Category: metadataeval.CatPositiveConference,
		PDFURL:    "https://openaccess.thecvf.com/content/CVPR2023/papers/Zhang_Frame_Flexible_Network_CVPR_2023_paper.pdf",
		MetaURL:   "https://openaccess.thecvf.com/content/CVPR2023/html/Zhang_Frame_Flexible_Network_CVPR_2023_paper.html",
		VenueHint: []string{"CVPR", "Proceedings of the IEEE/CVF Conference on Computer Vision and Pattern Recognition", "IEEE/CVF Conference on Computer Vision and Pattern Recognition"},
	},
	{
		ID: "conf_cvf_05", Category: metadataeval.CatPositiveConference,
		PDFURL:    "https://openaccess.thecvf.com/content/CVPR2023/papers/Zhou_Unsupervised_Cumulative_Domain_Adaptation_for_Foggy_Scene_Optical_Flow_CVPR_2023_paper.pdf",
		MetaURL:   "https://openaccess.thecvf.com/content/CVPR2023/html/Zhou_Unsupervised_Cumulative_Domain_Adaptation_for_Foggy_Scene_Optical_Flow_CVPR_2023_paper.html",
		VenueHint: []string{"CVPR", "Proceedings of the IEEE/CVF Conference on Computer Vision and Pattern Recognition", "IEEE/CVF Conference on Computer Vision and Pattern Recognition"},
	},
	// 5 ACL / EACL Anthology
	{ID: "conf_acl_01", Category: metadataeval.CatPositiveConference, DOI: "10.18653/v1/2026.acl-long.275", PDFURL: "https://aclanthology.org/2026.acl-long.275.pdf"},
	{ID: "conf_acl_02", Category: metadataeval.CatPositiveConference, DOI: "10.18653/v1/2026.acl-long.1519", PDFURL: "https://aclanthology.org/2026.acl-long.1519.pdf"},
	{ID: "conf_acl_03", Category: metadataeval.CatPositiveConference, DOI: "10.18653/v1/2026.acl-long.1834", PDFURL: "https://aclanthology.org/2026.acl-long.1834.pdf"},
	{ID: "conf_acl_04", Category: metadataeval.CatPositiveConference, DOI: "10.18653/v1/2026.acl-long.1075", PDFURL: "https://aclanthology.org/2026.acl-long.1075.pdf"},
	{ID: "conf_acl_05", Category: metadataeval.CatPositiveConference, DOI: "10.18653/v1/2026.eacl-long.77", PDFURL: "https://aclanthology.org/2026.eacl-long.77.pdf"},
	// 5 ICML 2023 (PMLR v202)
	{ID: "conf_pmlr_01", Category: metadataeval.CatPositiveConference, PDFURL: "https://proceedings.mlr.press/v202/aamand23a/aamand23a.pdf", MetaURL: "https://proceedings.mlr.press/v202/aamand23a.html", VenueHint: []string{"ICML", "International Conference on Machine Learning", "Proceedings of Machine Learning Research"}},
	{ID: "conf_pmlr_02", Category: metadataeval.CatPositiveConference, PDFURL: "https://proceedings.mlr.press/v202/abbas23a/abbas23a.pdf", MetaURL: "https://proceedings.mlr.press/v202/abbas23a.html", VenueHint: []string{"ICML", "International Conference on Machine Learning", "Proceedings of Machine Learning Research"}},
	{ID: "conf_pmlr_03", Category: metadataeval.CatPositiveConference, PDFURL: "https://proceedings.mlr.press/v202/abbe23a/abbe23a.pdf", MetaURL: "https://proceedings.mlr.press/v202/abbe23a.html", VenueHint: []string{"ICML", "International Conference on Machine Learning", "Proceedings of Machine Learning Research"}},
	{ID: "conf_pmlr_04", Category: metadataeval.CatPositiveConference, PDFURL: "https://proceedings.mlr.press/v202/abedsoltan23a/abedsoltan23a.pdf", MetaURL: "https://proceedings.mlr.press/v202/abedsoltan23a.html", VenueHint: []string{"ICML", "International Conference on Machine Learning", "Proceedings of Machine Learning Research"}},
	{ID: "conf_pmlr_05", Category: metadataeval.CatPositiveConference, PDFURL: "https://proceedings.mlr.press/v202/fu23d/fu23d.pdf", MetaURL: "https://proceedings.mlr.press/v202/fu23d.html", VenueHint: []string{"ICML", "International Conference on Machine Learning", "Proceedings of Machine Learning Research"}},

	// --- 15 Journal papers ---
	// 2 JMLR v23 + 3 Journal of Statistical Software
	{ID: "jour_jmlr_01", Category: metadataeval.CatPositiveJournal, PDFURL: "https://jmlr.org/papers/volume23/18-131/18-131.pdf", MetaURL: "https://jmlr.org/papers/v23/18-131.html", VenueHint: []string{"Journal of Machine Learning Research", "JMLR"}},
	{ID: "jour_jmlr_02", Category: metadataeval.CatPositiveJournal, PDFURL: "https://jmlr.org/papers/volume23/18-467/18-467.pdf", MetaURL: "https://jmlr.org/papers/v23/18-467.html", VenueHint: []string{"Journal of Machine Learning Research", "JMLR"}},
	{ID: "jour_jss_01", Category: metadataeval.CatPositiveJournal, DOI: "10.18637/jss.v106.i01", PDFURL: "https://www.jstatsoft.org/index.php/jss/article/download/v106i01/4459"},
	{ID: "jour_jss_02", Category: metadataeval.CatPositiveJournal, DOI: "10.18637/jss.v111.i09", PDFURL: "https://www.jstatsoft.org/index.php/jss/article/download/v111i09/4641"},
	{ID: "jour_jss_03", Category: metadataeval.CatPositiveJournal, DOI: "10.18637/jss.v105.i07", PDFURL: "https://www.jstatsoft.org/index.php/jss/article/download/v105i07/4436"},
	// 5 PLOS ONE
	{ID: "jour_plos_01", Category: metadataeval.CatPositiveJournal, DOI: "10.1371/journal.pone.0294236", PDFURL: "https://journals.plos.org/plosone/article/file?id=10.1371/journal.pone.0294236&type=printable"},
	{ID: "jour_plos_02", Category: metadataeval.CatPositiveJournal, DOI: "10.1371/journal.pone.0279720", PDFURL: "https://journals.plos.org/plosone/article/file?id=10.1371/journal.pone.0279720&type=printable"},
	{ID: "jour_plos_03", Category: metadataeval.CatPositiveJournal, DOI: "10.1371/journal.pone.0272405", PDFURL: "https://journals.plos.org/plosone/article/file?id=10.1371/journal.pone.0272405&type=printable"},
	{ID: "jour_plos_04", Category: metadataeval.CatPositiveJournal, DOI: "10.1371/journal.pone.0281596", PDFURL: "https://journals.plos.org/plosone/article/file?id=10.1371/journal.pone.0281596&type=printable"},
	{ID: "jour_plos_05", Category: metadataeval.CatPositiveJournal, DOI: "10.1371/journal.pone.0294350", PDFURL: "https://journals.plos.org/plosone/article/file?id=10.1371/journal.pone.0294350&type=printable"},
	// 5 Nature Communications
	{ID: "jour_nat_01", Category: metadataeval.CatPositiveJournal, DOI: "10.1038/s41467-024-44824-z", PDFURL: "https://www.nature.com/articles/s41467-024-44824-z.pdf"},
	{ID: "jour_nat_02", Category: metadataeval.CatPositiveJournal, DOI: "10.1038/s41467-022-29939-5", PDFURL: "https://www.nature.com/articles/s41467-022-29939-5.pdf"},
	{ID: "jour_nat_03", Category: metadataeval.CatPositiveJournal, DOI: "10.1038/s41467-022-30695-9", PDFURL: "https://www.nature.com/articles/s41467-022-30695-9.pdf"},
	{ID: "jour_nat_04", Category: metadataeval.CatPositiveJournal, DOI: "10.1038/s41467-024-45563-x", PDFURL: "https://www.nature.com/articles/s41467-024-45563-x.pdf"},
	{ID: "jour_nat_05", Category: metadataeval.CatPositiveJournal, DOI: "10.1038/s41467-022-34630-w", PDFURL: "https://www.nature.com/articles/s41467-022-34630-w.pdf"},
}

type recordingTransport struct {
	mu      sync.Mutex
	base    http.RoundTripper
	respDir string
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Never record or forward user-identifying headers; sanitize outgoing requests.
	cleanReq := req.Clone(req.Context())
	cleanReq.Header.Del("Cookie")
	cleanReq.Header.Del("Authorization")
	cleanReq.Header.Del("x-api-key")
	cleanReq.Header.Set("User-Agent", "armari/0.1 (local-reference-manager)")

	resp, err := rt.base.RoundTrip(cleanReq)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))

	rec := metadataeval.RecordedHTTP{
		URL:         cleanReq.URL.String(),
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        string(body),
	}
	raw, _ := json.MarshalIndent(rec, "", "  ")

	rt.mu.Lock()
	_ = os.MkdirAll(rt.respDir, 0o755)
	_ = os.WriteFile(filepath.Join(rt.respDir, metadataeval.ResponseKey(rec.URL)+".json"), raw, 0o644)
	rt.mu.Unlock()

	return resp, nil
}

func runRecording(ctx context.Context, testdataDir, cacheDir string) error {
	pdfCache := filepath.Join(cacheDir, "pdfs")
	respDir := filepath.Join(testdataDir, "responses")
	if err := os.MkdirAll(pdfCache, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(respDir, 0o755); err != nil {
		return err
	}

	pdfiumExt, err := pdftext.NewPDFiumExtractor(ctx)
	if err != nil {
		return fmt.Errorf("init pdfium: %w", err)
	}
	defer pdfiumExt.Close()

	plainHTTP := &http.Client{Timeout: 45 * time.Second}
	recHTTP := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &recordingTransport{base: http.DefaultTransport, respDir: respDir},
	}

	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	cfg := scrape.AllSourcesConfig{
		Privacy: mgr,
		ArXiv: scrape.SourceConfig{
			Enabled:     true,
			MinInterval: 3100 * time.Millisecond,
			MaxRetries:  2,
			BaseBackoff: 2 * time.Second,
			HTTPClient:  recHTTP,
		},
		Crossref: scrape.SourceConfig{
			Enabled:     true,
			MinInterval: 200 * time.Millisecond,
			MaxRetries:  2,
			BaseBackoff: time.Second,
			HTTPClient:  recHTTP,
		},
		// DBLP is behind an Anubis anti-bot PoW challenge; leave disabled during
		// automated recording instead of attempting to bypass it.
		DBLP: scrape.SourceConfig{
			Enabled: false,
		},
		OpenAlex: scrape.SourceConfig{
			Enabled:     true,
			MinInterval: 250 * time.Millisecond,
			MaxRetries:  2,
			BaseBackoff: time.Second,
			HTTPClient:  recHTTP,
		},
		SemanticScholar: scrape.SourceConfig{
			Enabled:     true,
			MinInterval: 1100 * time.Millisecond,
			MaxRetries:  0,
			HTTPClient:  recHTTP,
		},
	}

	orch := scrape.NewOrchestrator(scrape.OrchestratorConfig{
		Privacy:  mgr,
		Scrapers: scrape.NewDefaultScrapers(cfg),
	})

	ds := metadataeval.Dataset{Version: 1}

	for i, sp := range recordingSpecs {
		fmt.Printf("[%02d/%02d] Recording %s...\n", i+1, len(recordingSpecs), sp.ID)
		pdfPath := filepath.Join(pdfCache, sp.ID+".pdf")
		if err := ensurePDF(ctx, plainHTTP, sp.PDFURL, pdfPath); err != nil {
			return fmt.Errorf("%s download pdf: %w", sp.ID, err)
		}

		pages, err := pdfiumExt.ExtractPages(ctx, pdfPath, 1)
		if err != nil || len(pages) == 0 {
			return fmt.Errorf("%s extract page 1: %w", sp.ID, err)
		}
		pageCount, _ := pdfiumExt.PageCount(ctx, pdfPath)
		docMeta, _ := pdfiumExt.ExtractMetadata(ctx, pdfPath)

		truth, err := fetchGroundTruth(ctx, plainHTTP, sp)
		if err != nil {
			return fmt.Errorf("%s ground truth: %w", sp.ID, err)
		}

		filename := filepath.Base(sp.PDFURL)
		if sp.ArXivID != "" {
			filename = sp.ArXivID + ".pdf"
		} else if strings.Contains(filename, "?") {
			filename = sp.ID + ".pdf"
		}

		ec := metadataeval.EvalCase{
			ID:        sp.ID,
			Category:  sp.Category,
			Filename:  filename,
			PageCount: pageCount,
			FirstPage: pages[0],
			Metadata:  docMeta,
			Truth:     truth,
		}
		ds.Cases = append(ds.Cases, ec)

		// Trigger live scrape against recordingTransport so all API responses are saved.
		idRes := scrape.IdentifyFromPage(ec.Filename, ec.FirstPage, ec.Metadata, ec.PageCount)
		out, err := orch.ScrapeIdentified(ctx, idRes, &model.Paper{ID: ec.ID})
		if err != nil {
			return fmt.Errorf("%s scrape: %w", sp.ID, err)
		}
		fmt.Printf("  -> status=%s sources=%v title=%q year=%v venue=%q\n",
			out.Status, out.SourcesSucceeded, out.Patch.Title, out.Patch.Year, out.Patch.Venue)
	}

	// Build and record 16 negative cases (>= 15 required by spec.md §6.2).
	negCases := buildNegativeCases()
	for _, nc := range negCases {
		fmt.Printf("[NEG] Recording %s (%s)...\n", nc.ID, nc.Category)
		ds.Cases = append(ds.Cases, nc)
		idRes := scrape.IdentifyFromPage(nc.Filename, nc.FirstPage, nc.Metadata, nc.PageCount)
		out, err := orch.ScrapeIdentified(ctx, idRes, &model.Paper{ID: nc.ID})
		if err != nil {
			return fmt.Errorf("%s negative scrape: %w", nc.ID, err)
		}
		fmt.Printf("  -> status=%s reason=%q\n", out.Status, out.NeedsReviewReason)
	}

	outBytes, err := json.MarshalIndent(ds, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(testdataDir, "cases.json"), outBytes, 0o644); err != nil {
		return err
	}
	fmt.Printf("Saved %d cases to %s\n", len(ds.Cases), filepath.Join(testdataDir, "cases.json"))
	return nil
}

func buildNegativeCases() []metadataeval.EvalCase {
	makePage := func(title, body string) pdftext.Page {
		text := title + "\nJane Doe, John Roe\nAbstract\n" + body
		return pdftext.Page{
			Number: 1,
			Width:  612,
			Height: 792,
			Text:   text,
			Lines: []pdftext.Line{
				{Text: title, FontSize: 18, Rect: pdftext.Rect{Left: 72, Top: 710, Bottom: 692, Right: 520}},
				{Text: "Jane Doe, John Roe", FontSize: 11, Rect: pdftext.Rect{Left: 72, Top: 660, Bottom: 649, Right: 300}},
			},
		}
	}

	return []metadataeval.EvalCase{
		// 4 wrong-DOI-on-page-1 cases (unpublished technical notes citing real DOIs)
		{
			ID:        "neg_wrong_doi_01",
			Category:  metadataeval.CatNegativeWrongDOI,
			Filename:  "unpublished_memory_note.pdf",
			PageCount: 6,
			FirstPage: makePage(
				"Internal Calibration Protocols for Cryogenic Microwave Readout Hardware",
				"We follow the societal risk checklist discussed in Bender et al. (doi: 10.1145/3442188.3445922) when auditing lab notes.",
			),
		},
		{
			ID:        "neg_wrong_doi_02",
			Category:  metadataeval.CatNegativeWrongDOI,
			Filename:  "lab_draft_02.pdf",
			PageCount: 4,
			FirstPage: makePage(
				"Zero-Copy Ring Buffers for Embedded Rust Telemetry Systems",
				"Plotting scripts were inspired by SRplot (https://doi.org/10.1371/journal.pone.0294236) in our internal tooling.",
			),
		},
		{
			ID:        "neg_wrong_doi_03",
			Category:  metadataeval.CatNegativeWrongDOI,
			Filename:  "workshop_memo_03.pdf",
			PageCount: 5,
			FirstPage: makePage(
				"Deterministic Scheduling of FPGA Packet Classifiers under Thermal Constraints",
				"Unlike medical image segmentation (DOI: 10.1038/s41467-024-44824-z), our target hardware operates at 400 MHz.",
			),
		},
		{
			ID:        "neg_wrong_doi_04",
			Category:  metadataeval.CatNegativeWrongDOI,
			Filename:  "thesis_chapter_04.pdf",
			PageCount: 12,
			FirstPage: makePage(
				"Formal Verification of Lock-Free B-Tree Split Operations in Coq",
				"See also sensory injection baselines in ACL (10.18653/v1/2026.acl-long.275) for unrelated multimodal benchmarks.",
			),
		},

		// 4 no-identifier unpublished / generic titles
		{
			ID:        "neg_no_ident_01",
			Category:  metadataeval.CatNegativeNoIdent,
			Filename:  "armari_design_notes.pdf",
			PageCount: 3,
			FirstPage: makePage(
				"Quarterly Firmware Regression Summary for SignalRidge Controller Rev 4",
				"This internal engineering report summarizes thermal soak testing results across 42 boards.",
			),
		},
		{
			ID:        "neg_no_ident_02",
			Category:  metadataeval.CatNegativeNoIdent,
			Filename:  "unpublished_course_project.pdf",
			PageCount: 8,
			FirstPage: makePage(
				"CS-492 Final Project: Toy Raytracer Benchmarks on Apple M3",
				"We implement BVH traversal in Zig for our undergraduate graphics course project.",
			),
		},
		{
			ID:        "neg_no_ident_03",
			Category:  metadataeval.CatNegativeNoIdent,
			Filename:  "ambiguous_short_title.pdf",
			PageCount: 7,
			FirstPage: makePage(
				"Efficient Neural Optimization for Industrial Kiln Temperature Control",
				"Unpublished technical whitepaper from Acme Refractories Plant B, 2025.",
			),
		},
		{
			ID:        "neg_no_ident_04",
			Category:  metadataeval.CatNegativeNoIdent,
			Filename:  "seminar_handout.pdf",
			PageCount: 2,
			FirstPage: makePage(
				"Reading Group Notes on Category-Theoretic Semantics of Quantum Circuits",
				"Informal seminar handout prepared for the autumn reading group; not for distribution.",
			),
		},

		// 4 scanned PDFs (no extractable text layer)
		{
			ID:        "neg_scan_01",
			Category:  metadataeval.CatNegativeScan,
			Filename:  "scanned_proceedings_1994.pdf",
			PageCount: 10,
			FirstPage: pdftext.Page{Number: 1, Width: 612, Height: 792},
		},
		{
			ID:        "neg_scan_02_filename_arxiv",
			Category:  metadataeval.CatNegativeScan,
			Filename:  "2310.06825.pdf", // Misleading filename on a scanned PDF cannot be cross-checked
			PageCount: 9,
			FirstPage: pdftext.Page{Number: 1, Width: 612, Height: 792},
		},
		{
			ID:        "neg_scan_03_metadata_doi",
			Category:  metadataeval.CatNegativeScan,
			Filename:  "scan_binder_03.pdf",
			PageCount: 6,
			FirstPage: pdftext.Page{Number: 1, Width: 612, Height: 792},
			Metadata:  pdftext.DocumentMetadata{Subject: "doi:10.1145/3442188.3445922"},
		},
		{
			ID:        "neg_scan_04_filename_arxiv2",
			Category:  metadataeval.CatNegativeScan,
			Filename:  "2401.04088.pdf",
			PageCount: 11,
			FirstPage: pdftext.Page{Number: 1, Width: 612, Height: 792},
		},

		// 4 not-found cases (bogus identifiers & nonexistent titles hitting real APIs)
		{
			ID:        "neg_not_found_01_doi",
			Category:  metadataeval.CatNegativeNotFound,
			Filename:  "missing_doi.pdf",
			PageCount: 5,
			FirstPage: makePage(
				"Nonexistent Synthetic Paper About Fictional Xylophone Harmonics",
				"Published nowhere. DOI: 10.9999/armari.nonexistent.202601",
			),
		},
		{
			ID:        "neg_not_found_02_arxiv",
			Category:  metadataeval.CatNegativeNotFound,
			Filename:  "2512.99999.pdf",
			PageCount: 5,
			FirstPage: makePage(
				"Nonexistent Preprint on Imaginary Quaternion Lattices",
				"arXiv:2512.99999v1 [math.NT] 31 Dec 2025",
			),
		},
		{
			ID:        "neg_not_found_03_both",
			Category:  metadataeval.CatNegativeNotFound,
			Filename:  "missing_both.pdf",
			PageCount: 4,
			FirstPage: makePage(
				"Fictional Benchmark for Underwater Basket Weaving Robotics",
				"DOI: 10.9999/armari.fake.999999",
			),
		},
		{
			ID:        "neg_not_found_04_title",
			Category:  metadataeval.CatNegativeNotFound,
			Filename:  "missing_title_only.pdf",
			PageCount: 4,
			FirstPage: makePage(
				"Zeta-Fold Hyperbolic Compiler Optimizations for Imaginary Silicon Architectures",
				"This manuscript does not exist in any scholarly database.",
			),
		},
	}
}

func ensurePDF(ctx context.Context, client *http.Client, rawURL, dstPath string) error {
	if data, err := os.ReadFile(dstPath); err == nil && bytes.HasPrefix(data, []byte("%PDF-")) {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "armari/0.1 (local-reference-manager)")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, rawURL)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 100*1024*1024))
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(body, []byte("%PDF-")) {
		return fmt.Errorf("non-PDF response from %s", rawURL)
	}
	return os.WriteFile(dstPath, body, 0o644)
}

func fetchGroundTruth(ctx context.Context, client *http.Client, sp sourceSpec) (metadataeval.GroundTruth, error) {
	if sp.DOI != "" {
		return fetchCrossrefTruth(ctx, client, sp.DOI, sp.VenueHint)
	}
	if sp.ArXivID != "" {
		return fetchArXivTruth(ctx, client, sp.ArXivID, sp.VenueHint, sp.IsPreprint)
	}
	if sp.MetaURL != "" {
		return fetchHighwireTruth(ctx, client, sp.MetaURL, sp.VenueHint)
	}
	return metadataeval.GroundTruth{}, fmt.Errorf("no ground-truth source for %s", sp.ID)
}

func fetchCrossrefTruth(ctx context.Context, client *http.Client, doi string, venueHints []string) (metadataeval.GroundTruth, error) {
	u := "https://api.crossref.org/works/" + url.PathEscape(doi)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", "armari/0.1 (local-reference-manager)")
	resp, err := client.Do(req)
	if err != nil {
		return metadataeval.GroundTruth{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return metadataeval.GroundTruth{}, fmt.Errorf("crossref HTTP %d for %s", resp.StatusCode, doi)
	}
	var env struct {
		Message struct {
			DOI                 string   `json:"DOI"`
			Title               []string `json:"title"`
			ContainerTitle      []string `json:"container-title"`
			ShortContainerTitle []string `json:"short-container-title"`
			Author              []struct {
				Family string `json:"family"`
				Given  string `json:"given"`
				Name   string `json:"name"`
			} `json:"author"`
			PublishedPrint *struct {
				DateParts [][]int `json:"date-parts"`
			} `json:"published-print"`
			Published *struct {
				DateParts [][]int `json:"date-parts"`
			} `json:"published"`
			Issued *struct {
				DateParts [][]int `json:"date-parts"`
			} `json:"issued"`
		} `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return metadataeval.GroundTruth{}, err
	}
	m := env.Message
	var title string
	if len(m.Title) > 0 {
		title = strings.Join(strings.Fields(html.UnescapeString(m.Title[0])), " ")
	}
	var year int
	for _, dp := range []*struct {
		DateParts [][]int `json:"date-parts"`
	}{m.PublishedPrint, m.Published, m.Issued} {
		if dp != nil && len(dp.DateParts) > 0 && len(dp.DateParts[0]) > 0 && dp.DateParts[0][0] > 0 {
			year = dp.DateParts[0][0]
			break
		}
	}
	var creators []model.Creator
	for _, a := range m.Author {
		creators = append(creators, model.Creator{
			Family:  strings.TrimSpace(a.Family),
			Given:   strings.TrimSpace(a.Given),
			Literal: strings.TrimSpace(a.Name),
			Role:    "author",
		})
	}
	var aliases []string
	aliases = append(aliases, venueHints...)
	aliases = append(aliases, m.ContainerTitle...)
	aliases = append(aliases, m.ShortContainerTitle...)
	normDOI, _ := ident.NormalizeDOI(m.DOI)
	return metadataeval.GroundTruth{
		Title:        title,
		Creators:     creators,
		Year:         year,
		VenueAliases: aliases,
		DOI:          normDOI,
	}, nil
}

func fetchArXivTruth(ctx context.Context, client *http.Client, arxivID string, venueHints []string, isPreprint bool) (metadataeval.GroundTruth, error) {
	time.Sleep(3100 * time.Millisecond)
	u := "https://export.arxiv.org/api/query?id_list=" + url.QueryEscape(arxivID)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", "armari/0.1 (local-reference-manager)")
	resp, err := client.Do(req)
	if err != nil {
		return metadataeval.GroundTruth{}, err
	}
	defer resp.Body.Close()
	var feed struct {
		Entries []struct {
			Title     string `xml:"title"`
			Published string `xml:"published"`
			Authors   []struct {
				Name string `xml:"name"`
			} `xml:"author"`
			DOI string `xml:"http://arxiv.org/schemas/atom doi"`
		} `xml:"entry"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&feed); err != nil {
		return metadataeval.GroundTruth{}, err
	}
	if len(feed.Entries) == 0 {
		return metadataeval.GroundTruth{}, fmt.Errorf("empty arXiv feed for %s", arxivID)
	}
	e := feed.Entries[0]
	if !isPreprint {
		if doi, ok := ident.NormalizeDOI(e.DOI); ok {
			gt, err := fetchCrossrefTruth(ctx, client, doi, venueHints)
			if err == nil && gt.Title != "" && gt.Year > 0 && len(gt.VenueAliases) > 0 {
				gt.ArXivID = arxivID
				return gt, nil
			}
		}
	}
	year := 0
	if len(e.Published) >= 4 {
		year, _ = strconv.Atoi(e.Published[:4])
	}
	var creators []model.Creator
	for _, a := range e.Authors {
		fields := strings.Fields(a.Name)
		if len(fields) == 1 {
			creators = append(creators, model.Creator{Literal: fields[0], Role: "author"})
		} else if len(fields) > 1 {
			creators = append(creators, model.Creator{
				Family: fields[len(fields)-1],
				Given:  strings.Join(fields[:len(fields)-1], " "),
				Role:   "author",
			})
		}
	}
	aliases := append([]string{"arXiv"}, venueHints...)
	return metadataeval.GroundTruth{
		Title:        strings.Join(strings.Fields(e.Title), " "),
		Creators:     creators,
		Year:         year,
		VenueAliases: aliases,
		ArXivID:      arxivID,
	}, nil
}

var metaTagRe = regexp.MustCompile(`(?is)<meta\s+[^>]*name=["'](citation_[^"']+)["'][^>]*content=["']([^"']*)["']|<meta\s+[^>]*content=["']([^"']*)["'][^>]*name=["'](citation_[^"']+)["']`)

func fetchHighwireTruth(ctx context.Context, client *http.Client, metaURL string, venueHints []string) (metadataeval.GroundTruth, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	req.Header.Set("User-Agent", "armari/0.1 (local-reference-manager)")
	resp, err := client.Do(req)
	if err != nil {
		return metadataeval.GroundTruth{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return metadataeval.GroundTruth{}, fmt.Errorf("HTTP %d from %s", resp.StatusCode, metaURL)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return metadataeval.GroundTruth{}, err
	}
	matches := metaTagRe.FindAllStringSubmatch(string(raw), -1)
	var title string
	var year int
	var creators []model.Creator
	var aliases []string
	aliases = append(aliases, venueHints...)

	for _, m := range matches {
		name, val := m[1], m[2]
		if name == "" {
			name, val = m[4], m[3]
		}
		val = strings.Join(strings.Fields(html.UnescapeString(val)), " ")
		switch strings.ToLower(name) {
		case "citation_title":
			if title == "" {
				title = val
			}
		case "citation_author":
			if strings.Contains(val, ",") {
				parts := strings.SplitN(val, ",", 2)
				creators = append(creators, model.Creator{
					Family: strings.TrimSpace(parts[0]),
					Given:  strings.TrimSpace(parts[1]),
					Role:   "author",
				})
			} else {
				fields := strings.Fields(val)
				if len(fields) == 1 {
					creators = append(creators, model.Creator{Literal: fields[0], Role: "author"})
				} else if len(fields) > 1 {
					creators = append(creators, model.Creator{
						Family: fields[len(fields)-1],
						Given:  strings.Join(fields[:len(fields)-1], " "),
						Role:   "author",
					})
				}
			}
		case "citation_publication_date", "citation_date":
			if year == 0 && len(val) >= 4 {
				year, _ = strconv.Atoi(val[:4])
			}
		case "citation_journal_title", "citation_conference_title", "citation_inbook_title":
			if val != "" {
				aliases = append(aliases, val)
			}
		}
	}
	// JMLR sometimes omits citation_publication_date on v23 HTML; extract year from volume 23 (2022) if missing.
	if year == 0 && strings.Contains(metaURL, "/v23/") {
		year = 2022
	}
	if year == 0 && strings.Contains(metaURL, "/CVPR2023/") {
		year = 2023
	}
	if title == "" || len(creators) == 0 {
		return metadataeval.GroundTruth{}, fmt.Errorf("missing Highwire metadata on %s (title=%q creators=%d)", metaURL, title, len(creators))
	}
	return metadataeval.GroundTruth{
		Title:        title,
		Creators:     creators,
		Year:         year,
		VenueAliases: aliases,
	}, nil
}
