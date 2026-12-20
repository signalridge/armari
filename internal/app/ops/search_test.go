package ops_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
)

func seedSearchFulltext(t *testing.T, seeded *testkit.SeededLibrary) {
	t.Helper()
	ctx := context.Background()
	err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for _, sp := range seeded.Papers {
			att := sp.Attachments[0]
			doc := &docjson.Document{
				Parser:           "test",
				ParserVersion:    "2.0.0",
				ConfigHash:       "cfg-" + sp.Paper.ID,
				AttachmentSHA256: att.SHA256,
				Pages: []docjson.Page{
					{Index: 0, Width: 612, Height: 792, Label: "1"},
					{Index: 1, Width: 612, Height: 792, Label: "2"},
					{Index: 2, Width: 612, Height: 792, Label: "3"},
				},
				Blocks: []docjson.Block{
					{
						ID: "h1", Type: docjson.BlockHeading, SectionPath: []string{"1 Introduction"},
						Text:  "1 Introduction",
						Spans: []docjson.Span{{Page: 0, Rect: &model.Rect{0.1, 0.05, 0.5, 0.08}}},
					},
					{
						ID: "p1", Type: docjson.BlockParagraph, SectionPath: []string{"1 Introduction"},
						Text:  "Transformer attention enables long range dependency modeling in " + sp.Paper.Title,
						Spans: []docjson.Span{{Page: 0, Rect: &model.Rect{0.1, 0.1, 0.5, 0.2}}},
					},
					{
						ID: "h2", Type: docjson.BlockHeading, SectionPath: []string{"2 Methods"},
						Text:  "2 Methods",
						Spans: []docjson.Span{{Page: 1, Rect: &model.Rect{0.1, 0.05, 0.5, 0.08}}},
					},
					{
						ID: "p2", Type: docjson.BlockParagraph, SectionPath: []string{"2 Methods"},
						Text:  "Methodology uses sparse gradient checkpoints for memory efficiency.",
						Spans: []docjson.Span{{Page: 1, Rect: &model.Rect{0.1, 0.1, 0.5, 0.2}}},
					},
					{
						ID: "h3", Type: docjson.BlockHeading, SectionPath: []string{"3 Evaluation"},
						Text:  "3 Evaluation",
						Spans: []docjson.Span{{Page: 2, Rect: &model.Rect{0.1, 0.05, 0.5, 0.08}}},
					},
					{
						ID: "p3", Type: docjson.BlockParagraph, SectionPath: []string{"3 Evaluation"},
						Text:  "Benchmark evaluation confirms strong recall across datasets.",
						Spans: []docjson.Span{{Page: 2, Rect: &model.Rect{0.1, 0.1, 0.5, 0.2}}},
					},
					{
						ID: "t1", Type: docjson.BlockTable, SectionPath: []string{"3 Evaluation"},
						Text:     "| Model | Recall |\n| --- | --- |\n| Baseline | 0.85 |\n| SparseGrad | 0.94 |",
						Markdown: "| Model | Recall |\n| --- | --- |\n| Baseline | 0.85 |\n| SparseGrad | 0.94 |",
						Spans:    []docjson.Span{{Page: 2, Rect: &model.Rect{0.1, 0.3, 0.8, 0.5}}},
					},
				},
			}
			prep, err := paperdoc.PrepareFromDoc(sp.Paper.ID, att.ID, att.SHA256, doc, 1000)
			if err != nil {
				return err
			}
			if _, _, err := paperdoc.UpsertTx(ctx, tx, prep); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedSearchFulltext: %v", err)
	}
}

func newSearchTestRegistry(t *testing.T, seeded *testkit.SeededLibrary) *op.Registry {
	t.Helper()
	srch, err := search.New(seeded.DB.Reader(), search.Options{LibraryDir: seeded.LibraryDir})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}
	reg := op.NewRegistry()
	if err := ops.RegisterSearch(reg, ops.SearchDeps{
		Searcher:   srch,
		DB:         seeded.DB,
		LibraryDir: seeded.LibraryDir,
	}); err != nil {
		t.Fatalf("RegisterSearch: %v", err)
	}
	return reg
}

func TestSearchAndStructuredReadingOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	reg := newSearchTestRegistry(t, seeded)
	ctx := context.Background()

	owner := localOwnerCaller()
	remoteReadOnly := remoteReadCaller()
	remoteWithContent := remoteReadCaller()
	remoteWithContent.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)

	pubPaper := seeded.Papers[0].Paper
	privPaper := seeded.Papers[1].Paper

	// 0. Legacy passage.search and fulltext.get are removed.
	for _, legacy := range []string{"passage.search", "fulltext.get"} {
		if _, ok := reg.Get(legacy); ok {
			t.Fatalf("legacy op %q must not be registered", legacy)
		}
	}

	// 1. paper.search by owner: returns public + private hits with snippets, attachments, paths, and openUrl.
	res, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer",
	}))
	if err != nil {
		t.Fatalf("paper.search owner: %v", err)
	}
	var srOut ops.PaperSearchOut
	if err := json.Unmarshal(res.JSON, &srOut); err != nil {
		t.Fatalf("unmarshal PaperSearchOut: %v", err)
	}
	if len(srOut.Data) != 2 {
		t.Fatalf("expected 2 visible papers for owner, got %d (%+v)", len(srOut.Data), srOut.Data)
	}
	if len(srOut.Data[0].Snippets) == 0 || srOut.Data[0].Snippets[0].OpenURL == "" || srOut.Data[0].File == nil || srOut.Data[0].File.Path == "" {
		t.Fatalf("expected owner hit to include snippet, openUrl, and file.path, got %+v", srOut.Data[0])
	}
	if len(srOut.Data[0].Attachments) == 0 {
		t.Fatalf("expected attachments summary on paper.search hit, got %+v", srOut.Data[0])
	}

	// 2. paper.search by remote armari:read caller (no armari:content): excludes private paper, strips snippets and file.path.
	res, err = reg.Invoke(ctx, remoteReadOnly, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer",
	}))
	if err != nil {
		t.Fatalf("paper.search remoteReadOnly: %v", err)
	}
	var srOutRemote ops.PaperSearchOut
	if err := json.Unmarshal(res.JSON, &srOutRemote); err != nil {
		t.Fatalf("unmarshal remote PaperSearchOut: %v", err)
	}
	if len(srOutRemote.Data) != 1 || srOutRemote.Data[0].PaperID != pubPaper.ID {
		t.Fatalf("expected only public paper for remote, got %+v", srOutRemote.Data)
	}
	if len(srOutRemote.Data[0].Snippets) != 0 {
		t.Fatalf("expected snippets redacted without armari:content, got %+v", srOutRemote.Data[0].Snippets)
	}
	if srOutRemote.Data[0].File == nil || srOutRemote.Data[0].File.Path != "" {
		t.Fatalf("expected File present with empty Path for remote caller, got %+v", srOutRemote.Data[0].File)
	}

	// 3. paper.search mode="forest" requires armari:content (returns CodeInsufficientScope without it).
	if _, err := reg.Invoke(ctx, remoteReadOnly, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "sparse gradient",
		Mode:  "forest",
	})); !errors.Is(err, errs.New(errs.CodeInsufficientScope, "")) {
		t.Fatalf("expected CodeInsufficientScope for forest mode without armari:content, got %v", err)
	}

	// paper.search mode="forest" with armari:content returns compact RIT-RAG forest with ancestor closure.
	res, err = reg.Invoke(ctx, remoteWithContent, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "sparse gradient",
		Mode:  "forest",
	}))
	if err != nil {
		t.Fatalf("paper.search forest remoteWithContent: %v", err)
	}
	var forestOut ops.PaperSearchOut
	if err := json.Unmarshal(res.JSON, &forestOut); err != nil {
		t.Fatalf("unmarshal forest PaperSearchOut: %v", err)
	}
	if len(forestOut.Forest) != 1 || forestOut.Forest[0].PaperID != pubPaper.ID || len(forestOut.Forest[0].Nodes) == 0 {
		t.Fatalf("expected 1 public forest paper with nodes, got %+v", forestOut.Forest)
	}

	// 4. paper.outline: requires armari:content, returns nodes, tables, and pageLabels.
	if _, err := reg.Invoke(ctx, remoteReadOnly, "paper.outline", mustMarshal(t, ops.PaperOutlineIn{
		Paper: op.Selector{ID: pubPaper.ID},
	})); !errors.Is(err, errs.New(errs.CodeInsufficientScope, "")) {
		t.Fatalf("expected CodeInsufficientScope for paper.outline without armari:content, got %v", err)
	}
	res, err = reg.Invoke(ctx, owner, "paper.outline", mustMarshal(t, ops.PaperOutlineIn{
		Paper: op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("paper.outline owner: %v", err)
	}
	var outl ops.PaperOutlineOut
	if err := json.Unmarshal(res.JSON, &outl); err != nil {
		t.Fatalf("unmarshal PaperOutlineOut: %v", err)
	}
	if len(outl.Attachments) != 1 || len(outl.Attachments[0].Nodes) < 3 || len(outl.Attachments[0].Tables) != 1 {
		t.Fatalf("unexpected paper.outline: %+v", outl)
	}
	firstNode := outl.Attachments[0].Nodes[0]
	firstTable := outl.Attachments[0].Tables[0]

	// 5. paper.get-content: read by node, stateless known:[hash] dedupe, and CSV table reading.
	res, err = reg.Invoke(ctx, owner, "paper.get-content", mustMarshal(t, ops.PaperGetContentIn{
		Paper: op.Selector{ID: pubPaper.ID},
		Node:  firstNode.ID,
	}))
	if err != nil {
		t.Fatalf("paper.get-content node: %v", err)
	}
	var gcOut ops.PaperGetContentOut
	if err := json.Unmarshal(res.JSON, &gcOut); err != nil {
		t.Fatalf("unmarshal PaperGetContentOut: %v", err)
	}
	if gcOut.Unchanged || !strings.Contains(gcOut.Text, "Transformer") {
		t.Fatalf("unexpected paper.get-content node output: %+v", gcOut)
	}

	// Re-reading with known:[hash] returns unchanged=true and omits text body.
	res, err = reg.Invoke(ctx, owner, "paper.get-content", mustMarshal(t, ops.PaperGetContentIn{
		Paper: op.Selector{ID: pubPaper.ID},
		Node:  firstNode.ID,
		Known: []string{gcOut.Hash},
	}))
	if err != nil {
		t.Fatalf("paper.get-content known dedupe: %v", err)
	}
	var gcDedupe ops.PaperGetContentOut
	if err := json.Unmarshal(res.JSON, &gcDedupe); err != nil {
		t.Fatalf("unmarshal deduped PaperGetContentOut: %v", err)
	}
	if !gcDedupe.Unchanged || gcDedupe.Text != "" {
		t.Fatalf("expected unchanged=true with empty text on known hash, got %+v", gcDedupe)
	}

	// Table reading in CSV format.
	res, err = reg.Invoke(ctx, owner, "paper.get-content", mustMarshal(t, ops.PaperGetContentIn{
		Paper:  op.Selector{ID: pubPaper.ID},
		Table:  firstTable.ID,
		Format: "csv",
	}))
	if err != nil {
		t.Fatalf("paper.get-content table csv: %v", err)
	}
	var gcTable ops.PaperGetContentOut
	if err := json.Unmarshal(res.JSON, &gcTable); err != nil {
		t.Fatalf("unmarshal table CSV PaperGetContentOut: %v", err)
	}
	if !strings.Contains(gcTable.Text, "SparseGrad,0.94") {
		t.Fatalf("expected CSV table output, got %+v", gcTable)
	}

	// Private paper returns CodeNotFound for remote caller on outline/get-content.
	if _, err := reg.Invoke(ctx, remoteWithContent, "paper.get-content", mustMarshal(t, ops.PaperGetContentIn{
		Paper: op.Selector{ID: privPaper.ID},
		Pages: "1-2",
	})); !errors.Is(err, errs.New(errs.CodeNotFound, "")) {
		t.Fatalf("expected CodeNotFound for remote private paper.get-content, got %v", err)
	}

	// 6. paper.grep: RE2 regex across papers, respecting private visibility.
	if _, err := reg.Invoke(ctx, remoteWithContent, "paper.grep", mustMarshal(t, ops.PaperGrepIn{
		Papers:  []op.Selector{{ID: privPaper.ID}},
		Pattern: `sparse\s+gradient`,
	})); !errors.Is(err, errs.New(errs.CodeNotFound, "")) {
		t.Fatalf("expected CodeNotFound for remote private paper.grep, got %v", err)
	}
	res, err = reg.Invoke(ctx, remoteWithContent, "paper.grep", mustMarshal(t, ops.PaperGrepIn{
		Papers:  []op.Selector{{ID: pubPaper.ID}},
		Pattern: `sparse\s+gradient`,
	}))
	if err != nil {
		t.Fatalf("paper.grep: %v", err)
	}
	var grepOut ops.PaperGrepOut
	if err := json.Unmarshal(res.JSON, &grepOut); err != nil {
		t.Fatalf("unmarshal PaperGrepOut: %v", err)
	}
	if grepOut.ScannedPapers != 1 || len(grepOut.Matches) == 0 || grepOut.Matches[0].PaperID != pubPaper.ID {
		t.Fatalf("expected remote grep to scan public paper and match sparse gradient, got %+v", grepOut)
	}

	// 7. paper.related & search.suggest
	res, err = reg.Invoke(ctx, remoteReadOnly, "paper.related", mustMarshal(t, ops.PaperRelatedIn{
		Paper: op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("paper.related: %v", err)
	}
	var relOut ops.PaperRelatedOut
	if err := json.Unmarshal(res.JSON, &relOut); err != nil {
		t.Fatalf("unmarshal PaperRelatedOut: %v", err)
	}

	if _, err := reg.Invoke(ctx, remoteReadOnly, "paper.related", mustMarshal(t, ops.PaperRelatedIn{
		Paper: op.Selector{ID: privPaper.ID},
	})); err == nil {
		t.Fatal("expected not_found for remote private paper.related")
	}

	res, err = reg.Invoke(ctx, remoteReadOnly, "search.suggest", mustMarshal(t, ops.SearchSuggestIn{
		Prefix: strings.Split(privPaper.Title, " ")[0],
		Limit:  20,
	}))
	if err != nil {
		t.Fatalf("search.suggest: %v", err)
	}
	var sugOut ops.SearchSuggestOut
	if err := json.Unmarshal(res.JSON, &sugOut); err != nil {
		t.Fatalf("unmarshal SearchSuggestOut: %v", err)
	}
	for _, s := range sugOut.Items {
		if s.Kind == "paper" && s.Label == privPaper.Title {
			t.Fatalf("remote search.suggest leaked private paper title %q", privPaper.Title)
		}
	}
}

func TestPaperGetContentPaginationAndMultiSearch(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	ctx := context.Background()

	pubPaper := seeded.Papers[0].Paper
	att := seeded.Papers[0].Attachments[0]

	// Replace pubPaper's paper_doc with 8 sections so pagination spans multiple pages.
	const totalSections = 8
	blocks := make([]docjson.Block, 0, totalSections*2)
	pages := make([]docjson.Page, 0, totalSections)
	for i := 0; i < totalSections; i++ {
		secTitle := fmt.Sprintf("%d Section %02d", i+1, i)
		pages = append(pages, docjson.Page{Index: i, Width: 612, Height: 792, Label: fmt.Sprintf("%d", i+1)})
		blocks = append(blocks,
			docjson.Block{ID: fmt.Sprintf("h%d", i), Type: docjson.BlockHeading, SectionPath: []string{secTitle}, Text: secTitle, Spans: []docjson.Span{{Page: i}}},
			docjson.Block{ID: fmt.Sprintf("p%d", i), Type: docjson.BlockParagraph, SectionPath: []string{secTitle}, Text: fmt.Sprintf("Quantum lattice token pagination passage number %02d with extra words to fill tokens.", i), Spans: []docjson.Span{{Page: i}}},
		)
	}
	if err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		doc := &docjson.Document{
			Parser:           "test",
			ParserVersion:    "2.0.0",
			AttachmentSHA256: att.SHA256,
			Pages:            pages,
			Blocks:           blocks,
		}
		prep, err := paperdoc.PrepareFromDoc(pubPaper.ID, att.ID, att.SHA256, doc, 2000)
		if err != nil {
			return err
		}
		_, _, err = paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatalf("seed multi-section paper_doc: %v", err)
	}

	reg := newSearchTestRegistry(t, seeded)
	owner := localOwnerCaller()

	// Paginate all pages with a small MaxTokens cap.
	var combined strings.Builder
	cursor := ""
	pageCount := 0
	for page := 1; page <= 20; page++ {
		res, err := reg.Invoke(ctx, owner, "paper.get-content", mustMarshal(t, ops.PaperGetContentIn{
			Paper:     op.Selector{ID: pubPaper.ID},
			Pages:     "1-8",
			MaxTokens: 30,
			Page:      op.Page{Cursor: cursor},
		}))
		if err != nil {
			t.Fatalf("paper.get-content page %d: %v", page, err)
		}
		var out ops.PaperGetContentOut
		if err := json.Unmarshal(res.JSON, &out); err != nil {
			t.Fatalf("unmarshal page %d: %v", page, err)
		}
		if strings.TrimSpace(out.Text) == "" {
			t.Fatalf("page %d returned empty text: %+v", page, out)
		}
		pageCount++
		combined.WriteString(out.Text)
		combined.WriteByte('\n')
		if out.NextCursor == "" {
			break
		}
		cursor = out.NextCursor
	}
	if pageCount < 2 {
		t.Fatalf("expected multiple cursor pages with MaxTokens=30, got %d", pageCount)
	}
	allText := combined.String()
	for i := 0; i < totalSections; i++ {
		needle := fmt.Sprintf("passage number %02d", i)
		if !strings.Contains(allText, needle) {
			t.Fatalf("paginated output missing %q", needle)
		}
	}

	// Multi-query searches[<=4] in paper.search.
	msRes, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Searches: []ops.SearchSubQueryIn{
			{Type: "lex", Query: "Quantum lattice"},
			{Type: "lex", Query: "sparse gradient"},
		},
		DisableSemantic: true,
	}))
	if err != nil {
		t.Fatalf("paper.search multi-query: %v", err)
	}
	var msOut ops.PaperSearchOut
	if err := json.Unmarshal(msRes.JSON, &msOut); err != nil {
		t.Fatal(err)
	}
	if len(msOut.Data) != 2 {
		t.Fatalf("expected 2 papers from multi-query searches, got %+v", msOut.Data)
	}
	// Query XOR Searches validation.
	if _, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query:    "Quantum",
		Searches: []ops.SearchSubQueryIn{{Type: "lex", Query: "lattice"}},
	})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("expected CodeInvalidArgument when both query and searches are set, got %v", err)
	}
}

func TestSearchCursorInvalidatedOnVisibilityPolicyAndRebuild(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	ctx := context.Background()
	reg := newSearchTestRegistry(t, seeded)

	baseCaller := localOwnerCaller()
	baseCaller.LibraryID = "lib-alpha"
	baseCaller.PolicyRevision = 1

	// Obtain page 1 cursor for paper.search.
	psRes, err := reg.Invoke(ctx, baseCaller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query:           "Transformer",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("paper.search page 1: %v", err)
	}
	var psOut ops.PaperSearchOut
	if err := json.Unmarshal(psRes.JSON, &psOut); err != nil || psOut.NextCursor == "" {
		t.Fatalf("expected paper.search nextCursor, got %+v err=%v", psOut, err)
	}

	assertStale := func(t *testing.T, opName string, err error) {
		t.Helper()
		if !errors.Is(err, errs.New(errs.CodeStaleCursor, "")) {
			t.Fatalf("%s: expected CodeStaleCursor, got %v", opName, err)
		}
	}

	// 1. Cross-library cursor replay -> staleCursor.
	otherLib := baseCaller
	otherLib.LibraryID = "lib-beta"
	_, err = reg.Invoke(ctx, otherLib, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut.NextCursor},
	}))
	assertStale(t, "paper.search cross-library", err)

	// 2. AllowPrivate toggled -> staleCursor.
	noPriv := baseCaller
	noPriv.AllowPrivate = false
	_, err = reg.Invoke(ctx, noPriv, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut.NextCursor},
	}))
	assertStale(t, "paper.search AllowPrivate", err)

	// 3. PolicyRevision bumped -> staleCursor.
	bumpedPol := baseCaller
	bumpedPol.PolicyRevision = 2
	_, err = reg.Invoke(ctx, bumpedPol, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut.NextCursor},
	}))
	assertStale(t, "paper.search PolicyRevision", err)

	// 3b. Host.Paths toggled -> staleCursor.
	noPaths := baseCaller
	noPaths.Host.Paths = false
	_, err = reg.Invoke(ctx, noPaths, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut.NextCursor},
	}))
	assertStale(t, "paper.search Host.Paths", err)

	// 3c. ScopeContent removed on paper.search -> staleCursor.
	noContent := baseCaller
	noContent.Scopes = op.NewScopes(op.ScopeRead)
	_, err = reg.Invoke(ctx, noContent, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut.NextCursor},
	}))
	assertStale(t, "paper.search ScopeContent", err)

	// 4. FTS / index / embedding generation bumps in meta -> staleCursor.
	if _, err := seeded.DB.Writer().ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES ('paper_fts_gen', '2') ON CONFLICT(key) DO UPDATE SET value = '2'`,
	); err != nil {
		t.Fatalf("bump paper_fts_gen: %v", err)
	}
	_, err = reg.Invoke(ctx, baseCaller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut.NextCursor},
	}))
	assertStale(t, "paper.search paper_fts_gen", err)

	// Fresh cursor invalidated on paper_body_fts_gen bump.
	psResBody, err := reg.Invoke(ctx, baseCaller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("paper.search fresh body page 1: %v", err)
	}
	var psOutBody ops.PaperSearchOut
	if err := json.Unmarshal(psResBody.JSON, &psOutBody); err != nil || psOutBody.NextCursor == "" {
		t.Fatalf("expected fresh nextCursor, got %+v err=%v", psOutBody, err)
	}
	if _, err := seeded.DB.Writer().ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES ('paper_body_fts_gen', '2') ON CONFLICT(key) DO UPDATE SET value = '2'`,
	); err != nil {
		t.Fatalf("bump paper_body_fts_gen: %v", err)
	}
	_, err = reg.Invoke(ctx, baseCaller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOutBody.NextCursor},
	}))
	assertStale(t, "paper.search paper_body_fts_gen", err)

	// Fresh cursor invalidated on embeddings_gen bump.
	psRes2, err := reg.Invoke(ctx, baseCaller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("paper.search fresh page 1: %v", err)
	}
	var psOut2 ops.PaperSearchOut
	if err := json.Unmarshal(psRes2.JSON, &psOut2); err != nil || psOut2.NextCursor == "" {
		t.Fatalf("expected paper.search fresh nextCursor, got %+v err=%v", psOut2, err)
	}
	if _, err := seeded.DB.Writer().ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES ('embeddings_gen', '2') ON CONFLICT(key) DO UPDATE SET value = '2'`,
	); err != nil {
		t.Fatalf("bump embeddings_gen: %v", err)
	}
	_, err = reg.Invoke(ctx, baseCaller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut2.NextCursor},
	}))
	assertStale(t, "paper.search embeddings_gen", err)

	// 5. Empty scope with tiny budget still enforces CodeBudgetTooSmall.
	if _, err := reg.Invoke(ctx, baseCaller, "paper.search", []byte(`{"query":"Transformer","scope":{"ids":[]},"budget":{"maxBytes":1}}`)); !errors.Is(err, errs.New(errs.CodeBudgetTooSmall, "")) {
		t.Fatalf("paper.search empty scope budget=1: expected CodeBudgetTooSmall, got %v", err)
	}
}

func TestSearchOpsExposeSnippetKindsAndNoteHighlights(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	ctx := t.Context()
	pubID := seeded.Papers[0].Paper.ID

	if _, err := seeded.Library.CreateNote(ctx, pubID, "Personal reading note about residual scaling."); err != nil {
		t.Fatalf("CreateNote: %v", err)
	}

	reg := newSearchTestRegistry(t, seeded)
	owner := localOwnerCaller()

	psRes, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "residual scaling", DisableSemantic: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	var psOut ops.PaperSearchOut
	if err := json.Unmarshal(psRes.JSON, &psOut); err != nil {
		t.Fatal(err)
	}
	if len(psOut.Data) != 1 || len(psOut.Data[0].Snippets) == 0 {
		t.Fatalf("expected paper.search hit with note snippet, got %+v", psOut.Data)
	}
	foundNote := false
	for _, sn := range psOut.Data[0].Snippets {
		if sn.Kind == "note" && len(sn.Highlights) > 0 {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("expected snippet kind='note' with highlights, got %+v", psOut.Data[0].Snippets)
	}
}

type staleSearchBackend struct {
	flip func()
	pub  model.Paper
	priv model.Paper
}

func (b *staleSearchBackend) SearchPapers(context.Context, search.PaperSearchRequest) (*search.PaperSearchResult, error) {
	if b.flip != nil {
		b.flip()
	}
	return &search.PaperSearchResult{
		Hits: []search.PaperHit{
			{PaperID: b.pub.ID, Title: b.pub.Title, Score: 0.9},
			{PaperID: b.priv.ID, Title: b.priv.Title, Score: 0.8},
		},
		Total: 2,
	}, nil
}

func (b *staleSearchBackend) FindRelated(context.Context, search.RelatedRequest) (*search.RelatedResult, error) {
	return &search.RelatedResult{}, nil
}

func (b *staleSearchBackend) Outline(context.Context, search.OutlineRequest) (*search.OutlineResult, error) {
	return &search.OutlineResult{}, nil
}

func (b *staleSearchBackend) GetContent(context.Context, search.ContentRequest) (*search.ContentResult, error) {
	return &search.ContentResult{}, nil
}

func (b *staleSearchBackend) Grep(context.Context, search.GrepRequest) (*search.GrepResult, error) {
	return &search.GrepResult{}, nil
}

func TestSearchOpsEnforcesVisibilityOnBackendTOCTOU(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := t.Context()
	pub := seeded.Papers[0].Paper
	priv := seeded.Papers[1].Paper

	reg := op.NewRegistry()
	if err := ops.RegisterSearch(reg, ops.SearchDeps{
		Searcher: &staleSearchBackend{
			pub:  pub,
			priv: priv,
			flip: func() {
				_ = seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1 WHERE id = ?`, pub.ID)
					return err
				})
			},
		},
		DB:         seeded.DB,
		LibraryDir: seeded.LibraryDir,
	}); err != nil {
		t.Fatalf("RegisterSearch: %v", err)
	}

	remoteWithContent := remoteReadCaller()
	remoteWithContent.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)

	res, err := reg.Invoke(ctx, remoteWithContent, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer",
	}))
	if err != nil {
		t.Fatalf("paper.search: %v", err)
	}
	var srOut ops.PaperSearchOut
	if err := json.Unmarshal(res.JSON, &srOut); err != nil {
		t.Fatal(err)
	}
	if len(srOut.Data) != 0 {
		t.Fatalf("paper.search leaked private/transitioned papers: %+v", srOut.Data)
	}
}

type snippetAlignmentBackend struct {
	staleSearchBackend
	privAttID string
	pubAttID  string
}

func (b *snippetAlignmentBackend) SearchPapers(_ context.Context, req search.PaperSearchRequest) (*search.PaperSearchResult, error) {
	if req.Mode == search.SearchModeForest {
		return &search.PaperSearchResult{
			Forest: []search.ForestPaper{
				{PaperID: b.priv.ID, Title: b.priv.Title, AttachmentID: b.privAttID, Score: 0.9},
				{PaperID: b.pub.ID, Title: b.pub.Title, AttachmentID: b.pubAttID, Score: 0.8},
			},
			Total: 2,
		}, nil
	}
	return &search.PaperSearchResult{
		Hits: []search.PaperHit{
			{
				PaperID: b.priv.ID,
				Title:   b.priv.Title,
				Score:   0.9,
				Snippets: []search.Snippet{
					{Text: "PRIVATE SECRET BODY", Locator: &model.Locator{AttachmentID: b.privAttID, PageIndex: 0}},
				},
			},
			{
				PaperID: b.pub.ID,
				Title:   b.pub.Title,
				Score:   0.8,
				Snippets: []search.Snippet{
					{Text: "PUBLIC BODY TEXT", Locator: &model.Locator{AttachmentID: b.pubAttID, PageIndex: 1}},
				},
			},
		},
		SnippetDetails: [][]search.SnippetDetail{
			{
				{AttachmentID: b.privAttID, SectionID: "s-priv", Section: "Secret Private Section", Kind: "text"},
			},
			{
				{AttachmentID: b.pubAttID, SectionID: "s-pub", Section: "Public Methods Section", Kind: "text"},
			},
		},
		Total: 2,
	}, nil
}

func TestSearchOpsPrivacyRecheckPreservesSnippetDetailAlignment(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := t.Context()
	pub := seeded.Papers[0].Paper
	priv := seeded.Papers[1].Paper
	pubAttID := seeded.Papers[0].Attachments[0].ID
	privAttID := seeded.Papers[1].Attachments[0].ID

	reg := op.NewRegistry()
	if err := ops.RegisterSearch(reg, ops.SearchDeps{
		Searcher: &snippetAlignmentBackend{
			staleSearchBackend: staleSearchBackend{pub: pub, priv: priv},
			privAttID:          privAttID,
			pubAttID:           pubAttID,
		},
		DB:         seeded.DB,
		LibraryDir: seeded.LibraryDir,
	}); err != nil {
		t.Fatalf("RegisterSearch: %v", err)
	}

	remoteWithContent := remoteReadCaller()
	remoteWithContent.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)

	// 1. mode=papers: hit 0 (private) is dropped by post-search re-check;
	// hit 1 (public) MUST keep its own SnippetDetail, NEVER hit 0's private section/attachment.
	res, err := reg.Invoke(ctx, remoteWithContent, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer",
	}))
	if err != nil {
		t.Fatalf("paper.search papers: %v", err)
	}
	var out ops.PaperSearchOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Data) != 1 || out.Data[0].PaperID != pub.ID {
		t.Fatalf("expected only public paper %s, got %+v", pub.ID, out.Data)
	}
	if len(out.Data[0].Snippets) != 1 {
		t.Fatalf("expected 1 snippet, got %+v", out.Data[0].Snippets)
	}
	sn := out.Data[0].Snippets[0]
	if sn.AttachmentID != pubAttID || sn.SectionID != "s-pub" || sn.Section != "Public Methods Section" {
		t.Fatalf("snippet detail misaligned/leaked private metadata: got att=%q secID=%q sec=%q, want att=%q secID=%q sec=%q",
			sn.AttachmentID, sn.SectionID, sn.Section, pubAttID, "s-pub", "Public Methods Section")
	}

	// 2. mode=forest: private paper must also be dropped by post-search visibility re-check.
	fRes, err := reg.Invoke(ctx, remoteWithContent, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer",
		Mode:  search.SearchModeForest,
	}))
	if err != nil {
		t.Fatalf("paper.search forest: %v", err)
	}
	var fOut ops.PaperSearchOut
	if err := json.Unmarshal(fRes.JSON, &fOut); err != nil {
		t.Fatal(err)
	}
	if len(fOut.Forest) != 1 || fOut.Forest[0].PaperID != pub.ID {
		t.Fatalf("forest mode leaked private paper: %+v", fOut.Forest)
	}
}

type bulkySnippetBackend struct {
	staleSearchBackend
	hits []search.PaperHit
}

func (b *bulkySnippetBackend) SearchPapers(_ context.Context, req search.PaperSearchRequest) (*search.PaperSearchResult, error) {
	end := min(req.Offset+req.Limit, len(b.hits))
	start := min(req.Offset, len(b.hits))
	return &search.PaperSearchResult{
		Hits:              b.hits[start:end],
		Total:             len(b.hits),
		SemanticAvailable: true,
	}, nil
}

// TestSearchOpsPaperBudgetSnippetDowngradeAndSemanticCursorInvalidation verifies:
//   - Minor 10: mode="papers" strips bulky snippets under a tight byte budget
//     instead of failing with BudgetTooSmall;
//   - P2-18: toggling settings['indexing.semantic_enabled'] invalidates cursors.
func TestSearchOpsPaperBudgetSnippetDowngradeAndSemanticCursorInvalidation(t *testing.T) {
	ctx := t.Context()
	seeded := testkit.VisibilityFixture(t)
	p1 := seeded.Papers[0].Paper
	p2 := seeded.Papers[1].Paper

	bulkySnippet := strings.Repeat("tablecellvalue ", 200)
	stub := &bulkySnippetBackend{
		hits: []search.PaperHit{
			{
				PaperID:  p1.ID,
				Title:    p1.Title,
				Score:    0.9,
				Snippets: []search.Snippet{{Text: bulkySnippet}},
			},
			{
				PaperID:  p2.ID,
				Title:    p2.Title,
				Score:    0.8,
				Snippets: []search.Snippet{{Text: bulkySnippet}},
			},
		},
	}

	reg := op.NewRegistry()
	if err := ops.RegisterSearch(reg, ops.SearchDeps{Searcher: stub, DB: seeded.DB, LibraryDir: seeded.LibraryDir}); err != nil {
		t.Fatalf("RegisterSearch: %v", err)
	}
	caller := localOwnerCaller()

	// 1. Minor 10: budget fits metadata-only hit (~400 bytes) but NOT bulky 3KB snippet ->
	// must downgrade by stripping snippets and emit truncatedByBudget instead of erroring.
	res, err := reg.Invoke(ctx, caller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query:  "LongTable",
		Page:   op.Page{Limit: 2},
		Budget: op.Budget{MaxBytes: 600},
	}))
	if err != nil {
		t.Fatalf("Minor 10 expected snippet downgrade under tight budget, got error: %v", err)
	}
	var out ops.PaperSearchOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Data) == 0 {
		t.Fatalf("expected at least 1 hit after snippet downgrade, got %+v", out)
	}
	if len(out.Data[0].Snippets) != 0 {
		t.Fatalf("expected snippets stripped on budget downgrade, got %+v", out.Data[0].Snippets)
	}
	hasTrunc := false
	for _, w := range out.Warnings {
		if w.Code == errs.CodeTruncatedByBudget {
			hasTrunc = true
		}
	}
	if !hasTrunc {
		t.Fatalf("expected truncatedByBudget warning on snippet downgrade, got %+v", out.Warnings)
	}

	// 2. P2-18: cursor obtained with semantic enabled must become invalid once
	// settings['indexing.semantic_enabled'] is toggled to false.
	resPage1, err := reg.Invoke(ctx, caller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "LongTable",
		Page:  op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	var out1 ops.PaperSearchOut
	if err := json.Unmarshal(resPage1.JSON, &out1); err != nil {
		t.Fatal(err)
	}
	if out1.NextCursor == "" {
		t.Fatalf("expected non-empty NextCursor from page 1")
	}
	if _, err := seeded.DB.Writer().ExecContext(ctx, `
		INSERT INTO settings(key, value) VALUES ('indexing.semantic_enabled', 'false')
		ON CONFLICT(key) DO UPDATE SET value = 'false'
	`); err != nil {
		t.Fatalf("toggle semantic_enabled: %v", err)
	}
	_, err = reg.Invoke(ctx, caller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "LongTable",
		Page:  op.Page{Limit: 1, Cursor: out1.NextCursor},
	}))
	if err == nil {
		t.Fatalf("P2-18: expected cursor invalidation after toggling indexing.semantic_enabled")
	}
}

func TestPaperSearch_ScopeAllFilterAndInvalidQueryCode(t *testing.T) {
	ctx := t.Context()
	seeded := testkit.VisibilityFixture(t)
	searcher, err := search.New(seeded.DB.Reader(), search.Options{LibraryDir: seeded.LibraryDir})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}
	reg := op.NewRegistry()
	if err := ops.RegisterSearch(reg, ops.SearchDeps{Searcher: searcher, DB: seeded.DB, LibraryDir: seeded.LibraryDir}); err != nil {
		t.Fatalf("RegisterSearch: %v", err)
	}
	caller := localOwnerCaller()
	firstWord := strings.Fields(seeded.Papers[0].Paper.Title)[0]

	// 1. Scope{All: true} must work without ID expansion.
	resAll, err := reg.Invoke(ctx, caller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query:           firstWord,
		Scope:           op.Scope{All: true},
		DisableSemantic: true,
	}))
	if err != nil {
		t.Fatalf("paper.search with Scope.All: %v", err)
	}
	var outAll ops.PaperSearchOut
	if err := json.Unmarshal(resAll.JSON, &outAll); err != nil {
		t.Fatal(err)
	}
	if len(outAll.Data) == 0 {
		t.Fatalf("expected hits with Scope.All for %q, got 0", firstWord)
	}

	// 2. Scope{Filter: ...} passes pure metadata filter directly without double scan, and limit > 50 is accepted.
	resFlt, err := reg.Invoke(ctx, caller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query:           firstWord,
		Scope:           op.Scope{Filter: "is:ok"},
		DisableSemantic: true,
		Page:            op.Page{Limit: 60},
	}))
	if err != nil {
		t.Fatalf("paper.search with Scope.Filter and limit 60: %v", err)
	}
	var outFlt ops.PaperSearchOut
	if err := json.Unmarshal(resFlt.JSON, &outFlt); err != nil {
		t.Fatal(err)
	}
	if len(outFlt.Data) == 0 {
		t.Fatalf("expected hits with Scope.Filter for %q, got 0", firstWord)
	}

	// 3. Malformed query syntax must return errs.CodeInvalidArgument (not CodeInternal).
	for _, bad := range []string{`:::`, `((()))`, `"unclosed`} {
		_, err := reg.Invoke(ctx, caller, "paper.search", mustMarshal(t, ops.PaperSearchIn{
			Query:           bad,
			DisableSemantic: true,
		}))
		coded, ok := errs.As(err)
		if !ok || coded.Code != errs.CodeInvalidArgument {
			t.Fatalf("paper.search(%q): got err=%v, want CodeInvalidArgument", bad, err)
		}
	}

	// 4. search.suggest quotes collection and tag names containing spaces so suggestions round-trip cleanly (Astra P2).
	if _, err := seeded.DB.Writer().ExecContext(ctx, `INSERT INTO collections(id, name, position) VALUES ('col-cvpr-2012', 'CVPR 2012', 99)`); err != nil {
		t.Fatal(err)
	}
	if _, err := seeded.DB.Writer().ExecContext(ctx, `INSERT INTO tags(id, name) VALUES ('tag-ml-space', 'CVPR Vision')`); err != nil {
		t.Fatal(err)
	}
	sugRes, err := reg.Invoke(ctx, caller, "search.suggest", mustMarshal(t, ops.SearchSuggestIn{Prefix: "CVPR", Limit: 10}))
	if err != nil {
		t.Fatalf("search.suggest: %v", err)
	}
	var sugOut ops.SearchSuggestOut
	if err := json.Unmarshal(sugRes.JSON, &sugOut); err != nil {
		t.Fatal(err)
	}
	sawCol, sawTag := false, false
	for _, item := range sugOut.Items {
		if item.Kind == "collection" && item.Label == "CVPR 2012" {
			if item.Query != `collection:"CVPR 2012"` {
				t.Fatalf("collection suggestion query = %q, want %q", item.Query, `collection:"CVPR 2012"`)
			}
			sawCol = true
		}
		if item.Kind == "tag" && item.Label == "CVPR Vision" {
			if item.Query != `tag:"CVPR Vision"` {
				t.Fatalf("tag suggestion query = %q, want %q", item.Query, `tag:"CVPR Vision"`)
			}
			sawTag = true
		}
	}
	if !sawCol || !sawTag {
		t.Fatalf("expected quoted collection and tag suggestions, got %+v", sugOut.Items)
	}
}
