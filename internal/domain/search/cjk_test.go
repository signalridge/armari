package search_test

import (
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
)

// highlighted returns the substrings of text covered by highlights (rune offsets).
func highlighted(text string, hl [][2]int) []string {
	runes := []rune(text)
	var out []string
	for _, iv := range hl {
		out = append(out, string(runes[iv[0]:iv[1]]))
	}
	return out
}

func TestSearchChineseNotesTagsAndAnnotations(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	insertPaper(t, db, seedPaper{
		id: "p-attn", seq: 1, title: "Attention Is All You Need", addedAt: 1000,
		tags:  []string{"注意力机制", "机器翻译"},
		notes: "自注意力取代循环结构，可以并行训练；多头注意力让模型在不同子空间关注不同位置。",
	})
	insertPaper(t, db, seedPaper{
		id: "p-adam", seq: 2, title: "Adam: A Method for Stochastic Optimization", addedAt: 1001,
		tags: []string{"优化器"},
		// Annotations are folded into paper_fts.notes by domain/library.
		annotationsText: "bias-corrected estimates\n偏差修正项解决了训练初期矩估计偏向零的问题。",
	})
	insertPaper(t, db, seedPaper{
		id: "p-jp", seq: 3, title: "日本語の自然言語処理", addedAt: 1002,
		tags: []string{"자연어처리"},
	})
	insertAttachment(t, db, seedAttachment{
		id: "att-adam", paperID: "p-adam", role: "main", linkMode: model.LinkManaged,
		path: "p-adam/adam.pdf", sha256: strings.Repeat("b", 64), size: 512, state: model.StateOK,
	})
	insertAnnotation(t, db, seedAnnotation{
		id:           "ann-adam-1",
		attachmentID: "att-adam",
		pageIndex:    2,
		pageLabel:    "3",
		rects:        []model.Rect{{72, 120, 420, 140}},
		text:         "bias-corrected estimates",
		comment:      "偏差修正项解决了训练初期矩估计偏向零的问题。",
	})
	insertPaperDocBlocks(t, db, "p-adam", "att-adam", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "两个 B-rep 实体模型间的布尔操作实质上调用的是曲 面求交和成员判别这两个操作。", Spans: []docjson.Span{{Page: 1}}},
	})
	insertPaperDocBlocks(t, db, "p-jp", "att-jp", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "データベース検索と機械学習。대조학습과 트랜스포머를 비교한다.", Spans: []docjson.Span{{Page: 0}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	paperIDs := func(query string) []string {
		t.Helper()
		res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: query, DisableSemantic: true})
		if err != nil {
			t.Fatalf("SearchPapers(%q): %v", query, err)
		}
		var ids []string
		for _, h := range res.Hits {
			ids = append(ids, h.PaperID)
		}
		return ids
	}
	for _, tc := range []struct{ query, want string }{
		{"机器翻译", "p-attn"},       // tag
		{"注意力机制", "p-attn"},      // tag, full term
		{"优化器", "p-adam"},        // tag
		{"子空间 并行训练", "p-attn"},   // note, two space-separated terms
		{`"多头注意力让模型"`, "p-attn"}, // note, quoted phrase
		{"자연어처리", "p-jp"},        // Korean tag
		{"機械学習", "p-jp"},         // Japanese body text
	} {
		got := paperIDs(tc.query)
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("SearchPapers(%q) = %v, want [%s]", tc.query, got, tc.want)
		}
	}
	if got := paperIDs("不存在的词语"); len(got) != 0 {
		t.Errorf("unrelated Chinese query matched %v", got)
	}

	firstSnippet := func(query string) (string, search.Snippet, search.SnippetDetail) {
		t.Helper()
		res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: query, DisableSemantic: true})
		if err != nil {
			t.Fatalf("SearchPapers(%q): %v", query, err)
		}
		if len(res.Hits) != 1 || len(res.Hits[0].Snippets) == 0 {
			t.Fatalf("SearchPapers(%q): want 1 hit with snippet, got %+v", query, res.Hits)
		}
		return res.Hits[0].PaperID, res.Hits[0].Snippets[0], res.SnippetDetails[0][0]
	}

	pid, noteSnip, noteDet := firstSnippet("多头注意力 子空间")
	if noteDet.Kind != "note" || pid != "p-attn" {
		t.Fatalf("note hit = paper=%s detail=%+v", pid, noteDet)
	}
	if got := strings.Join(highlighted(noteSnip.Text, noteSnip.Highlights), "|"); got != "多头注意力|子空间" {
		t.Errorf("note highlights = %q, want original-text spans", got)
	}

	pid, annSnip, annDet := firstSnippet("偏差修正 矩估计")
	if annDet.Kind != "annotation" || pid != "p-adam" {
		t.Fatalf("annotation hit = paper=%s detail=%+v", pid, annDet)
	}
	if got := strings.Join(highlighted(annSnip.Text, annSnip.Highlights), "|"); got != "偏差修正|矩估计" {
		t.Errorf("annotation highlights = %q", got)
	}
	if annSnip.Locator == nil || annSnip.Locator.PageIndex != 2 || len(annSnip.Locator.Rects) != 1 {
		t.Fatalf("annotation locator = %+v, want page 2 with 1 rect", annSnip.Locator)
	}

	// A layout space inside a word must neither hide the hit nor the highlight.
	pid, spacedSnip, spacedDet := firstSnippet("曲面求交")
	if spacedDet.Kind != docjson.BlockParagraph || pid != "p-adam" {
		t.Fatalf("PDF-spaced hit = paper=%s detail=%+v", pid, spacedDet)
	}
	if got := highlighted(spacedSnip.Text, spacedSnip.Highlights); len(got) != 1 || got[0] != "曲 面求交" {
		t.Errorf("PDF-spaced highlight = %q, want the original \"曲 面求交\"", got)
	}
	if pid2, _, _ := firstSnippet(`"求交和成员判别"`); pid2 != "p-adam" {
		t.Errorf("phrase hit paper = %q, want p-adam", pid2)
	}

	// Single-character terms use the unigram index.
	if _, _, det := firstSnippet("偏"); det.Kind != "annotation" {
		t.Errorf("single-character hit detail = %+v, want annotation", det)
	}
}

func TestBuildSnippetCJKHighlightsOriginalText(t *testing.T) {
	text := strings.Repeat("无关内容。", 30) + "目标 跟踪算法使用ＬＳＴＭ门机制，相关滤波 (CF) 与 MOSSE 算法。" + strings.Repeat("无关内容。", 30)
	sn := search.BuildSnippet(text, []search.HighlightTerm{
		{Text: "目标跟踪"},                   // layout space inside the word
		{Text: "LSTM"},                   // full-width in the source
		{Text: "相关滤波 CF", Phrase: false}, // two terms
	}, 60)
	if !strings.HasPrefix(sn.Text, "…") || !strings.Contains(sn.Text, "目标 跟踪") {
		t.Fatalf("snippet must keep original text, got %q", sn.Text)
	}
	got := highlighted(sn.Text, sn.Highlights)
	for _, want := range []string{"目标 跟踪", "ＬＳＴＭ", "相关滤波"} {
		found := false
		for _, g := range got {
			found = found || g == want
		}
		if !found {
			t.Errorf("missing highlight %q in %q", want, got)
		}
	}
}

// A lone glossary term (強化学習) must reach English papers through the keyword
// leg, which cannot cross scripts on its own; multi-term queries stay literal.
func TestSearchSingleCJKTermReachesEnglishPapers(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	insertPaper(t, db, seedPaper{id: "p-rl", seq: 1, title: "Playing Atari with Deep Reinforcement Learning", addedAt: 1000})
	insertPaper(t, db, seedPaper{id: "p-adam", seq: 2, title: "Adam: A Method for Stochastic Optimization", addedAt: 1001})
	insertPaperDocBlocks(t, db, "p-rl", "att-rl", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "We apply reinforcement learning to Atari games.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperDocBlocks(t, db, "p-adam", "att-adam", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "We propose a first-order gradient-based optimizer.", Spans: []docjson.Span{{Page: 0}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ids := func(query string) []string {
		t.Helper()
		res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: query, DisableSemantic: true})
		if err != nil {
			t.Fatalf("SearchPapers(%q): %v", query, err)
		}
		var out []string
		for _, h := range res.Hits {
			out = append(out, h.PaperID)
		}
		return out
	}
	if got := ids("強化学習"); len(got) != 1 || got[0] != "p-rl" {
		t.Fatalf("強化学習 = %v, want [p-rl]", got)
	}
	if got := ids("强化学习"); len(got) != 1 || got[0] != "p-rl" {
		t.Fatalf("强化学习 = %v, want [p-rl]", got)
	}
	if got := ids("強化学習 エージェント"); len(got) != 0 {
		t.Fatalf("two-term query must stay literal, got %v", got)
	}
	if got := ids("未知の用語"); len(got) != 0 {
		t.Fatalf("unknown term must stay literal, got %v", got)
	}
}
