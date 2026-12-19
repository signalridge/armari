package searcheval_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/signalridge/armari/internal/app/eval/searcheval"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/store"
)

func seedMultiPagePaper(t *testing.T, ctx context.Context, db *store.DB, seq int64, paperID, title, abstract string, blocks []docjson.Block, pages int) {
	t.Helper()
	now := int64(1700000000000) + seq*1000
	attID := "att-" + paperID
	sha := fmt.Sprintf("%064x", seq)
	doc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		AttachmentSHA256: sha,
		Pages:            make([]docjson.Page, pages),
		Blocks:           blocks,
	}
	for i := 0; i < pages; i++ {
		doc.Pages[i] = docjson.Page{Index: i, Width: 612, Height: 792}
	}
	prep, err := paperdoc.PrepareFromDoc(paperID, attID, sha, doc, now)
	if err != nil {
		t.Fatalf("PrepareFromDoc(%s): %v", paperID, err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, abstract, year, venue, added_at, updated_at)
			VALUES (?, ?, 'ok', 'conference', ?, ?, 2026, 'ICML', ?, ?)
		`, paperID, seq, title, abstract, now, now); err != nil {
			return err
		}
		if err := ftsindex.InsertPaper(ctx, tx, seq, ftsindex.PaperDoc{
			Title:    title,
			Abstract: abstract,
			Venue:    "ICML",
		}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 2048, ?, ?, 1, 'ok', ?)
		`, attID, paperID, fmt.Sprintf("papers/%s.pdf", paperID), sha, now, pages, now); err != nil {
			return err
		}
		_, _, err := paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatalf("seed paper %s: %v", paperID, err)
	}
}

func TestKnownSourceNeedleEval_300Sentences(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	// Seed 60 multi-page papers (8 pages each = 480 pages) with shared domain vocabulary
	// plus realistic per-paper/per-page experimental findings and identifiers.
	domains := []string{"autoregressive", "quantization", "residual", "acoustic", "spectral", "diffusion", "hierarchical", "transformer"}
	datasets := []string{"librispeech", "vctk", "commonvoice", "gigaspeech", "multilingual", "emilia", "imagenet", "kinetics"}
	metrics := []string{"perplexity", "intelligibility", "fidelity", "latency", "throughput", "consistency", "calibration", "robustness"}
	mechanisms := []string{"bitwise", "codebook", "cascaded", "parallel", "masked", "flowmatching", "adaptive", "structured", "latent", "entropy", "pruning"}

	for p := 0; p < 60; p++ {
		paperID := fmt.Sprintf("needle-paper-%03d", p)
		dom := domains[p%len(domains)]
		mech := mechanisms[p%len(mechanisms)]
		paperTag := fmt.Sprintf("arx%03d", p)
		title := fmt.Sprintf("Scalable %s %s Learning %s", dom, mech, paperTag)
		abstract := fmt.Sprintf("We analyze %s %s architectures with shared background benchmarks.", dom, mech)
		var blocks []docjson.Block
		for pg := 0; pg < 8; pg++ {
			ds := datasets[(p+pg)%len(datasets)]
			mt := metrics[(p*5+pg)%len(metrics)]
			schedTag := fmt.Sprintf("gamma%02dpage%d", p, pg)
			ablationTag := fmt.Sprintf("delta%02dpg%d", p, pg)
			blocks = append(blocks,
				docjson.Block{
					ID:    fmt.Sprintf("h-%d-%d", p, pg),
					Type:  docjson.BlockHeading,
					Level: 1,
					Text:  fmt.Sprintf("%d Section %s %s", pg+1, dom, ds),
					Spans: []docjson.Span{docjson.RectSpan(pg, model.Rect{72, 80, 540, 100})},
				},
				docjson.Block{
					ID:   fmt.Sprintf("b-%d-%d", p, pg),
					Type: docjson.BlockParagraph,
					Text: fmt.Sprintf(
						"Evaluating %s under %s %s schedule %s improves %s on %s benchmark %s. "+
							"Ablation %s shows %s %s refinement stabilizes %s across %s trials.",
						paperTag, dom, mech, schedTag, mt, ds, ablationTag,
						ablationTag, mech, schedTag, mt, paperTag,
					),
					Spans: []docjson.Span{docjson.RectSpan(pg, model.Rect{72, 120, 540, 220})},
				},
			)
		}
		seedMultiPagePaper(t, ctx, db, int64(p+1), paperID, title, abstract, blocks, 8)
	}

	searcher, err := search.New(db.Reader(), search.Options{LibraryDir: dir})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}

	rep, err := searcheval.RunKnownSourceNeedleEval(ctx, db.Reader(), searcher, searcheval.NeedleEvalConfig{
		Samples:         300,
		Seed:            42,
		DisableSemantic: true,
	})
	if err != nil {
		t.Fatalf("RunKnownSourceNeedleEval: %v", err)
	}
	t.Logf("300-sentence needle eval: total=%d paperR@10=%.3f (%d/%d) pageInTop3=%.3f (%d/%d) p50=%.2fms p95=%.2fms",
		rep.TotalQueries, rep.PaperRecallAt10, rep.PaperHitAt10, rep.TotalQueries,
		rep.PageInTop3Excerpts, rep.PageHitInTop3, rep.TotalQueries, rep.P50MS, rep.P95MS)

	if rep.TotalQueries != 300 {
		t.Fatalf("TotalQueries = %d, want 300", rep.TotalQueries)
	}
	if rep.PaperRecallAt10 < 0.90 {
		t.Fatalf("PaperRecallAt10 = %.3f, want >= 0.90", rep.PaperRecallAt10)
	}
	if rep.PageInTop3Excerpts < 0.80 {
		t.Fatalf("PageInTop3Excerpts = %.3f, want >= 0.80", rep.PageInTop3Excerpts)
	}
}

func TestCJKNearRetrievalEval(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	// Seed Chinese & Japanese multi-page papers where generic terms appear in many papers,
	// while specific multi-term phrases co-occur tightly on a target page (exercising CJK NEAR).
	type cjkCase struct {
		paperID    string
		title      string
		targetPage int // 1-based
		query      string
		blocks     []docjson.Block
	}
	cases := []cjkCase{
		{
			paperID:    "zh-rvq-1",
			title:      "残差向量量化语音合成架构分析",
			targetPage: 4,
			query:      "残差量化 声码器 误差传播",
			blocks: []docjson.Block{
				{ID: "z1", Type: docjson.BlockHeading, Level: 1, Text: "一、引言", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 80, 500, 100})}},
				{ID: "z2", Type: docjson.BlockParagraph, Text: "神经语音编解码器广泛用于语音生成任务与声学建模。", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 120, 500, 200})}},
				{ID: "z3", Type: docjson.BlockHeading, Level: 1, Text: "四、深度误差分析", Spans: []docjson.Span{docjson.RectSpan(3, model.Rect{72, 80, 500, 100})}},
				{ID: "z4", Type: docjson.BlockParagraph, Text: "在多层残差量化推理过程中，前端声码器会放大码本预测产生的误差传播，导致高频失真。", Spans: []docjson.Span{docjson.RectSpan(3, model.Rect{72, 120, 500, 240})}},
			},
		},
		{
			paperID:    "zh-distractor",
			title:      "大规模语音预训练综述",
			targetPage: 1,
			query:      "",
			blocks: []docjson.Block{
				{ID: "d1", Type: docjson.BlockParagraph, Text: "本文综述了残差量化在不同数据集上的压缩率表现。随着多模态表示与自监督表征学习的发展，各类音频特征提取网络在不同采样率与声学环境下展现了广泛适用性，相关实验对比涵盖了公开数据集的统计指标与计算复杂度。", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 120, 500, 200})}},
				{ID: "d1b", Type: docjson.BlockParagraph, Text: "进一步地，我们在不同批次大小、学习率调度策略、数据增强流程和混合精度训练配置下记录了吞吐量、显存占用以及收敛曲线变化情况，同时整理了开源工具链在跨平台部署时的兼容性说明与工程实践经验总结。", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 220, 500, 320})}},
				{ID: "d2", Type: docjson.BlockParagraph, Text: "传统声码器在低比特率下需要更强的先验约束。实验章节还讨论了多种滤波组设计、相位重构方法、梅尔频谱归一化参数、帧移步长配置以及批归一化层在长音频流式推理过程中的内存延迟与硬件吞吐表现。", Spans: []docjson.Span{docjson.RectSpan(1, model.Rect{72, 120, 500, 200})}},
				{ID: "d2b", Type: docjson.BlockParagraph, Text: "在多说话人迁移与跨语种适应评测中，我们统计了主观自然度评分、客观频谱失真指标、说话人嵌入余弦相似度以及不同背景噪声水平下的鲁棒性退化曲线，以全面衡量各类模型在真实业务场景中的综合表现。", Spans: []docjson.Span{docjson.RectSpan(2, model.Rect{72, 120, 500, 200})}},
				{ID: "d3", Type: docjson.BlockParagraph, Text: "梯度消失与误差传播在长序列训练中同样显著。", Spans: []docjson.Span{docjson.RectSpan(4, model.Rect{72, 120, 500, 200})}},
			},
		},
		{
			paperID:    "ja-speech-1",
			title:      "階層的音声トークン予測に関する研究",
			targetPage: 3,
			query:      "音声合成 量子化 自己回帰",
			blocks: []docjson.Block{
				{ID: "j1", Type: docjson.BlockHeading, Level: 1, Text: "1 はじめに", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 80, 500, 100})}},
				{ID: "j2", Type: docjson.BlockParagraph, Text: "近年の音声処理では離散表現が重要な役割を果たしている。", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 120, 500, 200})}},
				{ID: "j3", Type: docjson.BlockHeading, Level: 1, Text: "3 提案手法", Spans: []docjson.Span{docjson.RectSpan(2, model.Rect{72, 80, 500, 100})}},
				{ID: "j4", Type: docjson.BlockParagraph, Text: "提案する音声合成モデルは残差量子化コード列を階層的な自己回帰トランスフォーマーで予測する。", Spans: []docjson.Span{docjson.RectSpan(2, model.Rect{72, 120, 500, 240})}},
			},
		},
		{
			paperID:    "zh-mixed-en",
			title:      "多尺度视觉生成模型评估",
			targetPage: 2,
			query:      "多尺度 自回归 残差补偿",
			blocks: []docjson.Block{
				{ID: "m1", Type: docjson.BlockParagraph, Text: "图像生成模型近年来发展迅速。", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 120, 500, 200})}},
				{ID: "m2", Type: docjson.BlockParagraph, Text: "在多尺度自回归框架中，引入连续空间的残差补偿模块可以显著降低量化失真。", Spans: []docjson.Span{docjson.RectSpan(1, model.Rect{72, 120, 500, 240})}},
			},
		},
	}

	for i, tc := range cases {
		seedMultiPagePaper(t, ctx, db, int64(i+1), tc.paperID, tc.title, "", tc.blocks, 5)
	}

	searcher, err := search.New(db.Reader(), search.Options{LibraryDir: dir})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}

	for _, tc := range cases {
		if tc.query == "" {
			continue
		}
		res, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{
			Query:           tc.query,
			Limit:           5,
			DisableSemantic: true,
		})
		if err != nil {
			t.Fatalf("CJK query %q returned error: %v", tc.query, err)
		}
		if len(res.Hits) == 0 {
			t.Fatalf("CJK query %q returned 0 hits", tc.query)
		}
		if res.Hits[0].PaperID != tc.paperID {
			t.Fatalf("CJK query %q top-1 = %s, want %s (hits=%+v)", tc.query, res.Hits[0].PaperID, tc.paperID, res.Hits)
		}
		foundPage := false
		for i := 0; i < min(3, len(res.Hits[0].Snippets)); i++ {
			if loc := res.Hits[0].Snippets[i].Locator; loc != nil && loc.PageIndex+1 == tc.targetPage {
				foundPage = true
				break
			}
		}
		if !foundPage {
			t.Fatalf("CJK query %q did not surface target page %d in top-3 snippets: %+v", tc.query, tc.targetPage, res.Hits[0].Snippets)
		}
	}
}
