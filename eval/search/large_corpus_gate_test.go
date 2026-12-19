package main_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/store"
)

// TestLargeCorpusReadOnlyGate executes the P1-13 large-library benchmark gate
// on an isolated temporary copy of a real v1 database (e.g. 156k-paper
// top-conferences). It NEVER touches live libraries: ARMARI_GATE_DB_COPY must
// reside under /tmp or os.TempDir().
func TestLargeCorpusReadOnlyGate(t *testing.T) {
	srcPath := strings.TrimSpace(os.Getenv("ARMARI_GATE_DB_COPY"))
	if srcPath == "" {
		t.Skip("ARMARI_GATE_DB_COPY not set; skipping 116k large-corpus read-only gate")
	}
	absSrc, err := filepath.Abs(srcPath)
	if err != nil {
		t.Fatalf("abs srcPath: %v", err)
	}
	tmpRoot := filepath.Clean(os.TempDir())
	if !strings.HasPrefix(absSrc, "/tmp/") && !strings.HasPrefix(absSrc, "/private/tmp/") && !strings.HasPrefix(absSrc, tmpRoot+string(filepath.Separator)) {
		t.Fatalf("refusing to run gate on non-temp path %q (copy DB read-only into /tmp first)", absSrc)
	}

	ctx := context.Background()
	workDir := strings.TrimSpace(os.Getenv("ARMARI_GATE_WORK_DIR"))
	if workDir == "" {
		workDir = t.TempDir()
	} else {
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatalf("mkdir workDir: %v", err)
		}
	}
	workDBPath := filepath.Join(workDir, "armari.db")

	srcInfo, err := os.Stat(absSrc)
	if err != nil {
		t.Fatalf("stat src: %v", err)
	}
	t.Logf("[GATE] source v1 snapshot: %s (%.2f GiB)", absSrc, float64(srcInfo.Size())/(1024*1024*1024))

	// Copy srcPath -> workDBPath (never mutate srcPath so we can also read v1 chunks from srcPath).
	if err := copyFileSimple(absSrc, workDBPath); err != nil {
		t.Fatalf("copy snapshot to workDir: %v", err)
	}

	// Open srcPath strictly read-only to inspect v1 counts and extract real paper texts.
	srcRO, err := sql.Open("sqlite", "file:"+absSrc+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open srcRO: %v", err)
	}
	defer srcRO.Close()

	var papersN, pdfAttsN, chunkRowsN, chunkPapersN int64
	_ = srcRO.QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE deleted_at IS NULL`).Scan(&papersN)
	_ = srcRO.QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE content_type = 'application/pdf'`).Scan(&pdfAttsN)
	_ = srcRO.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks`).Scan(&chunkRowsN)
	_ = srcRO.QueryRowContext(ctx, `SELECT COUNT(DISTINCT attachment_id) FROM chunks WHERE attachment_id IS NOT NULL`).Scan(&chunkPapersN)
	t.Logf("[GATE] v1 counts: papers=%d pdf_attachments=%d chunks=%d chunked_attachments=%d",
		papersN, pdfAttsN, chunkRowsN, chunkPapersN)

	// 1. Real 0001 -> 0002 auto-migration via store.Open.
	tMig := time.Now()
	db, err := store.Open(ctx, workDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open (v1->v2 migration): %v", err)
	}
	defer func() { _ = db.Close() }()
	migElapsed := time.Since(tMig)

	postMigInfo, _ := os.Stat(workDBPath)
	bakInfo, _ := os.Stat(workDBPath + ".pre-v1-to-v2.bak")
	var pageCount, freelistCount, pageSize int64
	_ = db.Reader().QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount)
	_ = db.Reader().QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freelistCount)
	_ = db.Reader().QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize)
	var semVal string
	_ = db.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'indexing.semantic_enabled'`).Scan(&semVal)

	bakGiB := 0.0
	if bakInfo != nil {
		bakGiB = float64(bakInfo.Size()) / (1024 * 1024 * 1024)
	}
	t.Logf("[GATE] migration 0001->0002: elapsed=%v postMig=%.2f GiB preBak=%.2f GiB freelist=%d/%d (%.1f%%) adaptiveCacheKiB=%d semantic_enabled=%q",
		migElapsed.Round(time.Millisecond),
		float64(postMigInfo.Size())/(1024*1024*1024),
		bakGiB,
		freelistCount, pageCount,
		100.0*float64(freelistCount)/math.Max(1, float64(pageCount)),
		db.AdaptiveBodyCacheKiB(),
		semVal,
	)

	// Remove the temporary pre-v1-to-v2.bak inside workDir to save /tmp space.
	_ = os.Remove(workDBPath + ".pre-v1-to-v2.bak")

	// 2. Real CleanupRetiredJobsTx (P2-1 JSONB + P2-2 disabled embed cleanup).
	tClean := time.Now()
	var cleaned int64
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var cerr error
		cleaned, cerr = pipeline.CleanupRetiredJobsTx(ctx, tx)
		return cerr
	}); err != nil {
		t.Fatalf("CleanupRetiredJobsTx: %v", err)
	}
	t.Logf("[GATE] CleanupRetiredJobsTx: deleted=%d rows in %v", cleaned, time.Since(tClean).Round(time.Millisecond))

	// 3. Reconstruct real paper_docs + paper_body_fts from all real v1 chunked papers.
	type realDocSeed struct {
		paperID      string
		attachmentID string
		sha256       string
		doc          *docjson.Document
	}
	tSeed := time.Now()
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO paper_body_fts(paper_body_fts, rank) VALUES('automerge', 8)`); err != nil {
		t.Fatalf("configure automerge: %v", err)
	}

	realDocsCount, sampleDocs, err := populateRealPaperDocsFromV1Chunks(ctx, srcRO, db)
	if err != nil {
		t.Fatalf("populate real paper_docs: %v", err)
	}
	_, _ = db.Writer().ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	after32kInfo, _ := os.Stat(workDBPath)
	t.Logf("[GATE] Phase A populated %d real paper_docs in %v (db=%.2f GiB, adaptiveCacheKiB=%d)",
		realDocsCount, time.Since(tSeed).Round(time.Millisecond),
		float64(after32kInfo.Size())/(1024*1024*1024),
		db.AdaptiveBodyCacheKiB(),
	)

	// Build 200 real queries (40 broad, 40 medium academic, 40 real identifiers, 40 CJK, 40 forest).
	queries := build200RealGateQueries(ctx, db.Reader())
	t.Logf("[GATE] constructed %d real queries across 5 categories", len(queries))

	// Run Phase A (32k real fulltext) benchmark.
	run200QuerySuite(t, ctx, db, queries, "PhaseA-32k-Real")

	// Phase B: scale paper_docs + paper_body_fts up to all ~116k PDF attachments
	// by cycling through our sampled real academic paper docs (exact 116k scale!).
	if os.Getenv("ARMARI_GATE_SCALE_116K") == "1" && len(sampleDocs) > 0 {
		tScale := time.Now()
		added, err := scaleRemainingAttachments(ctx, db, sampleDocs)
		if err != nil {
			t.Fatalf("scale to 116k: %v", err)
		}
		_, _ = db.Writer().ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
		beforeVacInfo, _ := os.Stat(workDBPath)
		var totalDocs int64
		_ = db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE status = 'ok'`).Scan(&totalDocs)
		t.Logf("[GATE] Phase B scaled +%d docs -> total %d paper_docs in %v (pre-VACUUM db=%.2f GiB, adaptiveCacheKiB=%d)",
			added, totalDocs, time.Since(tScale).Round(time.Millisecond),
			float64(beforeVacInfo.Size())/(1024*1024*1024),
			db.AdaptiveBodyCacheKiB(),
		)

		tVac := time.Now()
		if _, err := db.Writer().ExecContext(ctx, `VACUUM`); err != nil {
			t.Fatalf("VACUUM: %v", err)
		}
		afterVacInfo, _ := os.Stat(workDBPath)
		t.Logf("[GATE] post-VACUUM 116k db=%.2f GiB (VACUUM elapsed=%v, adaptiveCacheKiB=%d)",
			float64(afterVacInfo.Size())/(1024*1024*1024),
			time.Since(tVac).Round(time.Millisecond),
			db.AdaptiveBodyCacheKiB(),
		)

		run200QuerySuite(t, ctx, db, queries, "PhaseB-116k-FullScale")
	}
}

type cachedPreparedTemplate struct {
	headings string
	body     string
	record   paperdoc.Record
}

func populateRealPaperDocsFromV1Chunks(ctx context.Context, srcRO *sql.DB, dst *store.DB) (int, []cachedPreparedTemplate, error) {
	// Stream chunks ordered by paper_id (uses chunks_paper index, zero 3.4GB temp B-tree!).
	rows, err := srcRO.QueryContext(ctx, `
		SELECT c.attachment_id, c.paper_id, COALESCE(a.sha256, ''), c.kind, COALESCE(c.section_path, ''), COALESCE(c.page_start, 0), c.ordinal, c.text
		FROM chunks c
		JOIN attachments a ON a.id = c.attachment_id
		WHERE c.attachment_id IS NOT NULL AND c.kind IN ('text', 'table', 'caption', 'equation', 'abstract')
		ORDER BY c.paper_id ASC
	`)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()

	type rawChunk struct {
		ordinal   int
		pageStart int
		secPath   string
		text      string
	}
	type rawAtt struct {
		attID   string
		paperID string
		sha     string
		chunks  []rawChunk
		maxPage int
	}

	const batchSize = 250
	var (
		cur     *rawAtt
		batch   []*rawAtt
		total   int
		samples []cachedPreparedTemplate
		nowMS   = time.Now().UnixMilli()
	)

	commitBatch := func(items []*rawAtt) error {
		if len(items) == 0 {
			return nil
		}
		preps := make([]paperdoc.PreparedDoc, len(items))
		var wg sync.WaitGroup
		workers := 8
		if workers > len(items) {
			workers = len(items)
		}
		ch := make(chan int, len(items))
		for i := range items {
			ch <- i
		}
		close(ch)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range ch {
					it := items[i]
					sort.Slice(it.chunks, func(a, b int) bool { return it.chunks[a].ordinal < it.chunks[b].ordinal })
					blocks := make([]docjson.Block, 0, min(len(it.chunks)+8, 70))
					for _, ck := range it.chunks {
						if len(blocks) >= 60 {
							break
						}
						var sp []string
						if ck.secPath != "" {
							sp = []string{ck.secPath}
							if len(blocks) == 0 || len(blocks[len(blocks)-1].SectionPath) == 0 || blocks[len(blocks)-1].SectionPath[0] != ck.secPath {
								blocks = append(blocks, docjson.Block{
									ID:          fmt.Sprintf("h-%d", len(blocks)),
									Type:        docjson.BlockHeading,
									Level:       1,
									SectionPath: sp,
									Text:        ck.secPath,
									Spans:       []docjson.Span{docjson.PageSpan(ck.pageStart)},
								})
							}
						}
						blocks = append(blocks, docjson.Block{
							ID:          fmt.Sprintf("b-%d", len(blocks)),
							Type:        docjson.BlockParagraph,
							SectionPath: sp,
							Text:        ck.text,
							Spans:       []docjson.Span{docjson.PageSpan(ck.pageStart)},
						})
					}
					pages := make([]docjson.Page, it.maxPage+1)
					for p := range pages {
						pages[p] = docjson.Page{Index: p, Width: 612, Height: 792, Label: fmt.Sprintf("%d", p+1)}
					}
					doc := &docjson.Document{
						Parser:           "builtin",
						ParserVersion:    "2.0.0",
						ConfigHash:       "gate-reconstruct",
						AttachmentSHA256: it.sha,
						Pages:            pages,
						Blocks:           blocks,
					}
					p, err := paperdoc.PrepareFromDoc(it.paperID, it.attID, it.sha, doc, nowMS)
					if err == nil {
						preps[i] = p
					}
				}
			}()
		}
		wg.Wait()

		return dst.WithTx(ctx, func(tx *sql.Tx) error {
			for _, p := range preps {
				if p.Record.AttachmentID == "" {
					continue
				}
				if _, _, err := paperdoc.UpsertTx(ctx, tx, p); err != nil {
					return err
				}
				total++
				// Keep 500 diverse real prepared docs in RAM for Phase B 116k-row
				// template-expanded scale stress testing (note: Phase B validates
				// SQLite/FTS/L2 scale latency, not 116k unique-PDF parse fidelity).
				if len(samples) < 500 && total%60 == 1 {
					samples = append(samples, cachedPreparedTemplate{
						headings: p.HeadingsText,
						body:     p.BodyText,
						record:   p.Record,
					})
				}
			}
			return nil
		})
	}

	for rows.Next() {
		var attID, paperID, sha, kind, secPath, text string
		var pageStart, ordinal int
		if err := rows.Scan(&attID, &paperID, &sha, &kind, &secPath, &pageStart, &ordinal, &text); err != nil {
			return total, samples, err
		}
		if cur == nil || cur.attID != attID {
			if cur != nil {
				batch = append(batch, cur)
				if len(batch) >= batchSize {
					if err := commitBatch(batch); err != nil {
						return total, samples, err
					}
					batch = batch[:0]
				}
			}
			cur = &rawAtt{attID: attID, paperID: paperID, sha: sha}
		}
		if pageStart < 0 {
			pageStart = 0
		}
		if pageStart > cur.maxPage {
			cur.maxPage = pageStart
		}
		cur.chunks = append(cur.chunks, rawChunk{
			ordinal:   ordinal,
			pageStart: pageStart,
			secPath:   secPath,
			text:      text,
		})
	}
	if err := rows.Err(); err != nil {
		return total, samples, err
	}
	if cur != nil {
		batch = append(batch, cur)
	}
	if err := commitBatch(batch); err != nil {
		return total, samples, err
	}
	return total, samples, nil
}

func scaleRemainingAttachments(ctx context.Context, db *store.DB, templates []cachedPreparedTemplate) (int, error) {
	type attItem struct {
		attID   string
		paperID string
		sha     string
	}
	rows, err := db.Reader().QueryContext(ctx, `
		SELECT a.id, a.paper_id, COALESCE(a.sha256, '')
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		LEFT JOIN paper_docs d ON d.attachment_id = a.id
		WHERE p.deleted_at IS NULL AND a.content_type = 'application/pdf' AND d.attachment_id IS NULL
		ORDER BY a.id ASC
	`)
	if err != nil {
		return 0, err
	}
	var todo []attItem
	for rows.Next() {
		var it attItem
		if err := rows.Scan(&it.attID, &it.paperID, &it.sha); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	const batchSize = 500
	added := 0
	for start := 0; start < len(todo); start += batchSize {
		end := min(len(todo), start+batchSize)
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			for i := start; i < end; i++ {
				it := todo[i]
				tpl := templates[i%len(templates)]
				rec := tpl.record
				rec.AttachmentID = it.attID
				rec.PaperID = it.paperID
				rec.AttachmentSHA256 = it.sha
				prep := paperdoc.PreparedDoc{
					Record:       rec,
					HeadingsText: tpl.headings,
					BodyText:     tpl.body,
				}
				if _, _, err := paperdoc.UpsertTx(ctx, tx, prep); err != nil {
					return err
				}
				added++
			}
			return nil
		}); err != nil {
			return added, err
		}
	}
	return added, nil
}

type gateQuery struct {
	category string
	mode     string
	query    string
}

func build200RealGateQueries(ctx context.Context, r *sql.DB) []gateQuery {
	broad := []string{
		"model", "learning", "network", "training", "method", "data", "performance", "representation",
		"feature", "algorithm", "function", "distribution", "loss", "layer", "optimization", "gradient",
		"attention", "transformer", "generation", "classification", "prediction", "matrix", "vector", "space",
		"state", "policy", "graph", "image", "speech", "audio", "language", "text",
		"sequence", "token", "sample", "estimation", "inference", "regularization", "variance", "architecture",
	}
	medium := []string{
		"speech recognition", "contrastive learning", "diffusion model", "residual quantization",
		"bitwise autoregressive", "neural audio codec", "reinforcement learning", "graph neural network",
		"vision transformer", "masked language modeling", "knowledge distillation", "federated learning",
		"adversarial robustness", "meta learning", "causal inference", "variational autoencoder",
		"normalizing flows", "score matching", "flow matching", "flash attention",
		"low rank adaptation", "mixture of experts", "chain of thought", "retrieval augmented generation",
		"zero shot transfer", "domain adaptation", "self supervised speech", "speaker verification",
		"voice conversion", "text to speech", "source separation", "acoustic modeling",
		"beam search decoding", "quantization aware training", "pruning neural networks", "continual learning",
		"out of distribution", "uncertainty calibration", "conformal prediction", "optimal transport",
	}
	cjk := []string{
		"语音识别", "对比学习", "扩散模型", "残差量化", "注意力机制", "强化学习", "图神经网络", "知识蒸馏",
		"联邦学习", "对抗鲁棒性", "元学习", "因果推断", "变分自编码器", "流匹配", "低秩适配", "混合专家",
		"检索增强", "零样本迁移", "领域自适应", "自监督学习", "说话人识别", "语音合成", "声源分离", "声学建模",
		"量化感知", "模型剪枝", "持续学习", "分布外检测", "不确定性估计", "最优传输", "多模态融合", "表征学习",
		"生成模型", "自回归模型", "序列建模", "特征提取", "梯度下降", "正则化方法", "语义检索", "神经编解码",
	}
	forest := []string{
		"residual vector quantization", "flow matching image generation", "masked bit modeling",
		"error recycling video", "speech neural codec", "next scale prediction", "token consistency regularization",
		"causal self attention", "mixture of experts routing", "low rank adaptation fine tuning",
		"contrastive representation collapse", "diffusion guidance scale", "graph attention pooling",
		"federated averaging convergence", "adversarial training perturbation", "out of distribution detection",
		"conformal prediction coverage", "optimal transport alignment", "continual learning forgetting",
		"knowledge distillation temperature", "beam search length penalty", "speaker embedding cosine",
		"text to speech prosody", "voice conversion timbre", "acoustic unit discovery",
		"self supervised wav2vec", "quantization codebook collapse", "variational lower bound",
		"score based generative", "flash attention memory", "speculative decoding draft",
		"chain of thought reasoning", "retrieval augmented hallucination", "zero shot classification",
		"meta learning inner loop", "causal discovery intervention", "domain generalization invariance",
		"uncertainty calibration temperature", "pruning lottery ticket", "normalizing flows jacobian",
	}

	// Sample 40 real identifiers (citekey / DOI / arXiv) directly from papers table.
	var idents []string
	rows, err := r.QueryContext(ctx, `
		SELECT COALESCE(citation_key, ''), COALESCE(doi, ''), COALESCE(arxiv_id, '')
		FROM papers
		WHERE deleted_at IS NULL AND (citation_key IS NOT NULL OR doi IS NOT NULL OR arxiv_id IS NOT NULL)
		ORDER BY seq ASC
		LIMIT 40
	`)
	if err == nil {
		idx := 0
		for rows.Next() {
			var ck, doi, ax string
			if rows.Scan(&ck, &doi, &ax) == nil {
				switch idx % 3 {
				case 0:
					if ck != "" {
						idents = append(idents, ck)
					} else if doi != "" {
						idents = append(idents, doi)
					} else if ax != "" {
						idents = append(idents, ax)
					}
				case 1:
					if doi != "" {
						idents = append(idents, doi)
					} else if ck != "" {
						idents = append(idents, ck)
					} else if ax != "" {
						idents = append(idents, ax)
					}
				default:
					if ax != "" {
						idents = append(idents, ax)
					} else if doi != "" {
						idents = append(idents, doi)
					} else if ck != "" {
						idents = append(idents, ck)
					}
				}
				idx++
			}
		}
		rows.Close()
	}
	for len(idents) < 40 {
		idents = append(idents, fmt.Sprintf("2401.%05d", 10000+len(idents)))
	}

	var out []gateQuery
	for _, q := range broad {
		out = append(out, gateQuery{category: "broad", mode: search.SearchModePapers, query: q})
	}
	for _, q := range medium {
		out = append(out, gateQuery{category: "medium", mode: search.SearchModePapers, query: q})
	}
	for _, q := range idents[:40] {
		out = append(out, gateQuery{category: "identifier", mode: search.SearchModePapers, query: q})
	}
	for _, q := range cjk {
		out = append(out, gateQuery{category: "cjk", mode: search.SearchModePapers, query: q})
	}
	for _, q := range forest {
		out = append(out, gateQuery{category: "forest", mode: search.SearchModeForest, query: q})
	}
	return out
}

func run200QuerySuite(t *testing.T, ctx context.Context, db *store.DB, queries []gateQuery, label string) {
	t.Helper()
	bodyPool, err := db.OpenReadPool(ctx, db.AdaptiveBodyCacheKiB(), 2)
	if err != nil {
		t.Fatalf("%s OpenReadPool: %v", label, err)
	}
	defer func() { _ = bodyPool.Close() }()

	s, err := search.New(db.Reader(), search.Options{
		BodyReadDB: bodyPool,
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("%s search.New: %v", label, err)
	}

	// Warm FTS page cache on both connections with 5 warm-up queries.
	for _, wq := range []string{"speech recognition", "contrastive learning", "diffusion model", "model", "residual quantization"} {
		_, _ = s.SearchPapers(ctx, search.PaperSearchRequest{Query: wq, Limit: 20})
	}

	allLat := make([]float64, 0, len(queries))
	byCat := make(map[string][]float64)
	papersLat := make([]float64, 0, 160)
	type slowSample struct {
		cat   string
		query string
		ms    float64
		hits  int
	}
	var slowest []slowSample
	nonEmpty := 0

	for _, gq := range queries {
		t0 := time.Now()
		res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
			Query: gq.query,
			Mode:  gq.mode,
			Limit: 20,
		})
		if err != nil {
			t.Fatalf("%s query (%s) %q failed: %v", label, gq.category, gq.query, err)
		}
		ms := float64(time.Since(t0).Microseconds()) / 1000.0
		hits := len(res.Hits)
		if gq.mode == search.SearchModeForest {
			hits = len(res.Forest)
		}
		if hits > 0 {
			nonEmpty++
		}
		allLat = append(allLat, ms)
		byCat[gq.category] = append(byCat[gq.category], ms)
		if gq.mode == search.SearchModePapers {
			papersLat = append(papersLat, ms)
		}
		slowest = append(slowest, slowSample{cat: gq.category, query: gq.query, ms: ms, hits: hits})
	}

	p50, p95 := pcts(allLat)
	pp50, pp95 := pcts(papersLat)
	t.Logf("[GATE:%s] ALL 200 queries (nonEmpty=%d/200): p50=%.2fms p95=%.2fms | paper.search(160): p50=%.2fms p95=%.2fms",
		label, nonEmpty, p50, p95, pp50, pp95)
	for _, cat := range []string{"broad", "medium", "identifier", "cjk", "forest"} {
		cp50, cp95 := pcts(byCat[cat])
		t.Logf("[GATE:%s]   %-10s (n=%2d): p50=%.2fms p95=%.2fms", label, cat, len(byCat[cat]), cp50, cp95)
	}
	sort.Slice(slowest, func(i, j int) bool { return slowest[i].ms > slowest[j].ms })
	for i := 0; i < min(8, len(slowest)); i++ {
		ss := slowest[i]
		t.Logf("[GATE:%s]   slow#%d: %.2fms [%s] hits=%d q=%q", label, i+1, ss.ms, ss.cat, ss.hits, ss.query)
	}

	// P1-1 trash-item zero-cliff check: soft-delete 1 paper and re-run 20 medium queries.
	var samplePID string
	_ = db.Reader().QueryRowContext(ctx, `SELECT id FROM papers WHERE deleted_at IS NULL ORDER BY seq DESC LIMIT 1`).Scan(&samplePID)
	if samplePID != "" {
		_, _ = db.Writer().ExecContext(ctx, `UPDATE papers SET deleted_at = 1700000000000 WHERE id = ?`, samplePID)
		var trashLat []float64
		for _, gq := range queries[40:60] {
			t0 := time.Now()
			_, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: gq.query, Limit: 20})
			if err != nil {
				t.Fatalf("%s trash check query %q: %v", label, gq.query, err)
			}
			trashLat = append(trashLat, float64(time.Since(t0).Microseconds())/1000.0)
		}
		_, _ = db.Writer().ExecContext(ctx, `UPDATE papers SET deleted_at = NULL WHERE id = ?`, samplePID)
		tp50, tp95 := pcts(trashLat)
		t.Logf("[GATE:%s]   with-1-trash (n=20 medium): p50=%.2fms p95=%.2fms (P1-1 zero-cliff check)", label, tp50, tp95)
	}
}

func pcts(xs []float64) (p50, p95 float64) {
	if len(xs) == 0 {
		return 0, 0
	}
	cp := append([]float64(nil), xs...)
	sort.Float64s(cp)
	p50 = cp[len(cp)*50/100]
	p95 = cp[min(len(cp)-1, len(cp)*95/100)]
	return p50, p95
}

func copyFileSimple(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := out.ReadFrom(in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
