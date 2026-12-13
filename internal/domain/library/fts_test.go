package library_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
)

func TestFTSIncrementalVsRebuildParity(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700001000, 0)
	lib, _, _ := openTestLibrary(t, func() time.Time { return now })

	// Create diverse papers in English, Chinese, and mixed CJK/English.
	p1 := &model.Paper{
		Status:   model.StatusOK,
		Title:    "SCARF: Self-Supervised Contrastive Learning",
		Abstract: "Corruption-based contrastive learning for tabular data.",
		Venue:    "International Conference on Learning Representations",
		Year:     intPtr(2022),
		Creators: []model.Creator{{Family: "Bahri", Given: "Dara", Role: "author"}},
		Tags:     []model.Tag{{Name: "tabular"}},
	}
	p2 := &model.Paper{
		Status:   model.StatusOK,
		Title:    "基于图神经网络的分子性质预测",
		Abstract: "本文提出一种结合对比学习的图注意力机制。",
		Venue:    "计算机学报",
		Year:     intPtr(2024),
		Creators: []model.Creator{{Family: "李", Given: "明", Role: "author"}},
		Tags:     []model.Tag{{Name: "图网络"}},
	}
	p3 := &model.Paper{
		Status:   model.StatusOK,
		Title:    "Transformer架构下的跨模态检索研究",
		Abstract: "结合 Vision Transformer 与对比学习的多语言文本编码器。",
		Venue:    "NeurIPS",
		Year:     intPtr(2023),
		Creators: []model.Creator{{Family: "王", Given: "芳", Role: "author"}},
		Tags:     []model.Tag{{Name: "多模态"}},
	}
	p4 := &model.Paper{
		Status:   model.StatusOK,
		Title:    "Temporary Paper To Soft Delete",
		Abstract: "Contains unique keyword ephemeraltoken.",
		Year:     intPtr(2021),
	}
	for _, p := range []*model.Paper{p1, p2, p3, p4} {
		now = now.Add(time.Second)
		if err := lib.CreatePaper(ctx, p); err != nil {
			t.Fatalf("CreatePaper: %v", err)
		}
	}

	// Perform incremental mutations across all indexed fields:
	// 1. Update title, abstract, venue, creators on p1.
	now = now.Add(time.Second)
	if _, err := lib.UpdatePaper(ctx, p1.ID, library.PaperUpdate{
		VenueShort: strPtr("ICLR"),
		Abstract:   strPtr("Updated tabular contrastive pretraining with feature corruption."),
		Creators:   &[]model.Creator{{Family: "Bahri", Given: "Dara", Role: "author"}, {Family: "Yoon", Given: "Jinsung", Role: "author"}},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Add, rename, and delete tags.
	tOld, err := lib.AddPaperTag(ctx, p2.ID, "旧标签名", "user")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.UpdateTag(ctx, tOld.ID, "分子表示", ""); err != nil {
		t.Fatal(err)
	}
	tDel, err := lib.AddPaperTag(ctx, p3.ID, "待删除标签", "user")
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.DeleteTag(ctx, tDel.ID); err != nil {
		t.Fatal(err)
	}

	// 3. Add, update, and delete notes.
	n1, err := lib.CreateNote(ctx, p1.ID, "初期笔记：表格数据增强")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.UpdateNote(ctx, n1.ID, "修订笔记：特征遮蔽与对比损失"); err != nil {
		t.Fatal(err)
	}
	n2, err := lib.CreateNote(ctx, p2.ID, "将被删除的笔记内容")
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.DeleteNote(ctx, n2.ID); err != nil {
		t.Fatal(err)
	}

	// 4. Soft-delete p4, soft-delete and restore p3.
	if err := lib.SoftDeletePaper(ctx, p4.ID); err != nil {
		t.Fatal(err)
	}
	if err := lib.SoftDeletePaper(ctx, p3.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.RestorePaper(ctx, p3.ID); err != nil {
		t.Fatal(err)
	}

	queries := []string{
		// Single Chinese character
		"图",
		"对",
		// Multi-character Chinese words
		"对比学习",
		"图注意力",
		"跨模态检索",
		"李明",      // CJK creator family+given
		"分子表示",    // Renamed tag
		"旧标签名",    // Old tag name (must be 0 hits)
		"待删除标签",   // Deleted tag (must be 0 hits)
		"特征遮蔽",    // Updated note
		"将被删除的笔记", // Deleted note (must be 0 hits)
		"表格数据增强",  // Old note text (must be 0 hits)
		// English terms and phrases
		"SCARF",
		"ICLR",
		"Yoon",
		`"tabular contrastive"`,
		"ephemeraltoken", // Soft-deleted p4 (must be 0 hits)
		// Mixed CJK + English + filters + boolean operators
		"Transformer 跨模态",
		"对比学习 OR Transformer",
		"对比学习 -图注意力",
		"对比学习 year:>=2023",
	}

	snapshotResults := func() map[string][]string {
		res := make(map[string][]string, len(queries))
		for _, q := range queries {
			items, total, err := lib.List(ctx, q, library.SortRelevance, 0, 50)
			if err != nil {
				t.Fatalf("List(%q) failed: %v", q, err)
			}
			if total != len(items) {
				t.Fatalf("List(%q) total=%d != len=%d", q, total, len(items))
			}
			ids := make([]string, len(items))
			for i, it := range items {
				ids[i] = it.ID
			}
			res[q] = ids
		}
		return res
	}

	beforeRebuild := snapshotResults()

	// Sanity check a few expected results before comparing against rebuild.
	if len(beforeRebuild["对比学习"]) != 2 {
		t.Fatalf("expected 2 hits for 对比学习, got %v", beforeRebuild["对比学习"])
	}
	if len(beforeRebuild["旧标签名"]) != 0 || len(beforeRebuild["待删除标签"]) != 0 || len(beforeRebuild["ephemeraltoken"]) != 0 {
		t.Fatalf("stale tokens matched before rebuild: %+v", beforeRebuild)
	}

	if err := lib.RebuildPaperFTS(ctx); err != nil {
		t.Fatalf("RebuildPaperFTS: %v", err)
	}

	afterRebuild := snapshotResults()

	for _, q := range queries {
		b := beforeRebuild[q]
		a := afterRebuild[q]
		if len(b) != len(a) {
			t.Fatalf("FTS parity mismatch for %q:\n  incremental=%v\n  rebuild    =%v", q, b, a)
		}
		for i := range b {
			if b[i] != a[i] {
				t.Fatalf("FTS order/id mismatch for %q:\n  incremental=%v\n  rebuild    =%v", q, b, a)
			}
		}
	}
}

func TestRebuildPaperFTSTx_IncrementsPaperFTSGen(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700001000, 0)
	lib, db, _ := openTestLibrary(t, func() time.Time { return now })

	if err := lib.CreatePaper(ctx, &model.Paper{
		Status: model.StatusOK,
		Title:  "Paper FTS Generation Test",
	}); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}

	readGen := func() string {
		var val string
		err := db.Reader().QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'paper_fts_gen'`).Scan(&val)
		if errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		if err != nil {
			t.Fatalf("read paper_fts_gen: %v", err)
		}
		return val
	}

	if err := lib.RebuildPaperFTS(ctx); err != nil {
		t.Fatalf("RebuildPaperFTS #1: %v", err)
	}
	gen1 := readGen()
	if gen1 != "1" {
		t.Fatalf("after first RebuildPaperFTS, paper_fts_gen = %q, want %q", gen1, "1")
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		return lib.RebuildPaperFTSTx(ctx, tx)
	}); err != nil {
		t.Fatalf("RebuildPaperFTSTx #2: %v", err)
	}
	gen2 := readGen()
	if gen2 != "2" {
		t.Fatalf("after second RebuildPaperFTSTx, paper_fts_gen = %q, want %q", gen2, "2")
	}
}
