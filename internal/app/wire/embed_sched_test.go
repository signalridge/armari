package wire_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/sched"
)

func setupOpenAIEmbedContainer(t *testing.T, handler http.HandlerFunc) (*wire.Container, string, <-chan struct{}) {
	t.Helper()
	ctx := testContext(t)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c, _, libDir, wake := newTestContainer(t)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureEmbedding: %v", err)
	}
	return c, libDir, wake
}

func makeOpenAIEmbedResp(inputs []string) map[string]any {
	type item struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	}
	data := make([]item, len(inputs))
	for i := range inputs {
		v := make([]float32, 256)
		v[0] = 1.0
		v[1] = float32(i+1) * 0.01
		data[i] = item{Index: i, Embedding: v}
	}
	return map[string]any{"data": data}
}

func TestEmbedSched_SingleVectorPerPaperAndInputHashReuse(t *testing.T) {
	ctx := testContext(t)

	var (
		mu        sync.Mutex
		allInputs []string
	)
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		allInputs = append(allInputs, req.Input...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})

	p := model.Paper{
		Status:      model.StatusOK,
		Type:        "article",
		Title:       "Paper Level Embedding Reuse",
		Abstract:    "Compact paper-level semantic embedding built from title, abstract, and top headings.",
		CitationKey: "r2026reuse",
	}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}

	attID := "att-reuse-1"
	sha := strings.Repeat("a", 64)
	now := time.Now().UnixMilli()
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', 'dummy.pdf', 'application/pdf', ?, 100, ?, 'ok', ?)
		`, attID, p.ID, sha, now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	upsertDoc := func(headings []string, body string) {
		var blocks []docjson.Block
		for i, h := range headings {
			blocks = append(blocks, docjson.Block{
				ID:          fmt.Sprintf("h%d", i+1),
				Type:        docjson.BlockHeading,
				Level:       1,
				SectionPath: []string{h},
				Text:        h,
				Spans:       []docjson.Span{docjson.PageSpan(0)},
			})
		}
		blocks = append(blocks, docjson.Block{
			ID:          "p1",
			Type:        docjson.BlockParagraph,
			SectionPath: headings[:1],
			Text:        body,
			Spans:       []docjson.Span{docjson.PageSpan(0)},
		})
		doc := &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "2.0.0",
			ConfigHash:       "cfg1",
			AttachmentSHA256: sha,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks:           blocks,
		}
		prep, err := paperdoc.PrepareFromDoc(p.ID, attID, sha, doc, time.Now().UnixMilli()+10)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, _, err := paperdoc.UpsertTx(ctx, tx, prep)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	upsertDoc([]string{"1 Introduction", "2 Method"}, "Body paragraph version 1.")
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobDone)

	mu.Lock()
	if len(allInputs) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 embedding input per paper, got %d (%v)", len(allInputs), allInputs)
	}
	if !strings.Contains(allInputs[0], p.Title) || !strings.Contains(allInputs[0], "2 Method") {
		got := allInputs[0]
		mu.Unlock()
		t.Fatalf("expected title + level-1 heading in paper embedding input, got %q", got)
	}
	allInputs = nil
	mu.Unlock()

	// Re-parsing body without changing title/abstract/level-1 headings must reuse paper_embeddings with 0 HTTP calls.
	upsertDoc([]string{"1 Introduction", "2 Method"}, "Body paragraph version 2 with completely different text.")
	j2, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "second embed job done", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, j2.ID)
		return err == nil && v.State == "completed", nil
	})
	mu.Lock()
	unchangedCalls := len(allInputs)
	mu.Unlock()
	if unchangedCalls != 0 {
		t.Fatalf("expected 0 HTTP calls when title/abstract/L1 headings unchanged, got %d", unchangedCalls)
	}

	// Updating a level-1 outline heading triggers 1 fresh embedding call.
	upsertDoc([]string{"1 Introduction", "2 New Architecture"}, "Body paragraph version 3.")
	j3, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "third embed job done", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, j3.ID)
		return err == nil && v.State == "completed", nil
	})
	mu.Lock()
	if len(allInputs) != 1 || !strings.Contains(allInputs[0], "2 New Architecture") {
		got := append([]string(nil), allInputs...)
		mu.Unlock()
		t.Fatalf("expected 1 re-embed with updated L1 heading, got %v", got)
	}
	mu.Unlock()
}

func TestEmbedSched_429PausesProviderPoolAndSnoozesWithoutBurningAttempts(t *testing.T) {
	ctx := testContext(t)

	var (
		hit429   atomic.Bool
		calls    atomic.Int32
		calls429 atomic.Int32
	)
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if hit429.CompareAndSwap(false, true) {
			calls429.Add(1)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})

	p1 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Rate Limit P1", CitationKey: "rl2026a"}
	p2 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Rate Limit P2", CitationKey: "rl2026b"}
	if err := c.Library.CreatePaper(ctx, &p1); err != nil {
		t.Fatal(err)
	}
	if err := c.Library.CreatePaper(ctx, &p2); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	j1, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p1.ID}, sched.PriorityBackground, false)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p2.ID}, sched.PriorityBackground, false)
	if err != nil {
		t.Fatal(err)
	}

	waitJobStatus(t, ctx, c, wake, p1.ID, model.JobEmbed, model.JobDone)
	waitJobStatus(t, ctx, c, wake, p2.ID, model.JobEmbed, model.JobDone)

	v1, _ := c.Sched.GetJob(ctx, j1.ID)
	v2, _ := c.Sched.GetJob(ctx, j2.ID)
	if v1.Attempt != 1 || v2.Attempt != 1 {
		t.Fatalf("expected 429 defer/snooze to not consume attempts, got attempts p1=%d p2=%d", v1.Attempt, v2.Attempt)
	}
	if calls429.Load() != 1 {
		t.Fatalf("expected single 429 response to pause pool, got %d", calls429.Load())
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 total HTTP calls (1x 429 + 2x ok), got %d", calls.Load())
	}
}

func TestEmbedSched_CancelByPaperPreventsLanding(t *testing.T) {
	ctx := testContext(t)

	inHTTP := make(chan struct{})
	releaseHTTP := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseHTTP) }) }
	c, _, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case inHTTP <- struct{}{}:
		default:
		}
		// Wait for release (ignoring request context to exercise FenceTx).
		<-releaseHTTP
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})
	defer closeRelease()

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Cancel Paper", CitationKey: "c2026p"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatal(err)
	}
	<-inHTTP

	canceledIDs, err := c.Sched.CancelByPaper(ctx, p.ID)
	if err != nil {
		t.Fatalf("CancelByPaper: %v", err)
	}
	if len(canceledIDs) != 1 {
		t.Fatalf("canceledIDs = %v, want 1", canceledIDs)
	}

	// Unblock the in-flight HTTP call AFTER CancelByPaper committed: FenceTx must reject landing results.
	closeRelease()
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobCanceled)

	var embCount int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_embeddings WHERE paper_id = ?`, p.ID).Scan(&embCount); err != nil {
		t.Fatal(err)
	}
	if embCount != 0 {
		t.Fatalf("cancelled embed job landed %d rows in paper_embeddings, want 0", embCount)
	}
}

type stubParserForTest struct {
	name, version, cfgHash string
}

func (s stubParserForTest) Name() string                                         { return s.name }
func (s stubParserForTest) Version(context.Context) (string, error)              { return s.version, nil }
func (s stubParserForTest) ConfigHash() string                                   { return s.cfgHash }
func (s stubParserForTest) Available(context.Context) bool                       { return true }
func (s stubParserForTest) Capabilities() parse.Capabilities                     { return parse.Capabilities{} }
func (s stubParserForTest) Parse(context.Context, string) (*parse.Result, error) { return nil, nil }

func TestEmbedSched_ParserUpgradeReusesEmbeddingsByInputHash(t *testing.T) {
	ctx := testContext(t)

	var (
		mu             sync.Mutex
		embeddedInputs []string
	)
	c, libDir, wake := setupOpenAIEmbedContainer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		embeddedInputs = append(embeddedInputs, req.Input...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	})

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Parser Upgrade Paper", CitationKey: "upgrade2026"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("d", 64)
	now := time.Now().UnixMilli()
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-upg', ?, 'main', 'managed', 'upgrade.pdf', 'application/pdf', ?, 1234, ?, 'ok', ?)
		`, p.ID, sha, now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	sharedText := "Shared body paragraph whose content remains identical across parser upgrades for vector reuse verification."
	saveOpts := parse.SaveOptions{
		OnIndexed: func(ctx context.Context, tx *sql.Tx, paperID, _ string) error {
			return c.EnqueueEmbedTx(ctx, tx, wire.EmbedJobArgs{PaperID: paperID}, sched.PriorityInteractive)
		},
	}

	// 1. Save builtin parse result -> persists paper_docs, triggers embed.
	builtinDoc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		ConfigHash:       "b2",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "h1", Type: docjson.BlockHeading, Level: 1, SectionPath: []string{"1 Introduction"}, Text: "1 Introduction", Spans: []docjson.Span{docjson.PageSpan(0)}},
			{ID: "b1", Type: docjson.BlockParagraph, SectionPath: []string{"1 Introduction"}, Text: sharedText, Spans: []docjson.Span{docjson.PageSpan(0)}},
		},
	}
	prepBuiltin, err := parse.PrepareOutcome(ctx, libDir, "att-upg", sha, stubParserForTest{"builtin", "2.0.0", "b2"}, &parse.Result{Doc: builtinDoc}, nil, saveOpts)
	if err != nil {
		t.Fatalf("PrepareOutcome builtin: %v", err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		doc, switched, err := parse.SavePreparedTx(ctx, tx, prepBuiltin, saveOpts)
		if err != nil {
			return err
		}
		if !switched || !doc.IsCurrent {
			return fmt.Errorf("expected builtin to become current: switched=%v current=%v", switched, doc.IsCurrent)
		}
		return nil
	}); err != nil {
		t.Fatalf("SavePreparedTx builtin: %v", err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	waitJobStatus(t, ctx, c, wake, p.ID, model.JobEmbed, model.JobDone)

	mu.Lock()
	initialEmbeds := len(embeddedInputs)
	mu.Unlock()
	if initialEmbeds != 1 {
		t.Fatalf("initial embedded inputs = %d, want 1", initialEmbeds)
	}

	// 2. Upgrade to docling with identical heading + coordinates so SelectBest upgrades.
	// Since title + abstract + level-1 headings are identical, paper_embeddings reuses via input_hash with 0 extra HTTP calls.
	doclingDoc := &docjson.Document{
		Parser:           "docling",
		ParserVersion:    "2.0.0",
		ConfigHash:       "d1",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "dh1", Type: docjson.BlockHeading, Level: 1, SectionPath: []string{"1 Introduction"}, Text: "1 Introduction", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 60, 500, 90})}},
			{ID: "d1", Type: docjson.BlockParagraph, SectionPath: []string{"1 Introduction"}, Text: sharedText, Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 100, 500, 140})}},
		},
	}
	prepDocling, err := parse.PrepareOutcome(ctx, libDir, "att-upg", sha, stubParserForTest{"docling", "2.0.0", "d1"}, &parse.Result{Doc: doclingDoc}, nil, saveOpts)
	if err != nil {
		t.Fatalf("PrepareOutcome docling: %v", err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		doc, switched, err := parse.SavePreparedTx(ctx, tx, prepDocling, saveOpts)
		if err != nil {
			return err
		}
		if !switched || !doc.IsCurrent {
			return fmt.Errorf("expected docling to become current: switched=%v current=%v", switched, doc.IsCurrent)
		}
		return nil
	}); err != nil {
		t.Fatalf("SavePreparedTx docling: %v", err)
	}

	// Wait until all embed jobs for this paper settle.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var parserName string
		var embRows, activeJobs int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT parser FROM paper_docs WHERE attachment_id = 'att-upg'`).Scan(&parserName)
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_embeddings WHERE paper_id = ?`, p.ID).Scan(&embRows)
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job rj JOIN sched_jobs sj ON sj.river_job_id = rj.id WHERE sj.paper_id = ? AND rj.state NOT IN ('completed','discarded','cancelled')`, p.ID).Scan(&activeJobs)
		if parserName == "docling" && embRows == 1 && activeJobs == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	var parserAfter string
	var embAfter int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT parser FROM paper_docs WHERE attachment_id = 'att-upg'`).Scan(&parserAfter)
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_embeddings WHERE paper_id = ?`, p.ID).Scan(&embAfter)
	if parserAfter != "docling" || embAfter != 1 {
		t.Fatalf("after upgrade parser=%q embAfter=%d, want docling/1", parserAfter, embAfter)
	}

	mu.Lock()
	afterUpgradeEmbeds := len(embeddedInputs)
	mu.Unlock()
	if afterUpgradeEmbeds != initialEmbeds {
		t.Fatalf("parser upgrade triggered %d new embedding calls (total %d vs initial %d), want 0 reused via input_hash", afterUpgradeEmbeds-initialEmbeds, afterUpgradeEmbeds, initialEmbeds)
	}
}
