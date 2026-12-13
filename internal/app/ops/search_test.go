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
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
)

func seedSearchFulltext(t *testing.T, seeded *testkit.SeededLibrary) {
	t.Helper()
	ctx := context.Background()
	err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for idx, sp := range seeded.Papers {
			att := sp.Attachments[0]
			docID := "doc-" + sp.Paper.ID
			_, err := tx.ExecContext(ctx, `
				INSERT INTO parsed_docs (id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
				VALUES (?, ?, ?, 'test', '1', ?, 'ok', 1, '/tmp', 1000)
			`, docID, att.ID, att.SHA256, "cfg-"+sp.Paper.ID)
			if err != nil {
				return err
			}
			chunks := []struct {
				section string
				page    int
				ordinal int
				text    string
			}{
				{"Introduction", 0, 0, "Transformer attention enables long range dependency modeling in " + sp.Paper.Title},
				{"Methods", 1, 1, "Methodology uses sparse gradient checkpoints for memory efficiency."},
				{"Evaluation", 2, 2, "Benchmark evaluation confirms strong recall across datasets."},
			}
			for _, ch := range chunks {
				cid := int64(idx*10 + ch.ordinal + 1)
				_, err := tx.ExecContext(ctx, `
					INSERT INTO chunks (id, doc_id, paper_id, attachment_id, kind, section_path, page_start, page_end, ordinal, text, token_count, rects)
					VALUES (?, ?, ?, ?, 'text', ?, ?, ?, ?, ?, ?, ?)
				`, cid, docID, sp.Paper.ID, att.ID, ch.section, ch.page, ch.page, ch.ordinal, ch.text, 12, `[{"page":0,"rect":[0.1,0.1,0.5,0.2]}]`)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO chunk_fts(rowid, text) VALUES (?, ?)`, cid, ch.text)
				if err != nil {
					return err
				}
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

func TestSearchAndFulltextOps(t *testing.T) {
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

	// 1. paper.search by owner: returns public + private hits with snippets, paths, and openUrl.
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

	// 3. passage.search requires armari:content.
	if _, err := reg.Invoke(ctx, remoteReadOnly, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer",
	})); !errors.Is(err, errs.New(errs.CodeInsufficientScope, "")) {
		t.Fatalf("expected CodeInsufficientScope, got %v", err)
	}

	// passage.search with armari:content remotely omits OpenURL and file.path and excludes private.
	res, err = reg.Invoke(ctx, remoteWithContent, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer",
	}))
	if err != nil {
		t.Fatalf("passage.search remoteWithContent: %v", err)
	}
	var psOut ops.PassageSearchOut
	if err := json.Unmarshal(res.JSON, &psOut); err != nil {
		t.Fatalf("unmarshal PassageSearchOut: %v", err)
	}
	if len(psOut.Data) != 1 || psOut.Data[0].PaperID != pubPaper.ID {
		t.Fatalf("expected 1 public passage, got %+v", psOut.Data)
	}
	if psOut.Data[0].OpenURL != "" || (psOut.Data[0].File != nil && psOut.Data[0].File.Path != "") {
		t.Fatalf("expected OpenURL and Path redacted for remote caller, got %+v", psOut.Data[0])
	}

	// passage.search locally includes OpenURL and Path.
	res, err = reg.Invoke(ctx, owner, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "sparse gradient",
	}))
	if err != nil {
		t.Fatalf("passage.search owner: %v", err)
	}
	var psOutOwner ops.PassageSearchOut
	if err := json.Unmarshal(res.JSON, &psOutOwner); err != nil {
		t.Fatalf("unmarshal owner PassageSearchOut: %v", err)
	}
	if len(psOutOwner.Data) != 2 || !strings.HasPrefix(psOutOwner.Data[0].OpenURL, "armari://open?") || psOutOwner.Data[0].File.Path == "" {
		t.Fatalf("unexpected local passage items: %+v", psOutOwner.Data)
	}

	// 4. fulltext.get TOC-only vs paginated blocks.
	res, err = reg.Invoke(ctx, owner, "fulltext.get", mustMarshal(t, ops.FulltextGetIn{
		Paper: op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("fulltext.get TOC: %v", err)
	}
	var ftOut ops.FulltextGetOut
	if err := json.Unmarshal(res.JSON, &ftOut); err != nil {
		t.Fatalf("unmarshal FulltextGetOut TOC: %v", err)
	}
	if len(ftOut.Sections) != 3 || len(ftOut.Blocks) != 0 {
		t.Fatalf("expected 3 TOC sections and 0 blocks, got sections=%d blocks=%d", len(ftOut.Sections), len(ftOut.Blocks))
	}

	// Read all pages with limit=2 cursor pagination.
	res, err = reg.Invoke(ctx, owner, "fulltext.get", mustMarshal(t, ops.FulltextGetIn{
		Paper: op.Selector{ID: pubPaper.ID},
		Pages: "1-3",
		Page:  op.Page{Limit: 2},
	}))
	if err != nil {
		t.Fatalf("fulltext.get page 1: %v", err)
	}
	var ftOut1 ops.FulltextGetOut
	if err := json.Unmarshal(res.JSON, &ftOut1); err != nil {
		t.Fatalf("unmarshal FulltextGetOut page 1: %v", err)
	}
	if len(ftOut1.Blocks) != 2 || !ftOut1.HasMore || ftOut1.NextCursor == "" || ftOut1.TotalBlocks != 3 {
		t.Fatalf("unexpected paginated fulltext page 1: %+v", ftOut1)
	}

	res, err = reg.Invoke(ctx, owner, "fulltext.get", mustMarshal(t, ops.FulltextGetIn{
		Paper: op.Selector{ID: pubPaper.ID},
		Pages: "1-3",
		Page:  op.Page{Limit: 2, Cursor: ftOut1.NextCursor},
	}))
	if err != nil {
		t.Fatalf("fulltext.get page 2: %v", err)
	}
	var ftOut2 ops.FulltextGetOut
	if err := json.Unmarshal(res.JSON, &ftOut2); err != nil {
		t.Fatalf("unmarshal FulltextGetOut page 2: %v", err)
	}
	if len(ftOut2.Blocks) != 1 || ftOut2.HasMore || ftOut2.NextCursor != "" {
		t.Fatalf("unexpected paginated fulltext page 2: %+v", ftOut2)
	}

	// Private paper returns CodeNotFound for remote caller.
	if _, err := reg.Invoke(ctx, remoteWithContent, "fulltext.get", mustMarshal(t, ops.FulltextGetIn{
		Paper: op.Selector{ID: privPaper.ID},
	})); !errors.Is(err, errs.New(errs.CodeNotFound, "")) {
		t.Fatalf("expected CodeNotFound, got %v", err)
	}

	// 5. paper.related & search.suggest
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

func TestPassageSearchMaxTokensPaginationReadsAllItems(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	ctx := context.Background()

	pubPaper := seeded.Papers[0].Paper
	att := seeded.Papers[0].Attachments[0]
	docID := "doc-" + pubPaper.ID

	const totalChunks = 12
	err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for i := 0; i < totalChunks; i++ {
			cid := int64(1000 + i)
			tok := 10
			if i == 5 {
				// One chunk larger than MaxTokens=25 must still make progress.
				tok = 40
			}
			text := fmt.Sprintf("Quantum lattice token pagination passage number %02d.", i)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO chunks (id, doc_id, paper_id, attachment_id, kind, section_path, page_start, page_end, ordinal, text, token_count, rects)
				VALUES (?, ?, ?, ?, 'text', 'Method', 0, 0, ?, ?, ?, '[]')
			`, cid, docID, pubPaper.ID, att.ID, 100+i, text, tok); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO chunk_fts(rowid, text) VALUES (?, ?)`, cid, text); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed pagination chunks: %v", err)
	}

	reg := newSearchTestRegistry(t, seeded)
	mcpCaller := op.Caller{
		Transport:    op.TransportMCPStdio,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "local-mcp",
		ClientID:     "mcp-stdio",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true},
		AllowPrivate: false,
	}

	collectAll := func(t *testing.T, maxBytes int) []ops.PassageHitView {
		t.Helper()
		var collected []ops.PassageHitView
		seen := make(map[int64]bool)
		cursor := ""
		pages := 0
		for {
			pages++
			if pages > 20 {
				t.Fatalf("pagination exceeded 20 pages (possible infinite loop); collected %d items", len(collected))
			}
			res, err := reg.Invoke(ctx, mcpCaller, "passage.search", mustMarshal(t, ops.PassageSearchIn{
				Query:           "Quantum lattice",
				MaxTokens:       25,
				DisableSemantic: true,
				Page:            op.Page{Limit: 10, Cursor: cursor},
				Budget:          op.Budget{MaxBytes: maxBytes},
			}))
			if err != nil {
				t.Fatalf("passage.search page %d: %v", pages, err)
			}
			if maxBytes > 0 && len(res.JSON) > maxBytes {
				t.Fatalf("page %d JSON len %d exceeded maxBytes %d", pages, len(res.JSON), maxBytes)
			}
			var out ops.PassageSearchOut
			if err := json.Unmarshal(res.JSON, &out); err != nil {
				t.Fatalf("unmarshal page %d: %v", pages, err)
			}
			if len(out.Data) == 0 {
				t.Fatalf("page %d returned 0 items (out=%+v)", pages, out)
			}
			for _, item := range out.Data {
				if seen[item.ChunkID] {
					t.Fatalf("duplicate chunk %d on page %d", item.ChunkID, pages)
				}
				seen[item.ChunkID] = true
				collected = append(collected, item)
			}
			if out.NextCursor == "" {
				if out.NextCursor != "" {
					t.Fatalf("last page %d has HasMore=true but empty NextCursor", pages)
				}
				break
			}
			if !(out.NextCursor != "") {
				t.Fatalf("page %d has NextCursor=%q but HasMore=false", pages, out.NextCursor)
			}
			cursor = out.NextCursor
		}
		return collected
	}

	t.Run("maxTokens_only", func(t *testing.T) {
		got := collectAll(t, 0)
		if len(got) != totalChunks {
			t.Fatalf("collected %d passages across pages, want %d", len(got), totalChunks)
		}
	})

	t.Run("maxTokens_and_maxBytes", func(t *testing.T) {
		// Measure a single item envelope size so MaxBytes allows 1 item per page.
		singleRes, err := reg.Invoke(ctx, mcpCaller, "passage.search", mustMarshal(t, ops.PassageSearchIn{
			Query:           "Quantum lattice",
			DisableSemantic: true,
			Page:            op.Page{Limit: 1},
		}))
		if err != nil {
			t.Fatalf("probe single item size: %v", err)
		}
		budget := len(singleRes.JSON) + 64
		got := collectAll(t, budget)
		if len(got) != totalChunks {
			t.Fatalf("collected %d passages across maxTokens+maxBytes pages, want %d", len(got), totalChunks)
		}
	})
}

func TestSearchCursorInvalidatedOnVisibilityPolicyAndRebuild(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	ctx := context.Background()
	reg := newSearchTestRegistry(t, seeded)

	baseCaller := localOwnerCaller()
	baseCaller.LibraryID = "lib-alpha"
	baseCaller.PolicyRevision = 1

	// Seed extra chunks on public paper so fulltext.get has >1 page too.
	pubPaper := seeded.Papers[0].Paper
	att := seeded.Papers[0].Attachments[0]
	docID := "doc-" + pubPaper.ID
	if err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for i := 0; i < 3; i++ {
			cid := int64(2000 + i)
			text := fmt.Sprintf("Extra cursor test passage %d with Transformer keyword.", i)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO chunks (id, doc_id, paper_id, attachment_id, kind, section_path, page_start, page_end, ordinal, text, token_count, rects)
				VALUES (?, ?, ?, ?, 'text', 'Methods', 1, 1, ?, ?, 10, '[]')
			`, cid, docID, pubPaper.ID, att.ID, 200+i, text); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO chunk_fts(rowid, text) VALUES (?, ?)`, cid, text); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed extra chunks: %v", err)
	}

	// Obtain page 1 cursors for paper.search, passage.search, and fulltext.get.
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

	pasRes, err := reg.Invoke(ctx, baseCaller, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query:           "Transformer",
		DisableSemantic: true,
		Page:            op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("passage.search page 1: %v", err)
	}
	var pasOut ops.PassageSearchOut
	if err := json.Unmarshal(pasRes.JSON, &pasOut); err != nil || pasOut.NextCursor == "" {
		t.Fatalf("expected passage.search nextCursor, got %+v err=%v", pasOut, err)
	}

	ftRes, err := reg.Invoke(ctx, baseCaller, "fulltext.get", mustMarshal(t, ops.FulltextGetIn{
		Paper: op.Selector{ID: pubPaper.ID},
		Pages: "1-3",
		Page:  op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("fulltext.get page 1: %v", err)
	}
	var ftOut ops.FulltextGetOut
	if err := json.Unmarshal(ftRes.JSON, &ftOut); err != nil || ftOut.NextCursor == "" {
		t.Fatalf("expected fulltext.get nextCursor, got %+v err=%v", ftOut, err)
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
	_, err = reg.Invoke(ctx, otherLib, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: pasOut.NextCursor},
	}))
	assertStale(t, "passage.search cross-library", err)
	_, err = reg.Invoke(ctx, otherLib, "fulltext.get", mustMarshal(t, ops.FulltextGetIn{
		Paper: op.Selector{ID: pubPaper.ID}, Pages: "1-3", Page: op.Page{Limit: 1, Cursor: ftOut.NextCursor},
	}))
	assertStale(t, "fulltext.get cross-library", err)

	// 2. AllowPrivate toggled -> staleCursor.
	noPriv := baseCaller
	noPriv.AllowPrivate = false
	_, err = reg.Invoke(ctx, noPriv, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut.NextCursor},
	}))
	assertStale(t, "paper.search AllowPrivate", err)
	_, err = reg.Invoke(ctx, noPriv, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: pasOut.NextCursor},
	}))
	assertStale(t, "passage.search AllowPrivate", err)
	_, err = reg.Invoke(ctx, noPriv, "fulltext.get", mustMarshal(t, ops.FulltextGetIn{
		Paper: op.Selector{ID: pubPaper.ID}, Pages: "1-3", Page: op.Page{Limit: 1, Cursor: ftOut.NextCursor},
	}))
	assertStale(t, "fulltext.get AllowPrivate", err)

	// 3. PolicyRevision bumped -> staleCursor.
	bumpedPol := baseCaller
	bumpedPol.PolicyRevision = 2
	_, err = reg.Invoke(ctx, bumpedPol, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut.NextCursor},
	}))
	assertStale(t, "paper.search PolicyRevision", err)
	_, err = reg.Invoke(ctx, bumpedPol, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: pasOut.NextCursor},
	}))
	assertStale(t, "passage.search PolicyRevision", err)
	_, err = reg.Invoke(ctx, bumpedPol, "fulltext.get", mustMarshal(t, ops.FulltextGetIn{
		Paper: op.Selector{ID: pubPaper.ID}, Pages: "1-3", Page: op.Page{Limit: 1, Cursor: ftOut.NextCursor},
	}))
	assertStale(t, "fulltext.get PolicyRevision", err)

	// 3b. Host.Paths toggled -> staleCursor.
	noPaths := baseCaller
	noPaths.Host.Paths = false
	_, err = reg.Invoke(ctx, noPaths, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: psOut.NextCursor},
	}))
	assertStale(t, "paper.search Host.Paths", err)
	_, err = reg.Invoke(ctx, noPaths, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: pasOut.NextCursor},
	}))
	assertStale(t, "passage.search Host.Paths", err)
	_, err = reg.Invoke(ctx, noPaths, "fulltext.get", mustMarshal(t, ops.FulltextGetIn{
		Paper: op.Selector{ID: pubPaper.ID}, Pages: "1-3", Page: op.Page{Limit: 1, Cursor: ftOut.NextCursor},
	}))
	assertStale(t, "fulltext.get Host.Paths", err)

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

	if _, err := seeded.DB.Writer().ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES ('chunk_fts_gen', '2') ON CONFLICT(key) DO UPDATE SET value = '2'`,
	); err != nil {
		t.Fatalf("bump chunk_fts_gen: %v", err)
	}
	_, err = reg.Invoke(ctx, baseCaller, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: pasOut.NextCursor},
	}))
	assertStale(t, "passage.search chunk_fts_gen", err)

	// Fresh cursors at gen=2 invalidated on embeddings_gen bump and active model switch.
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
	pasRes2, err := reg.Invoke(ctx, baseCaller, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("passage.search fresh page 1: %v", err)
	}
	var pasOut2 ops.PassageSearchOut
	if err := json.Unmarshal(pasRes2.JSON, &pasOut2); err != nil || pasOut2.NextCursor == "" {
		t.Fatalf("expected passage.search fresh nextCursor, got %+v err=%v", pasOut2, err)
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
	_, err = reg.Invoke(ctx, baseCaller, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer", DisableSemantic: true, Page: op.Page{Limit: 1, Cursor: pasOut2.NextCursor},
	}))
	assertStale(t, "passage.search embeddings_gen", err)

	// 5. Empty scope with tiny budget still enforces CodeBudgetTooSmall.
	if _, err := reg.Invoke(ctx, baseCaller, "paper.search", []byte(`{"query":"Transformer","scope":{"ids":[]},"budget":{"maxBytes":1}}`)); !errors.Is(err, errs.New(errs.CodeBudgetTooSmall, "")) {
		t.Fatalf("paper.search empty scope budget=1: expected CodeBudgetTooSmall, got %v", err)
	}
	if _, err := reg.Invoke(ctx, baseCaller, "passage.search", []byte(`{"query":"Transformer","scope":{"ids":[]},"budget":{"maxBytes":1}}`)); !errors.Is(err, errs.New(errs.CodeBudgetTooSmall, "")) {
		t.Fatalf("passage.search empty scope budget=1: expected CodeBudgetTooSmall, got %v", err)
	}
}

func TestSearchOpsExposeChunkKindAndPassageHighlights(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	ctx := t.Context()
	pubID := seeded.Papers[0].Paper.ID
	err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks (id, paper_id, attachment_id, kind, section_path, ordinal, text, token_count)
			VALUES (9001, ?, NULL, 'abstract', '', 0, 'Scaled dot-product attention in abstract.', 8),
			       (9002, ?, NULL, 'note', '', 0, 'Personal reading note about residual scaling.', 8)
		`, pubID, pubID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO chunk_fts(rowid, text) VALUES (9001, 'Scaled dot-product attention in abstract.')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO chunk_fts(rowid, text) VALUES (9002, 'Personal reading note about residual scaling.')`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	reg := newSearchTestRegistry(t, seeded)
	owner := localOwnerCaller()

	psRes, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "dot-product", DisableSemantic: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	var psOut ops.PaperSearchOut
	if err := json.Unmarshal(psRes.JSON, &psOut); err != nil {
		t.Fatal(err)
	}
	if len(psOut.Data) != 1 || len(psOut.Data[0].Snippets) == 0 || psOut.Data[0].Snippets[0].Kind != "abstract" {
		t.Fatalf("expected paper.search snippet kind='abstract', got %+v", psOut.Data)
	}

	pasRes, err := reg.Invoke(ctx, owner, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "residual scaling", DisableSemantic: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	var pasOut ops.PassageSearchOut
	if err := json.Unmarshal(pasRes.JSON, &pasOut); err != nil {
		t.Fatal(err)
	}
	if len(pasOut.Data) != 1 || pasOut.Data[0].Kind != "note" || len(pasOut.Data[0].Highlights) == 0 {
		t.Fatalf("expected passage.search hit kind='note' with highlights, got %+v", pasOut.Data)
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

func (b *staleSearchBackend) SearchPassages(context.Context, search.PassageSearchRequest) (*search.PassageSearchResult, error) {
	if b.flip != nil {
		b.flip()
	}
	return &search.PassageSearchResult{
		Hits: []model.PassageHit{
			{ChunkID: 1, PaperID: b.pub.ID, Kind: "text", Title: b.pub.Title, Text: "public passage", Score: 0.9},
			{ChunkID: 2, PaperID: b.priv.ID, Kind: "text", Title: b.priv.Title, Text: "private passage", Score: 0.8},
		},
		TotalCandidates: 2,
	}, nil
}

func (b *staleSearchBackend) FindRelated(context.Context, search.RelatedRequest) (*search.RelatedResult, error) {
	return &search.RelatedResult{}, nil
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

	pRes, err := reg.Invoke(ctx, remoteWithContent, "passage.search", mustMarshal(t, ops.PassageSearchIn{
		Query: "Transformer",
	}))
	if err != nil {
		t.Fatalf("passage.search: %v", err)
	}
	var psOut ops.PassageSearchOut
	if err := json.Unmarshal(pRes.JSON, &psOut); err != nil {
		t.Fatal(err)
	}
	if len(psOut.Data) != 0 {
		t.Fatalf("passage.search leaked private/transitioned passages: %+v", psOut.Data)
	}
}
