package scrape

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/privacy"
)

type arxivGoldenCase struct {
	ID           string                   `json:"id"`
	Filename     string                   `json:"filename"`
	PageCount    int                      `json:"pageCount"`
	Metadata     pdftext.DocumentMetadata `json:"metadata"`
	Page1        pdftext.Page             `json:"page1"`
	WantArXivID  string                   `json:"wantArxivId"`
	WantArXivVer string                   `json:"wantArxivVersion"`
	WantTitle    string                   `json:"wantTitle"`
	WantYear     int                      `json:"wantYear"`
	WantAuthors  []string                 `json:"wantAuthors"`
}

func TestArXivCorpusGoldenExtraction(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "arxiv_corpus_golden.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	var cases []arxivGoldenCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatalf("decode golden fixture: %v", err)
	}
	if len(cases) != 20 {
		t.Fatalf("len(cases) = %d, want 20", len(cases))
	}

	for _, tc := range cases {
		t.Run(tc.ID, func(t *testing.T) {
			// Test with a non-arXiv filename to prove extraction succeeds from page-1
			// margin stamp / text / metadata even after user file renaming.
			res := IdentifyFromPage("renamed_paper.pdf", tc.Page1, tc.Metadata, tc.PageCount)
			gotID, gotVer := res.ConfidentArXiv()
			if gotID != tc.WantArXivID || gotVer != tc.WantArXivVer {
				t.Errorf("ConfidentArXiv() = (%q, %q), want (%q, %q)", gotID, gotVer, tc.WantArXivID, tc.WantArXivVer)
			}
			if res.PrimaryArXiv() != tc.WantArXivID {
				t.Errorf("PrimaryArXiv() = %q, want %q", res.PrimaryArXiv(), tc.WantArXivID)
			}
			if gotTitle := res.BestTitle(); gotTitle != tc.WantTitle {
				t.Errorf("BestTitle() = %q, want %q", gotTitle, tc.WantTitle)
			}
			if gotYear := res.BestYear(); gotYear != tc.WantYear {
				t.Errorf("BestYear() = %d, want %d", gotYear, tc.WantYear)
			}
			var gotAuthors []string
			for _, cr := range res.BestCreators() {
				if cr.Family != "" || cr.Given != "" {
					gotAuthors = append(gotAuthors, strings.TrimSpace(cr.Given+" "+cr.Family))
				} else {
					gotAuthors = append(gotAuthors, cr.Literal)
				}
			}
			if !reflect.DeepEqual(gotAuthors, tc.WantAuthors) {
				t.Errorf("BestCreators() = %v, want %v", gotAuthors, tc.WantAuthors)
			}
		})
	}
}

func TestIdentify_PrefersSaneEmbeddedXMPAndInfo(t *testing.T) {
	// 1. Reject arXiv stamp in Meta.Title (e.g. 1409.3215.pdf) and prefer page-1 title.
	pageSeq := pdftext.Page{
		Number: 1,
		Width:  612,
		Height: 792,
		Text:   "Sequence to Sequence Learning with Neural Networks\nIlya Sutskever, Oriol Vinyals, Quoc V. Le",
		Lines: []pdftext.Line{
			{Text: "Sequence to Sequence Learning with Neural Networks", FontSize: 17, Rect: pdftext.Rect{Left: 100, Bottom: 660, Right: 500, Top: 680}},
			{Text: "Ilya Sutskever, Oriol Vinyals, Quoc V. Le", FontSize: 10, Rect: pdftext.Rect{Left: 100, Bottom: 620, Right: 500, Top: 632}},
		},
	}
	resSeq := IdentifyFromPage("seq2seq.pdf", pageSeq, pdftext.DocumentMetadata{
		Title: "arXiv:1409.3215v3  [cs.CL]  14 Dec 2014",
	}, 9)
	if resSeq.BestTitle() != "Sequence to Sequence Learning with Neural Networks" {
		t.Fatalf("BestTitle() = %q, want page-1 title instead of arXiv stamp Meta.Title", resSeq.BestTitle())
	}
	if gotID, gotVer := resSeq.ConfidentArXiv(); gotID != "1409.3215" || gotVer != "v3" {
		t.Fatalf("ConfidentArXiv() = (%q, %q), want (1409.3215, v3)", gotID, gotVer)
	}

	// 2. Prefer sane XMP title & authors when consistent with page 1 and page-1 extraction is noisy.
	pageNoisy := pdftext.Page{
		Number: 1,
		Width:  612,
		Height: 792,
		Text:   "AN IMAGE IS WORTH 16X16 WORDS: TRANSFORMERS FOR IMAGE RECOGNITION AT SCALE\nAlexey Dosovitskiy Lucas Beyer",
		Lines: []pdftext.Line{
			{Text: "AN IMAGE IS WORTH 16X16 WORDS: TRANSFORMERS FOR IMAGE RECOGNITION AT SCALE", FontSize: 17, Rect: pdftext.Rect{Left: 100, Bottom: 680, Right: 500, Top: 700}},
		},
	}
	resXMP := IdentifyFromPage("arXiv_2010.11929v2.pdf", pageNoisy, pdftext.DocumentMetadata{
		XMP: &pdftext.XMPMetadata{
			Title:   "An Image is Worth 16x16 Words: Transformers for Image Recognition at Scale",
			Authors: []string{"Alexey Dosovitskiy", "Lucas Beyer"},
			ArXivID: "2010.11929v2",
		},
	}, 22)
	if resXMP.BestTitle() != "An Image is Worth 16x16 Words: Transformers for Image Recognition at Scale" {
		t.Fatalf("BestTitle() = %q, want sane XMP title", resXMP.BestTitle())
	}
	if len(resXMP.BestCreators()) != 2 {
		t.Fatalf("BestCreators() = %+v, want 2 XMP authors", resXMP.BestCreators())
	}
	if gotID, gotVer := resXMP.ConfidentArXiv(); gotID != "2010.11929" || gotVer != "v2" {
		t.Fatalf("ConfidentArXiv() = (%q, %q), want (2010.11929, v2)", gotID, gotVer)
	}
}

func TestIdentify_AuthorSplittingAndStampSkipping(t *testing.T) {
	// Vertical margin arXiv stamp positioned between Title and Authors must not
	// terminate author scanning (Attention Is All You Need pattern), and space-
	// separated or footnote-delimited authors without commas must split cleanly.
	page := pdftext.Page{
		Number: 1,
		Width:  612,
		Height: 792,
		Text:   "Attention Is All You Need\nAshish Vaswani\nNoam Shazeer\nZe Liu†* Yutong Lin†*\nMark Sandler Andrew Howard Menglong Zhu",
		Lines: []pdftext.Line{
			{Text: "Attention Is All You Need", FontSize: 17.2, Rect: pdftext.Rect{Left: 200, Bottom: 630, Right: 400, Top: 645}},
			{Text: "arXiv:1706.03762v7 [cs.CL] 2 Aug 2023", FontSize: 20, Rect: pdftext.Rect{Left: 18, Bottom: 237, Right: 36, Top: 576}},
			{Text: "Ashish Vaswani∗", FontSize: 10, Rect: pdftext.Rect{Left: 130, Bottom: 549, Right: 200, Top: 556}},
			{Text: "Noam Shazeer∗", FontSize: 10, Rect: pdftext.Rect{Left: 240, Bottom: 549, Right: 300, Top: 556}},
			{Text: "Ze Liu†* Yutong Lin†*", FontSize: 10, Rect: pdftext.Rect{Left: 140, Bottom: 520, Right: 260, Top: 530}},
			{Text: "Mark Sandler Andrew Howard Menglong Zhu", FontSize: 10, Rect: pdftext.Rect{Left: 100, Bottom: 495, Right: 480, Top: 505}},
			{Text: "Facebook AI Research", FontSize: 10, Rect: pdftext.Rect{Left: 200, Bottom: 475, Right: 350, Top: 485}},
			{Text: "Abstract", FontSize: 12, Rect: pdftext.Rect{Left: 146, Bottom: 440, Right: 190, Top: 450}},
		},
	}
	res := IdentifyFromPage("renamed.pdf", page, pdftext.DocumentMetadata{}, 15)
	var got []string
	for _, cr := range res.BestCreators() {
		got = append(got, strings.TrimSpace(cr.Given+" "+cr.Family))
	}
	want := []string{
		"Ashish Vaswani",
		"Noam Shazeer",
		"Ze Liu",
		"Yutong Lin",
		"Mark Sandler",
		"Andrew Howard",
		"Menglong Zhu",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BestCreators() = %v, want %v", got, want)
	}
}

type goldenStubScraper struct {
	name  string
	sends QueryKind
	fn    func(ctx context.Context, d Draft) (Patch, error)
}

func (s goldenStubScraper) Name() string     { return s.name }
func (s goldenStubScraper) Sends() QueryKind { return s.sends }
func (s goldenStubScraper) Applies(d Draft) bool {
	if s.sends == QueryIdentifier {
		return d.DOI != "" || d.ArXivID != ""
	}
	return strings.TrimSpace(d.Title) != ""
}
func (s goldenStubScraper) Scrape(ctx context.Context, d Draft) (Patch, error) {
	return s.fn(ctx, d)
}

func TestIdentify_ReviewGateRegressions(t *testing.T) {
	// 1. MUST-FIX 3: Non-arXiv CVPR page-1 copyright/conference year ("© 2016 IEEE")
	// beats stale catalog XMP dc:date fallback.
	resnetPage := pdftext.Page{
		Number: 1,
		Width:  612,
		Height: 792,
		Text:   "Deep Residual Learning for Image Recognition\n1. Introduction\n© 2016 IEEE",
		Lines: []pdftext.Line{
			{Text: "Deep Residual Learning for Image Recognition", FontSize: 16, Rect: pdftext.Rect{Left: 100, Bottom: 700, Right: 500, Top: 716}},
			{Text: "1. Introduction", FontSize: 12, Rect: pdftext.Rect{Left: 72, Bottom: 600, Right: 200, Top: 612}},
			{Text: "© 2016 IEEE", FontSize: 8, Rect: pdftext.Rect{Left: 72, Bottom: 36, Right: 180, Top: 44}},
		},
	}
	resnetRes := IdentifyFromPage("resnet_cvpr.pdf", resnetPage, pdftext.DocumentMetadata{
		XMP: &pdftext.XMPMetadata{
			Date: "2022-05-01",
		},
	}, 12)
	if resnetRes.BestYear() != 2016 {
		t.Fatalf("ResNet BestYear() = %d, want 2016 from page-1 footer over XMP fallback", resnetRes.BestYear())
	}

	// 2. MUST-FIX 4: CJK and accented Latin authors with numeric/Greek superscripts,
	// plus human names matching ambiguous affiliation words (Springer, Mila, Wiley).
	cjkPage := pdftext.Page{
		Number: 1,
		Width:  612,
		Height: 792,
		Text:   "深度残差网络研究\n何恺明1, 张祥雨2",
		Lines: []pdftext.Line{
			{Text: "深度残差网络研究", FontSize: 16, Rect: pdftext.Rect{Left: 100, Bottom: 700, Right: 400, Top: 716}},
			{Text: "何恺明1, 张祥雨2", FontSize: 10, Rect: pdftext.Rect{Left: 120, Bottom: 660, Right: 360, Top: 672}},
			{Text: "Abstract", FontSize: 12, Rect: pdftext.Rect{Left: 72, Bottom: 610, Right: 140, Top: 622}},
		},
	}
	cjkRes := IdentifyFromPage("cjk_authors.pdf", cjkPage, pdftext.DocumentMetadata{}, 5)
	if got := creatorNamesList(cjkRes.BestCreators()); !reflect.DeepEqual(got, []string{"何恺明", "张祥雨"}) {
		t.Fatalf("CJK BestCreators() = %v, want [何恺明 张祥雨]", got)
	}

	latinPage := pdftext.Page{
		Number: 1,
		Width:  612,
		Height: 792,
		Text:   "Graph Attention Networks Extended\nPetar Veličković1, Zoltán Szabó2, Kamilė Lukošiūtėα\nJacob Mitchell Springer, Suhas Kotha, Aditi Raghunathan\nMila Nikolova, John Wiley",
		Lines: []pdftext.Line{
			{Text: "Graph Attention Networks Extended", FontSize: 16, Rect: pdftext.Rect{Left: 100, Bottom: 710, Right: 450, Top: 726}},
			{Text: "Petar Veličković1, Zoltán Szabó2, Kamilė Lukošiūtėα", FontSize: 10, Rect: pdftext.Rect{Left: 80, Bottom: 675, Right: 520, Top: 685}},
			{Text: "Jacob Mitchell Springer, Suhas Kotha, Aditi Raghunathan", FontSize: 10, Rect: pdftext.Rect{Left: 80, Bottom: 655, Right: 520, Top: 665}},
			{Text: "Mila Nikolova, John Wiley", FontSize: 10, Rect: pdftext.Rect{Left: 80, Bottom: 635, Right: 350, Top: 645}},
			{Text: "Abstract", FontSize: 12, Rect: pdftext.Rect{Left: 72, Bottom: 600, Right: 140, Top: 612}},
		},
	}
	latinRes := IdentifyFromPage("unicode_and_surnames.pdf", latinPage, pdftext.DocumentMetadata{}, 5)
	wantLatin := []string{
		"Petar Veličković",
		"Zoltán Szabó",
		"Kamilė Lukošiūtė",
		"Jacob Mitchell Springer",
		"Suhas Kotha",
		"Aditi Raghunathan",
		"Mila Nikolova",
		"John Wiley",
	}
	if got := creatorNamesList(latinRes.BestCreators()); !reflect.DeepEqual(got, wantLatin) {
		t.Fatalf("Latin/surname BestCreators() = %v, want %v", got, wantLatin)
	}

	// 3. NIT 2: Discrete XMP dc:creator entries preserve multi-word Spanish names.
	xmpCreators := extractEmbeddedAuthors(pdftext.DocumentMetadata{
		XMP: &pdftext.XMPMetadata{
			Authors: []string{"Juan Carlos García López", "Ana María Rodríguez"},
		},
	})
	if len(xmpCreators) != 2 ||
		creatorMatchSeed(xmpCreators[0]) != "Juan Carlos García López" ||
		creatorMatchSeed(xmpCreators[1]) != "Ana María Rodríguez" {
		t.Fatalf("extractEmbeddedAuthors XMP = %+v, want 2 intact multi-word names", xmpCreators)
	}
}

func creatorNamesList(creators []model.Creator) []string {
	out := make([]string, 0, len(creators))
	for _, cr := range creators {
		out = append(out, creatorMatchSeed(cr))
	}
	return out
}

func TestOrchestrator_ClearsUnverifiedIdentifyArXivIDOnStatusOK(t *testing.T) {
	// MUST-FIX 2: When an unverified identify-sourced ArXivID fails cross-check
	// (or goes unverified) and title search promotes a verified DOI work without
	// an arXiv ID, status=ok MUST clear ArXivID and must NOT synthesize OA arXiv URL.
	orch := NewOrchestrator(OrchestratorConfig{
		Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
		Scrapers: []Scraper{
			goldenStubScraper{
				name:  "arxiv",
				sends: QueryIdentifier,
				fn: func(_ context.Context, d Draft) (Patch, error) {
					return Patch{
						Source:  "arxiv",
						ArXivID: d.ArXivID,
						Title:   "Deep Residual Learning for Image Recognition",
					}, nil
				},
			},
			goldenStubScraper{
				name:  "crossref",
				sends: QueryTitle,
				fn: func(_ context.Context, d Draft) (Patch, error) {
					y := 2017
					return Patch{
						Source: "crossref",
						Type:   "inproceedings",
						Title:  "Attention Is All You Need",
						DOI:    "10.5555/3295222.3295349",
						Year:   &y,
					}, nil
				},
			},
		},
	})

	existing := &model.Paper{
		ID:      "p-stale-id",
		Title:   "Attention Is All You Need",
		ArXivID: "1512.03385",
		Extra: map[string]any{
			"arxiv_version": "v2",
		},
		FieldSources: map[string]string{
			FieldArXivID: SourceIdentify,
		},
	}
	idRes := IdentifyResult{
		GuessedTitle:  "Attention Is All You Need",
		FirstPageText: "Attention Is All You Need\nSee also ResNet arXiv:1512.03385",
		ArXivIDs: []IdentifierCandidate{
			{Value: "1512.03385", Origin: OriginArXivStamp},
		},
	}
	outcome, err := orch.ScrapeIdentified(context.Background(), idRes, existing)
	if err != nil {
		t.Fatalf("ScrapeIdentified: %v", err)
	}
	if outcome.Status != model.StatusOK {
		t.Fatalf("Status = %q, want ok (reason=%q)", outcome.Status, outcome.NeedsReviewReason)
	}
	if outcome.Patch.ArXivID != "" {
		t.Fatalf("Patch.ArXivID = %q, want empty", outcome.Patch.ArXivID)
	}
	if !outcome.Patch.ClearArXivID {
		t.Fatalf("Patch.ClearArXivID = false, want true so wire/store clears stale identify arxiv_id")
	}
	if v, ok := outcome.Patch.Extra["arxiv_version"]; ok && v != nil {
		t.Fatalf("unexpected stale identify extra.arxiv_version leaked into Patch.Extra: %v", v)
	}
	if ev, _ := outcome.Patch.Extra[model.ExtraKeyOpenAccessEvidence].(string); ev == model.OAEvidenceArXiv {
		t.Fatalf("unexpected OAEvidenceArXiv leaked from unverified arxiv_id: %+v", outcome.Patch.Extra)
	}
}
