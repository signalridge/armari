package ops_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/secret"
)

func setupSearchCursorHarness(t *testing.T, ctx context.Context) (*wire.Container, *op.Registry, op.Caller, string, string, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i := range req.Input {
			// Return a uniform unit vector so semantic search scores all chunks equally,
			// ensuring semantic search would leak excluded chunks unless boolean FTS filtering runs.
			data[i] = item{Index: i, Embedding: []float32{1, 0, 0, 0}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "review-embed",
		"services.embedding.dim":      4,
	}, c.Config.Snapshot().Revision); err != nil {
		t.Fatalf("Config.Apply: %v", err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices: %v", err)
	}

	p1 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Attention and Transformer Survey", CitationKey: "attention2017"}
	p2 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Learning Transferable Visual Models", CitationKey: "visual2021"}
	p3 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Deep Residual Learning", CitationKey: "resnet2016"}
	for _, p := range []*model.Paper{&p1, &p2, &p3} {
		if err := c.Library.CreatePaper(ctx, p); err != nil {
			t.Fatalf("CreatePaper: %v", err)
		}
	}

	// Seed chunks + FTS + embeddings for all 3 papers.
	var modelID string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1 LIMIT 1`).Scan(&modelID); err != nil || modelID == "" {
		t.Fatalf("expected active embedding model id in DB, got %q err=%v", modelID, err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		seedChunk := func(id int64, paperID, text string) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO chunks(id, paper_id, kind, section_path, ordinal, text, token_count)
				VALUES (?, ?, 'text', '1 Intro', 1, ?, 8)
			`, id, paperID, text); err != nil {
				return err
			}
			if err := ftsindex.InsertChunk(ctx, tx, id, text); err != nil {
				return err
			}
			return vindex.UpsertEmbedding(ctx, tx, id, modelID, "h", []int8{127, 0, 0, 0})
		}
		if err := seedChunk(101, p1.ID, "Attention mechanisms in transformer survey benchmark."); err != nil {
			return err
		}
		if err := seedChunk(102, p2.ID, "Contrast and contrastive visual representation learning."); err != nil {
			return err
		}
		if err := seedChunk(103, p3.ID, "Residual skip connections for tabular modeling."); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed chunks: %v", err)
	}

	reg := op.NewRegistry()
	deps, err := c.BuildOpsDeps(ctx, wire.OpsDepsOptions{})
	if err != nil {
		t.Fatalf("BuildOpsDeps: %v", err)
	}
	if err := ops.RegisterAll(reg, deps); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		Principal:    "owner",
		ClientID:     "ops-review-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
	return c, reg, caller, p1.ID, p2.ID, p3.ID
}

func invokeOpsJSON[In any, Out any](t *testing.T, ctx context.Context, reg *op.Registry, caller op.Caller, name string, in In) (Out, error) {
	t.Helper()
	var out Out
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal %s: %v", name, err)
	}
	res, err := reg.Invoke(ctx, caller, name, raw)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", name, err)
	}
	return out, nil
}

func sortedPaperHitIDs(out ops.PaperSearchOut) []string {
	ids := make([]string, len(out.Data))
	for i, it := range out.Data {
		ids[i] = it.PaperID
	}
	sort.Strings(ids)
	return ids
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Permanent regression: parenthesized boolean grouping, negated FTS expressions,
// OR-with-negation, and identifier exclusions must work end-to-end in paper.search & passage.search.
func TestSearchOpsParenthesizedGroupingNegationAndIdentifierExclusions(t *testing.T) {
	ctx := context.Background()
	_, reg, caller, p1, p2, p3 := setupSearchCursorHarness(t, ctx)

	wantSet := func(ids ...string) []string {
		out := append([]string(nil), ids...)
		sort.Strings(out)
		return out
	}

	// Test both keyword-only AND semantic-enabled modes to ensure semantic hits
	// never leak papers/passages excluded by boolean negation.
	for _, disableSem := range []bool{true, false} {
		mode := "semantic-on"
		if disableSem {
			mode = "keyword-only"
		}
		t.Run(mode, func(t *testing.T) {
			// 1. Negated parenthesized OR group: -(Attention OR Contrast) -> only p3.
			res1, err := invokeOpsJSON[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
				Query:           "-(Attention OR Contrast)",
				DisableSemantic: disableSem,
			})
			if err != nil {
				t.Fatalf("paper.search -(Attention OR Contrast): %v", err)
			}
			if got, want := sortedPaperHitIDs(res1), wantSet(p3); !equalStrings(got, want) {
				t.Fatalf("-(Attention OR Contrast) paper hits = %v, want %v", got, want)
			}

			// 2. Standalone negation: -Survey -> excludes p1 (note p2 chunk also has "survey" in "without survey",
			// so p3 is guaranteed in passage.search; check paper.search on -Transformer -> p2, p3).
			res2, err := invokeOpsJSON[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
				Query:           "-Transformer",
				DisableSemantic: disableSem,
			})
			if err != nil {
				t.Fatalf("paper.search -Transformer: %v", err)
			}
			if got, want := sortedPaperHitIDs(res2), wantSet(p2, p3); !equalStrings(got, want) {
				t.Fatalf("-Transformer paper hits = %v, want %v", got, want)
			}

			// 3. Double negation: -(-Attention) -> only p1.
			res3, err := invokeOpsJSON[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
				Query:           "-(-Attention)",
				DisableSemantic: disableSem,
			})
			if err != nil {
				t.Fatalf("paper.search -(-Attention): %v", err)
			}
			if got, want := sortedPaperHitIDs(res3), wantSet(p1); !equalStrings(got, want) {
				t.Fatalf("-(-Attention) paper hits = %v, want %v", got, want)
			}

			// 4. Negated conjunction: -(Tabular Contrastive) -> all 3 papers (none has both).
			res4, err := invokeOpsJSON[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
				Query:           "-(Tabular Contrastive)",
				DisableSemantic: disableSem,
			})
			if err != nil {
				t.Fatalf("paper.search -(Tabular Contrastive): %v", err)
			}
			if got, want := sortedPaperHitIDs(res4), wantSet(p1, p2, p3); !equalStrings(got, want) {
				t.Fatalf("-(Tabular Contrastive) paper hits = %v, want %v", got, want)
			}

			// 5. OR with negation: Visual OR -Transformer -> p2 and p3 (excludes p1) in both paper.search and passage.search.
			res5, err := invokeOpsJSON[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
				Query:           "Visual OR -Transformer",
				DisableSemantic: disableSem,
			})
			if err != nil {
				t.Fatalf("paper.search Visual OR -Transformer: %v", err)
			}
			if got, want := sortedPaperHitIDs(res5), wantSet(p2, p3); !equalStrings(got, want) {
				t.Fatalf("Visual OR -Transformer paper hits = %v, want %v", got, want)
			}
			pass5, err := invokeOpsJSON[ops.PassageSearchIn, ops.PassageSearchOut](t, ctx, reg, caller, "passage.search", ops.PassageSearchIn{
				Query:           "Visual OR -Transformer",
				DisableSemantic: disableSem,
			})
			if err != nil {
				t.Fatalf("passage.search Visual OR -Transformer: %v", err)
			}
			if len(pass5.Data) < 2 {
				t.Fatalf("Visual OR -Transformer passage hits = %d, want >= 2", len(pass5.Data))
			}
			for _, h := range pass5.Data {
				if h.PaperID == p1 {
					t.Fatalf("Visual OR -Transformer leaked excluded paper p1 (%s) in passage.search", p1)
				}
			}

			// 6. Parenthesized group OR negation: (Visual -Transformer) OR -Attention -> p2 and p3.
			res6, err := invokeOpsJSON[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
				Query:           "(Visual -Transformer) OR -Attention",
				DisableSemantic: disableSem,
			})
			if err != nil {
				t.Fatalf("paper.search (Visual -Transformer) OR -Attention: %v", err)
			}
			if got, want := sortedPaperHitIDs(res6), wantSet(p2, p3); !equalStrings(got, want) {
				t.Fatalf("(Visual -Transformer) OR -Attention paper hits = %v, want %v", got, want)
			}

			// 7. Identifier exclusion: p1 has citation_key="attention2017", which starts with "attention",
			// but query explicitly excludes -(transformer OR survey) -> must return 0 hits!
			res7, err := invokeOpsJSON[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
				Query:           "attention -(transformer OR survey)",
				DisableSemantic: disableSem,
			})
			if err != nil {
				t.Fatalf("paper.search attention -(transformer OR survey): %v", err)
			}
			if len(res7.Data) != 0 {
				t.Fatalf("attention -(transformer OR survey) leaked excluded paper via identifier/semantic: %+v", res7.Data)
			}
		})
	}
}

// Regression test: editing an ancestor smart filter must invalidate pagination cursors
// issued for paper.search and passage.search with smartFilterId (M-I-14).
func TestSearchCursorInvalidatedWhenAncestorSmartFilterChanges(t *testing.T) {
	ctx := context.Background()
	_, reg, caller, _, _, _ := setupSearchCursorHarness(t, ctx)

	parent, err := invokeOpsJSON[ops.SmartFilterCreateIn, ops.SmartFilterView](t, ctx, reg, caller, "smart-filter.create", ops.SmartFilterCreateIn{
		Name:  "Root SF",
		Query: "type:article",
	})
	if err != nil {
		t.Fatalf("create parent smart filter: %v", err)
	}
	child, err := invokeOpsJSON[ops.SmartFilterCreateIn, ops.SmartFilterView](t, ctx, reg, caller, "smart-filter.create", ops.SmartFilterCreateIn{
		Name:     "Child SF",
		ParentID: parent.ID,
		Query:    "is:ok",
	})
	if err != nil {
		t.Fatalf("create child smart filter: %v", err)
	}

	page1, err := invokeOpsJSON[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
		Query:           "-NonexistentToken",
		SmartFilterID:   child.ID,
		DisableSemantic: true,
		Page:            op.Page{Limit: 1},
	})
	if err != nil {
		t.Fatalf("paper.search page 1: %v", err)
	}
	if page1.NextCursor == "" {
		t.Fatalf("expected nextCursor from page 1 of paper.search, got %+v", page1)
	}

	pPage1, err := invokeOpsJSON[ops.PassageSearchIn, ops.PassageSearchOut](t, ctx, reg, caller, "passage.search", ops.PassageSearchIn{
		Query:           "-NonexistentToken",
		SmartFilterID:   child.ID,
		DisableSemantic: true,
		Page:            op.Page{Limit: 1},
	})
	if err != nil {
		t.Fatalf("passage.search page 1: %v", err)
	}
	if pPage1.NextCursor == "" {
		t.Fatalf("expected nextCursor from page 1 of passage.search, got %+v", pPage1)
	}

	// Edit parent smart filter query.
	rev := parent.Revision
	if _, err := invokeOpsJSON[ops.SmartFilterUpdateIn, ops.SmartFilterView](t, ctx, reg, caller, "smart-filter.update", ops.SmartFilterUpdateIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &rev},
		ID:        parent.ID,
		Query:     op.PatchField[string]{Set: true, Value: "is:ok"},
	}); err != nil {
		t.Fatalf("update parent smart filter: %v", err)
	}

	// Stale cursors must be rejected because ancestor query changed.
	if _, err := invokeOpsJSON[ops.PaperSearchIn, ops.PaperSearchOut](t, ctx, reg, caller, "paper.search", ops.PaperSearchIn{
		Query:           "-NonexistentToken",
		SmartFilterID:   child.ID,
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: page1.NextCursor},
	}); err == nil {
		t.Fatal("expected stale paper.search cursor to be rejected after ancestor smart filter edit")
	} else {
		var appErr *errs.Error
		if !errors.As(err, &appErr) || !strings.EqualFold(string(appErr.Code), string(errs.CodeStaleCursor)) {
			t.Fatalf("expected staleCursor on stale paper.search cursor, got %v", err)
		}
	}

	if _, err := invokeOpsJSON[ops.PassageSearchIn, ops.PassageSearchOut](t, ctx, reg, caller, "passage.search", ops.PassageSearchIn{
		Query:           "-NonexistentToken",
		SmartFilterID:   child.ID,
		DisableSemantic: true,
		Page:            op.Page{Limit: 1, Cursor: pPage1.NextCursor},
	}); err == nil {
		t.Fatal("expected stale passage.search cursor to be rejected after ancestor smart filter edit")
	}
}
