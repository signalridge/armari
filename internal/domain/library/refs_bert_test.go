package library_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/scrape"
)

func loadBERTParsedRefs(t *testing.T) []library.ParsedRef {
	t.Helper()
	teiPath := filepath.Join("..", "parse", "testdata", "external", "bert.grobid.tei.xml")
	rawXML, err := os.ReadFile(teiPath)
	if err != nil {
		t.Fatalf("read BERT TEI fixture: %v", err)
	}
	out, err := parse.ParseGROBIDTEI(rawXML, "bert-sha256", "0.9.1", "test-cfg", nil)
	if err != nil {
		t.Fatalf("ParseGROBIDTEI(BERT): %v", err)
	}
	if len(out.References) < 50 {
		t.Fatalf("expected >= 50 parsed references in BERT TEI, got %d", len(out.References))
	}
	refs := make([]library.ParsedRef, len(out.References))
	for i, r := range out.References {
		refs[i] = library.ParsedRef{
			Ordinal: r.Ordinal,
			Raw:     r.Raw,
			Title:   r.Title,
			Authors: r.Authors,
			Year:    r.Year,
			DOI:     r.DOI,
		}
	}
	return refs
}

type arXivRefSpec struct {
	Title   string
	Year    int
	ArXivID string
}

// Real metadata from the arXiv Atom feed (export.arxiv.org/api/query) for
// 10 real arXiv papers cited in BERT (1810.04805).
func bertTenArXivSpecs() []arXivRefSpec {
	return []arXivRefSpec{
		{
			Title:   "Character-Level Language Modeling with Deeper Self-Attention",
			Year:    2018,
			ArXivID: "1808.04444",
		},
		{
			Title:   "One Billion Word Benchmark for Measuring Progress in Statistical Language Modeling",
			Year:    2013,
			ArXivID: "1312.3005",
		},
		{
			Title:   "MaskGAN: Better Text Generation via Filling in the______",
			Year:    2018,
			ArXivID: "1801.07736",
		},
		{
			Title:   "Gaussian Error Linear Units (GELUs)",
			Year:    2016,
			ArXivID: "1606.08415",
		},
		{
			Title:   "Discourse-Based Objectives for Fast Unsupervised Sentence Representation Learning",
			Year:    2017,
			ArXivID: "1705.00557",
		},
		{
			Title:   "U-Net: Machine Reading Comprehension with Unanswerable Questions",
			Year:    2018,
			ArXivID: "1810.06638",
		},
		{
			Title:   "Neural Network Acceptability Judgments",
			Year:    2018,
			ArXivID: "1805.12471",
		},
		{
			Title:   "Google's Neural Machine Translation System: Bridging the Gap between Human and Machine Translation",
			Year:    2016,
			ArXivID: "1609.08144",
		},
		{
			Title:   "Attention Is All You Need",
			Year:    2017,
			ArXivID: "1706.03762", // BERT b44 cites NeurIPS without arXiv ID, so still exercises normalized title+year
		},
		{
			Title:   "GLUE: A Multi-Task Benchmark and Analysis Platform for Natural Language Understanding",
			Year:    2018,
			ArXivID: "1804.07461", // BERT b46 cites BlackboxNLP without arXiv ID, so still exercises normalized title+year
		},
	}
}

func TestBERTAndTenCitedPapersForwardAndReverseOrderAtLeastEightEdges(t *testing.T) {
	ctx := context.Background()
	bertRefs := loadBERTParsedRefs(t)
	tenSpecs := bertTenArXivSpecs()

	runOrder := func(t *testing.T, bertFirst bool) {
		t.Helper()
		lib, db, _ := openTestLibrary(t, nil)
		rematchOpts := library.RematchOptions{NormalizeTitle: scrape.NormalizeTitle}

		insertBERT := func() model.Paper {
			y := 2018
			bert := model.Paper{
				Status:  model.StatusOK,
				Type:    "preprint",
				Title:   "BERT: Pre-training of Deep Bidirectional Transformers for Language Understanding",
				Year:    &y,
				ArXivID: "1810.04805",
			}
			if err := lib.CreatePaper(ctx, &bert); err != nil {
				t.Fatalf("CreatePaper(BERT): %v", err)
			}
			if err := db.WithTx(ctx, func(tx *sql.Tx) error {
				return library.SaveParsedRefsTx(ctx, tx, bert.ID, bertRefs, rematchOpts)
			}); err != nil {
				t.Fatalf("SaveParsedRefsTx(BERT): %v", err)
			}
			return bert
		}

		insertTenCited := func() []model.Paper {
			papers := make([]model.Paper, 0, len(tenSpecs))
			for _, spec := range tenSpecs {
				yr := spec.Year
				p := model.Paper{
					Status:  model.StatusOK,
					Type:    "preprint",
					Title:   spec.Title,
					Year:    &yr,
					ArXivID: spec.ArXivID,
				}
				if err := lib.CreatePaper(ctx, &p); err != nil {
					t.Fatalf("CreatePaper(%s): %v", spec.Title, err)
				}
				papers = append(papers, p)
			}
			return papers
		}

		var bert model.Paper
		var cited []model.Paper
		if bertFirst {
			bert = insertBERT()
			cited = insertTenCited()
			var stats library.RefMatchStats
			if err := db.WithTx(ctx, func(tx *sql.Tx) error {
				var rErr error
				stats, rErr = library.RematchRefsTx(ctx, tx, rematchOpts)
				return rErr
			}); err != nil {
				t.Fatalf("RematchRefsTx: %v", err)
			}
			if stats.Matched < 8 {
				t.Fatalf("RematchRefsTx matched = %d, want >= 8", stats.Matched)
			}
		} else {
			cited = insertTenCited()
			bert = insertBERT()
		}

		var matchedCount int
		if err := db.Reader().QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT matched_paper_id)
			FROM refs
			WHERE paper_id = ? AND matched_paper_id IS NOT NULL
		`, bert.ID).Scan(&matchedCount); err != nil {
			t.Fatalf("count matched refs: %v", err)
		}
		if matchedCount < 8 {
			t.Fatalf("BERT matched %d distinct cited papers, want >= 8 (forward=%v)", matchedCount, bertFirst)
		}

		// Add a second distinct paper sharing the exact same title+year as "Attention Is All You Need"
		// (without arXiv ID in BERT's ref b44), then rematch: the previously matched ref must become
		// ambiguous (unlinked) and ListAmbiguousRefCandidates must list both candidates without auto-linking.
		y2017 := 2017
		twin := model.Paper{
			Status: model.StatusOK,
			Type:   "article",
			Title:  "Attention Is All You Need",
			Year:   &y2017,
			DOI:    "10.1000/attention-twin",
		}
		if err := lib.CreatePaper(ctx, &twin); err != nil {
			t.Fatalf("CreatePaper(twin): %v", err)
		}
		var ambigLogged int
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := library.RematchRefsTx(ctx, tx, library.RematchOptions{
				NormalizeTitle: scrape.NormalizeTitle,
				OnAmbiguous: func(paperID string, ordinal int, title, reason string, candCount int) {
					ambigLogged++
				},
			})
			return err
		}); err != nil {
			t.Fatalf("RematchRefsTx after twin: %v", err)
		}
		if ambigLogged == 0 {
			t.Fatalf("expected ambiguity callback when duplicate Attention paper added")
		}

		// Find original Attention paper ID.
		var attentionOrigID string
		for _, p := range cited {
			if p.Title == "Attention Is All You Need" {
				attentionOrigID = p.ID
				break
			}
		}

		// Verify Attention ref is unlinked (matched_paper_id IS NULL) and candidates are listed.
		ambigList, err := lib.ListAmbiguousRefCandidates(ctx, bert.ID, false, rematchOpts)
		if err != nil {
			t.Fatalf("ListAmbiguousRefCandidates: %v", err)
		}
		var foundAttention bool
		for _, item := range ambigList {
			if library.NormalizeTitle(item.Title) == "attention is all you need" {
				foundAttention = true
				if item.Reason != "ambiguous_title" {
					t.Fatalf("Attention ambiguity reason = %q, want ambiguous_title", item.Reason)
				}
				var gotIDs []string
				for _, c := range item.Candidates {
					gotIDs = append(gotIDs, c.PaperID)
				}
				if !slices.Contains(gotIDs, attentionOrigID) || !slices.Contains(gotIDs, twin.ID) || len(gotIDs) != 2 {
					t.Fatalf("Attention candidates = %v, want [%s, %s]", gotIDs, attentionOrigID, twin.ID)
				}
			}
		}
		if !foundAttention {
			t.Fatalf("expected Attention Is All You Need in ListAmbiguousRefCandidates, got %+v", ambigList)
		}

		// Also verify private twin is hidden from candidate list when allowPrivate=false.
		y2018 := 2018
		privGlue := model.Paper{
			Status:  model.StatusOK,
			Type:    "article",
			Title:   "GLUE: A Multi-Task Benchmark and Analysis Platform for Natural Language Understanding",
			Year:    &y2018,
			DOI:     "10.1000/glue-private-copy",
			Private: true,
		}
		if err := lib.CreatePaper(ctx, &privGlue); err != nil {
			t.Fatalf("CreatePaper(privGlue): %v", err)
		}
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := library.RematchRefsTx(ctx, tx, rematchOpts)
			return err
		}); err != nil {
			t.Fatalf("RematchRefsTx after privGlue: %v", err)
		}
		pubAmbig, err := lib.ListAmbiguousRefCandidates(ctx, bert.ID, false, rematchOpts)
		if err != nil {
			t.Fatalf("ListAmbiguousRefCandidates public: %v", err)
		}
		for _, item := range pubAmbig {
			if len(item.Candidates) < 2 {
				t.Fatalf("allowPrivate=false emitted <2 candidates (private existence oracle): %+v", item)
			}
			if library.NormalizeTitle(item.Title) == "glue a multi task benchmark and analysis platform for natural language understanding" {
				t.Fatalf("GLUE must not appear in public ambiguity list when colliding only with privGlue: %+v", item)
			}
			for _, c := range item.Candidates {
				if c.PaperID == privGlue.ID {
					t.Fatalf("private candidate leaked into public ListAmbiguousRefCandidates: %+v", c)
				}
			}
		}
	}

	t.Run("ForwardBERTFirst", func(t *testing.T) { runOrder(t, true) })
	t.Run("ReverseCitedPapersFirst", func(t *testing.T) { runOrder(t, false) })
}

type atomFeed struct {
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID        string `xml:"id"`
	Title     string `xml:"title"`
	Published string `xml:"published"`
}

// TestBERTAndTenRealArXivPDFsEndToEnd exercises the real BERT PDF (1810.04805)
// and 10 real referenced arXiv PDFs downloaded into ARMARI_REAL_ARXIV_DIR.
func TestBERTAndTenRealArXivPDFsEndToEnd(t *testing.T) {
	dir := os.Getenv("ARMARI_REAL_ARXIV_DIR")
	if dir == "" {
		t.Skip("ARMARI_REAL_ARXIV_DIR not set; skipping real arXiv PDF end-to-end test")
	}

	ctx := context.Background()
	ext, err := pdftext.NewPDFiumExtractor(ctx)
	if err != nil {
		t.Fatalf("NewPDFiumExtractor: %v", err)
	}
	defer ext.Close()

	// Parse real arXiv Atom feed downloaded alongside the PDFs.
	feedBytes, err := os.ReadFile(filepath.Join(dir, "arxiv_feed.xml"))
	if err != nil {
		t.Fatalf("read arxiv_feed.xml: %v", err)
	}
	var feed atomFeed
	if err := xml.Unmarshal(feedBytes, &feed); err != nil {
		t.Fatalf("unmarshal arxiv_feed.xml: %v", err)
	}
	metaByArXiv := make(map[string]arXivRefSpec, len(feed.Entries))
	for _, e := range feed.Entries {
		aid, _, ok := ident.NormalizeArXiv(e.ID)
		if !ok {
			continue
		}
		yr := 0
		if len(e.Published) >= 4 {
			yr, _ = strconv.Atoi(e.Published[:4])
		}
		title := strings.Join(strings.Fields(e.Title), " ")
		metaByArXiv[aid] = arXivRefSpec{Title: title, Year: yr, ArXivID: aid}
	}

	// Verify all 11 real PDFs exist, have valid text extracted via PDFium, and match their arXiv IDs.
	allIDs := []string{
		"1810.04805", // BERT
		"1808.04444", "1312.3005", "1801.07736", "1606.08415", "1705.00557",
		"1810.06638", "1805.12471", "1609.08144", "1706.03762", "1804.07461",
	}
	type realPDFDoc struct {
		arXivID string
		sha256  string
		size    int64
		spec    arXivRefSpec
		fullTxt string
	}
	docs := make(map[string]realPDFDoc, len(allIDs))
	builtin := parse.NewBuiltin(ext)
	for _, id := range allIDs {
		pdfPath := filepath.Join(dir, id+".pdf")
		rawPDF, err := os.ReadFile(pdfPath)
		if err != nil {
			t.Fatalf("read real PDF %s: %v", pdfPath, err)
		}
		sum := sha256.Sum256(rawPDF)
		res, err := builtin.Parse(ctx, pdfPath)
		if err != nil {
			t.Fatalf("builtin.Parse(%s): %v", id, err)
		}
		if len(res.Doc.Pages) == 0 || res.PagesOK == 0 {
			t.Fatalf("expected non-empty parsed pages for %s, got pages=%d ok=%d", id, len(res.Doc.Pages), res.PagesOK)
		}
		var b strings.Builder
		for _, blk := range res.Doc.Blocks {
			b.WriteString(blk.Text)
			b.WriteByte('\n')
		}
		fullTxt := b.String()
		spec, ok := metaByArXiv[id]
		if !ok {
			t.Fatalf("missing %s in arxiv_feed.xml", id)
		}
		docs[id] = realPDFDoc{
			arXivID: id,
			sha256:  hex.EncodeToString(sum[:]),
			size:    int64(len(rawPDF)),
			spec:    spec,
			fullTxt: fullTxt,
		}
	}

	// Confirm the real BERT PDF text actually cites key arXiv IDs & titles.
	bertTxt := docs["1810.04805"].fullTxt
	for _, needle := range []string{"1808.04444", "1312.3005", "1801.07736", "1810.06638", "1805.12471", "1609.08144", "Attention is all you need"} {
		if !strings.Contains(bertTxt, needle) {
			t.Fatalf("real BERT PDF text missing expected reference %q", needle)
		}
	}

	bertRefs := loadBERTParsedRefs(t)

	for _, bertFirst := range []bool{true, false} {
		l, sdb, _ := openTestLibrary(t, nil)
		importDoc := func(d realPDFDoc) model.Paper {
			yr := d.spec.Year
			p := model.Paper{
				Status:  model.StatusOK,
				Type:    "preprint",
				Title:   d.spec.Title,
				Year:    &yr,
				ArXivID: d.arXivID,
			}
			if err := l.CreatePaper(ctx, &p); err != nil {
				t.Fatalf("CreatePaper(%s): %v", d.arXivID, err)
			}
			if err := sdb.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `
					INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, added_at)
					VALUES (?, ?, 'main', 'linked', ?, 'application/pdf', ?, ?, 1000, 1, 1, 1000)
				`, "att-"+d.arXivID, p.ID, filepath.Join(dir, d.arXivID+".pdf"), d.sha256, d.size)
				return err
			}); err != nil {
				t.Fatalf("insert attachment(%s): %v", d.arXivID, err)
			}
			if d.arXivID == "1810.04805" {
				if err := sdb.WithTx(ctx, func(tx *sql.Tx) error {
					return library.SaveParsedRefsTx(ctx, tx, p.ID, bertRefs, library.RematchOptions{NormalizeTitle: scrape.NormalizeTitle})
				}); err != nil {
					t.Fatalf("SaveParsedRefsTx(BERT): %v", err)
				}
			}
			return p
		}

		var bertPaper model.Paper
		if bertFirst {
			bertPaper = importDoc(docs["1810.04805"])
			for _, id := range allIDs[1:] {
				importDoc(docs[id])
			}
			if err := sdb.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := library.RematchRefsTx(ctx, tx, library.RematchOptions{NormalizeTitle: scrape.NormalizeTitle})
				return err
			}); err != nil {
				t.Fatalf("RematchRefsTx: %v", err)
			}
		} else {
			for _, id := range allIDs[1:] {
				importDoc(docs[id])
			}
			bertPaper = importDoc(docs["1810.04805"])
		}

		var matched int
		if err := sdb.Reader().QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT matched_paper_id)
			FROM refs
			WHERE paper_id = ? AND matched_paper_id IS NOT NULL
		`, bertPaper.ID).Scan(&matched); err != nil {
			t.Fatalf("count matched: %v", err)
		}
		t.Logf("Real arXiv BERT+10 (bertFirst=%v): matched %d/10 distinct cited papers", bertFirst, matched)
		if matched < 8 {
			t.Fatalf("real arXiv BERT+10 matched %d, want >= 8", matched)
		}
	}
}

func TestListAmbiguousRefCandidates_DOIArXivAndPrivacy(t *testing.T) {
	ctx := context.Background()
	lib, db, _ := openTestLibrary(t, nil)

	y := 2020
	citing := model.Paper{Status: model.StatusOK, Type: "article", Title: "Citing Survey", Year: &y}
	privCiting := model.Paper{Status: model.StatusOK, Type: "article", Title: "Private Citing", Year: &y, Private: true}
	doiA := model.Paper{Status: model.StatusOK, Type: "article", Title: "DOI Dup A", Year: &y, DOI: "10.1000/dup-doi"}
	doiB := model.Paper{Status: model.StatusOK, Type: "article", Title: "DOI Dup B", Year: &y, DOI: "10.1000/dup-doi"}
	arxA := model.Paper{Status: model.StatusOK, Type: "preprint", Title: "ArXiv Dup A", Year: &y, ArXivID: "2001.00001"}
	arxB := model.Paper{Status: model.StatusOK, Type: "preprint", Title: "ArXiv Dup B", Year: &y, ArXivID: "2001.00001"}

	for _, p := range []*model.Paper{&citing, &privCiting, &doiA, &doiB, &arxA, &arxB} {
		if err := lib.CreatePaper(ctx, p); err != nil {
			t.Fatalf("CreatePaper(%s): %v", p.Title, err)
		}
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		return library.SaveParsedRefsTx(ctx, tx, citing.ID, []library.ParsedRef{
			{Ordinal: 1, Raw: "Dup DOI ref", Title: "Ref 1", DOI: "10.1000/dup-doi"},
			{Ordinal: 2, Raw: "Dup arXiv ref arXiv:2001.00001", Title: "Ref 2"},
		}, library.RematchOptions{})
	}); err != nil {
		t.Fatalf("SaveParsedRefsTx: %v", err)
	}

	ambig, err := lib.ListAmbiguousRefCandidates(ctx, citing.ID, false, library.RematchOptions{})
	if err != nil {
		t.Fatalf("ListAmbiguousRefCandidates: %v", err)
	}
	if len(ambig) != 2 {
		t.Fatalf("ambig len = %d, want 2 (%+v)", len(ambig), ambig)
	}
	if ambig[0].Reason != "ambiguous_doi" || len(ambig[0].Candidates) != 2 {
		t.Fatalf("ambig[0] = %+v, want ambiguous_doi with 2 candidates", ambig[0])
	}
	if ambig[1].Reason != "ambiguous_arxiv" || len(ambig[1].Candidates) != 2 {
		t.Fatalf("ambig[1] = %+v, want ambiguous_arxiv with 2 candidates", ambig[1])
	}

	// Private citing paper returns ErrNotFound when allowPrivate=false.
	if _, err := lib.ListAmbiguousRefCandidates(ctx, privCiting.ID, false, library.RematchOptions{}); !errors.Is(err, library.ErrNotFound) {
		t.Fatalf("private citing err = %v, want ErrNotFound", err)
	}
}

func TestListAmbiguousRefCandidates_PublicPlusPrivateCollisionOmitsSingleCandidate(t *testing.T) {
	ctx := context.Background()
	lib, db, _ := openTestLibrary(t, nil)

	y := 2021
	citing := model.Paper{Status: model.StatusOK, Type: "article", Title: "Public Citing Paper", Year: &y}
	pubDOI := model.Paper{Status: model.StatusOK, Type: "article", Title: "Shared DOI Public", Year: &y, DOI: "10.1000/shared-doi"}
	privDOI := model.Paper{Status: model.StatusOK, Type: "article", Title: "Shared DOI Private", Year: &y, DOI: "10.1000/shared-doi", Private: true}
	pubArXiv := model.Paper{Status: model.StatusOK, Type: "preprint", Title: "Shared ArXiv Public", Year: &y, ArXivID: "2101.00001"}
	privArXiv := model.Paper{Status: model.StatusOK, Type: "preprint", Title: "Shared ArXiv Private", Year: &y, ArXivID: "2101.00001", Private: true}
	pubTitle := model.Paper{Status: model.StatusOK, Type: "article", Title: "Shared Unique Title Collision", Year: &y, DOI: "10.1000/pub-only"}
	privTitle := model.Paper{Status: model.StatusOK, Type: "article", Title: "Shared Unique Title Collision", Year: &y, DOI: "10.1000/priv-only", Private: true}

	for _, p := range []*model.Paper{&citing, &pubDOI, &privDOI, &pubArXiv, &privArXiv, &pubTitle, &privTitle} {
		if err := lib.CreatePaper(ctx, p); err != nil {
			t.Fatalf("CreatePaper(%s): %v", p.Title, err)
		}
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		return library.SaveParsedRefsTx(ctx, tx, citing.ID, []library.ParsedRef{
			{Ordinal: 1, Raw: "Shared DOI ref", Title: "Ref 1", DOI: "10.1000/shared-doi"},
			{Ordinal: 2, Raw: "Shared ArXiv ref arXiv:2101.00001", Title: "Ref 2"},
			{Ordinal: 3, Raw: "Shared Unique Title Collision 2021", Title: "Shared Unique Title Collision", Year: &y},
		}, library.RematchOptions{})
	}); err != nil {
		t.Fatalf("SaveParsedRefsTx: %v", err)
	}

	// Unprivileged caller must never receive a 1-candidate ambiguity entry that proves a hidden private duplicate exists.
	pubList, err := lib.ListAmbiguousRefCandidates(ctx, citing.ID, false, library.RematchOptions{})
	if err != nil {
		t.Fatalf("ListAmbiguousRefCandidates(allowPrivate=false): %v", err)
	}
	if pubList == nil || len(pubList) != 0 {
		t.Fatalf("allowPrivate=false got %+v, want non-nil empty slice (no 1-candidate private existence leak)", pubList)
	}

	// Owner with allowPrivate=true sees all 3 collisions with 2 candidates each.
	ownerList, err := lib.ListAmbiguousRefCandidates(ctx, citing.ID, true, library.RematchOptions{})
	if err != nil {
		t.Fatalf("ListAmbiguousRefCandidates(allowPrivate=true): %v", err)
	}
	if len(ownerList) != 3 {
		t.Fatalf("allowPrivate=true len = %d, want 3 (%+v)", len(ownerList), ownerList)
	}
	for _, item := range ownerList {
		if len(item.Candidates) != 2 {
			t.Fatalf("owner item %+v candidates len = %d, want 2", item, len(item.Candidates))
		}
	}
}

func TestListAmbiguousRefCandidates_NilQueryerReturnsInvalidInput(t *testing.T) {
	ctx := context.Background()

	if _, err := library.ListAmbiguousRefCandidates(ctx, nil, "p1", false, library.RematchOptions{}); !errors.Is(err, library.ErrInvalidInput) {
		t.Fatalf("nil queryer err = %v, want ErrInvalidInput", err)
	}

	var nilDB *sql.DB
	if _, err := library.ListAmbiguousRefCandidates(ctx, nilDB, "p1", false, library.RematchOptions{}); !errors.Is(err, library.ErrInvalidInput) {
		t.Fatalf("typed nil *sql.DB err = %v, want ErrInvalidInput", err)
	}

	var nilStore *library.Store
	if _, err := nilStore.ListAmbiguousRefCandidates(ctx, "p1", false, library.RematchOptions{}); !errors.Is(err, library.ErrInvalidInput) {
		t.Fatalf("nil *library.Store err = %v, want ErrInvalidInput", err)
	}
}

func TestRefMatching_CJKShortTitlesAndVenueGuard(t *testing.T) {
	ctx := context.Background()
	lib, db, _ := openTestLibrary(t, nil)

	y := 2021
	citing := model.Paper{Status: model.StatusOK, Type: "article", Title: "中文综述", Year: &y}
	targetMeta := model.Paper{Status: model.StatusOK, Type: "article", Title: "元学习", Year: &y}
	venueLike := model.Paper{Status: model.StatusOK, Type: "article", Title: "软件学报", Year: &y}
	for _, p := range []*model.Paper{&citing, &targetMeta, &venueLike} {
		if err := lib.CreatePaper(ctx, p); err != nil {
			t.Fatalf("CreatePaper(%s): %v", p.Title, err)
		}
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		return library.SaveParsedRefsTx(ctx, tx, citing.ID, []library.ParsedRef{
			{Ordinal: 1, Raw: "元学习 2021", Title: "元学习", Year: &y},
			{Ordinal: 2, Raw: "软件学报 (no year)", Title: "软件学报", Year: nil},
		}, library.RematchOptions{NormalizeTitle: scrape.NormalizeTitle})
	}); err != nil {
		t.Fatalf("SaveParsedRefsTx: %v", err)
	}

	var matched1, matched2 sql.NullString
	if err := db.Reader().QueryRowContext(ctx, `SELECT matched_paper_id FROM refs WHERE paper_id = ? AND ordinal = 1`, citing.ID).Scan(&matched1); err != nil {
		t.Fatalf("query ordinal 1: %v", err)
	}
	if err := db.Reader().QueryRowContext(ctx, `SELECT matched_paper_id FROM refs WHERE paper_id = ? AND ordinal = 2`, citing.ID).Scan(&matched2); err != nil {
		t.Fatalf("query ordinal 2: %v", err)
	}
	if matched1.String != targetMeta.ID {
		t.Fatalf("3-char CJK title with year matched=%q, want %q", matched1.String, targetMeta.ID)
	}
	if matched2.Valid {
		t.Fatalf("4-char CJK venue without year falsely matched %q, want NULL", matched2.String)
	}
}
