package ftsindex_test

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/migrations"
)

var updateGolden = flag.Bool("update", false, "update golden files")

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})

	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			t.Fatalf("exec %q: %v", pragma, err)
		}
	}

	for _, name := range []string{"0001_init.sql", "0002_paper_index.sql"} {
		ddl, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := db.Exec(string(ddl)); err != nil {
			t.Fatalf("apply migration %s: %v", name, err)
		}
	}
	return db
}

func TestIndexTextGolden(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"spec_contrastive", "对比学习"},
		{"single_han", "对"},
		{"two_han", "对比"},
		{"latin_plain", "Contrastive Learning for Tabular Data"},
		{"latin_diacritics", "Café résumé naïve Müller François"},
		{"mixed_cjk_latin", "Transformer对比学习2024"},
		{"mixed_with_spaces", "基于 Transformer 的对比学习方法 ResNet-50"},
		{"japanese_kanji_kana", "日本語の自然言語処理と機械学習"},
		{"japanese_katakana_long", "データベースとコーヒーのテスト"},
		{"japanese_iteration", "日々の研究と人々の論文"},
		{"nfkc_fullwidth_ligature", "Ｈｅｌｌｏ　对比学习（ﬁle）２０２４"},
		{"cjk_punct", "对比学习：一种自监督方法。"},
		{"korean_hangul", "대조학습과 트랜스포머"},
		{"pdf_layout_gap_zh", "两个 B-rep 实体模型的曲 面求交\n和成员判别"},
		{"pdf_layout_gap_ja", "情報の消化効率の評 価モデル"},
		{"cjk_latin_space_kept", "基于 Transformer 的方法"},
	}

	var b strings.Builder
	for _, tc := range cases {
		got := ftsindex.IndexText(tc.input)
		b.WriteString("=== ")
		b.WriteString(tc.name)
		b.WriteString(" ===\nIN:  ")
		b.WriteString(tc.input)
		b.WriteString("\nOUT: ")
		b.WriteString(got)
		b.WriteString("\n\n")
	}

	goldenPath := filepath.Join("testdata", "indextext.golden")
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
			t.Fatalf("mkdir testdata: %v", err)
		}
		if err := os.WriteFile(goldenPath, []byte(b.String()), 0o644); err != nil {
			t.Fatalf("write golden: %v", err)
		}
		return
	}

	wantBytes, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden %s (run with -update to create): %v", goldenPath, err)
	}
	if got := b.String(); got != string(wantBytes) {
		t.Fatalf("IndexText golden mismatch:\ngot:\n%s\nwant:\n%s", got, string(wantBytes))
	}
}

func TestIndexTextSpecExample(t *testing.T) {
	got := ftsindex.IndexText("对比学习")
	want := "对 比 学 习 对比 比学 学习"
	if got != want {
		t.Fatalf("IndexText(\"对比学习\") = %q, want %q", got, want)
	}
}

func TestChunkFTS_ChineseSingleMultiAndFalsePositives(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	docs := []struct {
		id   int64
		text string
	}{
		{1, "本文提出了一种用于表格数据的对比学习方法。"},
		{2, "对比和学习是两个不同的概念，不能混为一谈。"},
		{3, "自监督预训练在自然语言处理中取得了进展。"},
		{4, "学习对比实验的结果表明准确率提升显著。"},
		{5, "单字测试：学。"},
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if err := ftsindex.InsertPaperBody(ctx, tx, d.id, ftsindex.PaperBodyDoc{Body: d.text}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	search := func(terms ...ftsindex.Term) []int64 {
		t.Helper()
		m := ftsindex.MatchQuery(terms)
		if m == "" {
			return nil
		}
		rows, err := db.QueryContext(ctx,
			`SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ? ORDER BY rowid`, m)
		if err != nil {
			t.Fatalf("MATCH %q failed: %v", m, err)
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}

	assertIDs := func(name string, got, want []int64) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got ids %v, want %v", name, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: got ids %v, want %v", name, got, want)
			}
		}
	}

	// Single Han character matches every document containing that character.
	assertIDs("single_char_学", search(ftsindex.Term{Text: "学"}), []int64{1, 2, 4, 5})
	assertIDs("single_char_对", search(ftsindex.Term{Text: "对"}), []int64{1, 2, 4})

	// Multi-character Chinese word must NOT falsely match doc 2 ("对比和学习") or doc 4 ("学习对比").
	assertIDs("multi_对比学习", search(ftsindex.Term{Text: "对比学习"}), []int64{1})
	assertIDs("multi_学习对比", search(ftsindex.Term{Text: "学习对比"}), []int64{4})
	assertIDs("multi_表格数据", search(ftsindex.Term{Text: "表格数据"}), []int64{1})
	assertIDs("multi_自然语言处理", search(ftsindex.Term{Text: "自然语言处理"}), []int64{3})

	// Non-contiguous characters must NOT match as a word.
	assertIDs("nonexistent_对学", search(ftsindex.Term{Text: "对学"}), nil)
	assertIDs("nonexistent_学数", search(ftsindex.Term{Text: "学数"}), nil)
}

func TestChunkFTS_JapaneseMixedDiacriticsAndPhrases(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	docs := []struct {
		id   int64
		text string
	}{
		{1, "日本語の機械学習とデータベース検索のテスト"},
		{2, "Self-Supervised Contrastive Learning with Müller and François on Café Data"},
		{3, "基于Transformer的对比学习模型ResNet-50"},
		{4, "Learning Contrastive Representations in Ｈｅｌｌｏ Ｗｏｒｌｄ"},
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if err := ftsindex.InsertPaperBody(ctx, tx, d.id, ftsindex.PaperBodyDoc{Body: d.text}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	match := func(terms ...ftsindex.Term) []int64 {
		t.Helper()
		m := ftsindex.MatchQuery(terms)
		rows, err := db.QueryContext(ctx,
			`SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ? ORDER BY rowid`, m)
		if err != nil {
			t.Fatalf("MATCH %q failed: %v", m, err)
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		return ids
	}

	// Japanese queries (Kanji, Hiragana, Katakana with prolonged sound mark ー)
	if got := match(ftsindex.Term{Text: "機械学習"}); len(got) != 1 || got[0] != 1 {
		t.Fatalf("japanese 機械学習: got %v, want [1]", got)
	}
	if got := match(ftsindex.Term{Text: "データベース"}); len(got) != 1 || got[0] != 1 {
		t.Fatalf("japanese データベース: got %v, want [1]", got)
	}
	if got := match(ftsindex.Term{Text: "テスト"}); len(got) != 1 || got[0] != 1 {
		t.Fatalf("japanese テスト: got %v, want [1]", got)
	}
	if got := match(ftsindex.Term{Text: "の"}); len(got) != 1 || got[0] != 1 {
		t.Fatalf("japanese single kana の: got %v, want [1]", got)
	}

	// Latin with diacritics: querying without diacritics matches accented text and vice versa.
	if got := match(ftsindex.Term{Text: "muller"}); len(got) != 1 || got[0] != 2 {
		t.Fatalf("diacritics muller: got %v, want [2]", got)
	}
	if got := match(ftsindex.Term{Text: "Francois"}); len(got) != 1 || got[0] != 2 {
		t.Fatalf("diacritics Francois: got %v, want [2]", got)
	}
	if got := match(ftsindex.Term{Text: "café"}); len(got) != 1 || got[0] != 2 {
		t.Fatalf("diacritics café: got %v, want [2]", got)
	}

	// Mixed CJK + English
	if got := match(ftsindex.Term{Text: "Transformer对比学习"}); len(got) != 1 || got[0] != 3 {
		t.Fatalf("mixed Transformer对比学习: got %v, want [3]", got)
	}
	if got := match(ftsindex.Term{Text: "Transformer"}, ftsindex.Term{Text: "对比学习"}); len(got) != 1 || got[0] != 3 {
		t.Fatalf("mixed separate terms: got %v, want [3]", got)
	}

	// Phrase preserves word order: "Contrastive Learning" matches doc 2, NOT doc 4 ("Learning Contrastive")
	if got := match(ftsindex.Term{Text: "Contrastive Learning", Phrase: true}); len(got) != 1 || got[0] != 2 {
		t.Fatalf("phrase Contrastive Learning: got %v, want [2]", got)
	}
	// Non-phrase bare words match both 2 and 4
	if got := match(ftsindex.Term{Text: "Contrastive"}, ftsindex.Term{Text: "Learning"}); len(got) != 2 || got[0] != 2 || got[1] != 4 {
		t.Fatalf("bare terms Contrastive Learning: got %v, want [2 4]", got)
	}

	// NFKC fullwidth ASCII query matches fullwidth indexed text
	if got := match(ftsindex.Term{Text: "hello"}); len(got) != 1 || got[0] != 4 {
		t.Fatalf("nfkc hello: got %v, want [4]", got)
	}
}

func TestMatchQuery_InjectionSafety(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	docs := []struct {
		id   int64
		text string
	}{
		{1, `Boolean logic with AND OR NOT NEAR operators in "quoted" text`},
		{2, `Column syntax title:fake with prefix foo* and (parentheses)`},
		{3, `Plain paper without operators, contains foobar plus a"b`},
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if err := ftsindex.InsertPaperBody(ctx, tx, d.id, ftsindex.PaperBodyDoc{Body: d.text}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	injections := []struct {
		name    string
		terms   []ftsindex.Term
		wantIDs []int64
	}{
		{"fts_AND", []ftsindex.Term{{Text: "AND"}}, []int64{1, 2}},
		{"fts_OR", []ftsindex.Term{{Text: "OR"}}, []int64{1}},
		{"fts_NOT", []ftsindex.Term{{Text: "NOT"}}, []int64{1}},
		{"fts_NEAR", []ftsindex.Term{{Text: "NEAR"}}, []int64{1}},
		{"quotes_escaped", []ftsindex.Term{{Text: `"quoted"`}}, []int64{1}},
		{"internal_quote", []ftsindex.Term{{Text: `a"b`}}, []int64{3}},
		{"unclosed_quote", []ftsindex.Term{{Text: `"quoted`}}, []int64{1}},
		{"asterisk_not_wildcard", []ftsindex.Term{{Text: "foo*"}}, []int64{2}},
		{"asterisk_alone_no_prefix", []ftsindex.Term{{Text: "Plain"}, {Text: "*"}}, []int64{3}},
		{"colon_not_column_filter", []ftsindex.Term{{Text: "title:fake"}}, []int64{2}},
		{"bad_column_colon", []ftsindex.Term{{Text: "nonexistent_col:Plain"}}, nil},
		{"parens", []ftsindex.Term{{Text: "(parentheses)"}}, []int64{2}},
		{"unbalanced_parens", []ftsindex.Term{{Text: "(("}, {Text: "Plain"}}, []int64{3}},
		{"only_punctuation", []ftsindex.Term{{Text: `*** ::: () ""`}}, nil},
		{"only_negation", []ftsindex.Term{{Text: "Plain", Negated: true}}, nil},
		{"positive_and_negated", []ftsindex.Term{{Text: "operators"}, {Text: "NEAR", Negated: true}}, []int64{3}},
		{"positive_and_negated_hit", []ftsindex.Term{{Text: "operators"}, {Text: "title:fake", Negated: true}}, []int64{1, 3}},
		{"phrase_with_quotes_and_ops", []ftsindex.Term{{Text: `AND OR NOT NEAR`, Phrase: true}}, []int64{1}},
		{"phrase_order_strict", []ftsindex.Term{{Text: `OR AND`, Phrase: true}}, nil},
	}

	for _, tc := range injections {
		t.Run(tc.name, func(t *testing.T) {
			m := ftsindex.MatchQuery(tc.terms)
			if m == "" {
				if len(tc.wantIDs) != 0 {
					t.Fatalf("empty MatchQuery, want %v", tc.wantIDs)
				}
				return
			}
			rows, err := db.QueryContext(ctx,
				`SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ? ORDER BY rowid`, m)
			if err != nil {
				t.Fatalf("MATCH %q failed: %v", m, err)
			}
			defer rows.Close()
			var got []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				got = append(got, id)
			}
			if len(got) != len(tc.wantIDs) {
				t.Fatalf("MATCH %q: got %v, want %v", m, got, tc.wantIDs)
			}
			for i := range got {
				if got[i] != tc.wantIDs[i] {
					t.Fatalf("MATCH %q: got %v, want %v", m, got, tc.wantIDs)
				}
			}
		})
	}
}

func TestBM25Ranking(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Chunk 1: mentions 对比学习 once in a long paragraph
	if err := ftsindex.InsertPaperBody(ctx, tx, 1, ftsindex.PaperBodyDoc{Body: "这是一段很长的背景介绍文字，讨论了机器学习、深度学习和神经网络的历史演变，最后简单提到对比学习。"}); err != nil {
		t.Fatal(err)
	}
	// Chunk 2: mentions 对比学习 densely three times
	if err := ftsindex.InsertPaperBody(ctx, tx, 2, ftsindex.PaperBodyDoc{Body: "对比学习是核心方法。本文提出的对比学习框架显著改进了对比学习表示。"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	m := ftsindex.MatchQuery([]ftsindex.Term{{Text: "对比学习"}})
	rows, err := db.QueryContext(ctx,
		`SELECT rowid, bm25(paper_body_fts) AS score FROM paper_body_fts WHERE paper_body_fts MATCH ? ORDER BY score ASC`, m)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var ranked []int64
	var scores []float64
	for rows.Next() {
		var id int64
		var score float64
		if err := rows.Scan(&id, &score); err != nil {
			t.Fatal(err)
		}
		ranked = append(ranked, id)
		scores = append(scores, score)
	}
	if len(ranked) != 2 || ranked[0] != 2 || ranked[1] != 1 {
		t.Fatalf("unexpected bm25 ranking: ids=%v scores=%v (want [2, 1])", ranked, scores)
	}
}

func TestMaintenance_InsertReplaceDeleteAndRebuildConsistency(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Step 1: incremental maintenance on paper_body_fts and paper_fts
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaperBody(ctx, tx, 10, ftsindex.PaperBodyDoc{Body: "旧的分块内容"}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaperBody(ctx, tx, 20, ftsindex.PaperBodyDoc{Body: "待删除的分块"}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.ReplacePaperBody(ctx, tx, 10, ftsindex.PaperBodyDoc{Body: "更新后的对比学习分块"}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.DeletePaperBody(ctx, tx, 20); err != nil {
		t.Fatal(err)
	}
	// Deleting non-existent rowid should succeed without error.
	if err := ftsindex.DeletePaperBody(ctx, tx, 999); err != nil {
		t.Fatal(err)
	}

	if err := ftsindex.InsertPaper(ctx, tx, 1, ftsindex.PaperDoc{
		Title:    "SCARF: Self-Supervised Contrastive Learning",
		Creators: "Dara Bahri",
		Abstract: "tabular representation learning",
		Venue:    "ICLR",
		Tags:     "表格",
		Notes:    "好论文",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaper(ctx, tx, 2, ftsindex.PaperDoc{
		Title: "To Delete Paper",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.ReplacePaper(ctx, tx, 1, ftsindex.PaperDoc{
		Title:    "SCARF: Self-Supervised Contrastive Learning",
		Creators: "Dara Bahri",
		Abstract: "表格数据对比学习",
		Venue:    "ICLR",
		Tags:     "表格 推荐",
		Notes:    "更新后的笔记",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.DeletePaper(ctx, tx, 2); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	queryChunk := func(terms ...ftsindex.Term) []int64 {
		m := ftsindex.MatchQuery(terms)
		rows, err := db.QueryContext(ctx, `SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ? ORDER BY rowid`, m)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}

	queryPaper := func(terms ...ftsindex.Term) []int64 {
		m := ftsindex.MatchQuery(terms)
		rows, err := db.QueryContext(ctx, `SELECT rowid FROM paper_fts WHERE paper_fts MATCH ? ORDER BY rowid`, m)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}

	// Old chunk text must not match; new chunk text must match; deleted chunk must not match.
	if got := queryChunk(ftsindex.Term{Text: "旧的"}); len(got) != 0 {
		t.Fatalf("old chunk still matched: %v", got)
	}
	if got := queryChunk(ftsindex.Term{Text: "待删除"}); len(got) != 0 {
		t.Fatalf("deleted chunk still matched: %v", got)
	}
	if got := queryChunk(ftsindex.Term{Text: "对比学习"}); len(got) != 1 || got[0] != 10 {
		t.Fatalf("updated chunk mismatch: %v", got)
	}

	// Paper checks across all columns
	for _, q := range []string{"SCARF", "Bahri", "对比学习", "ICLR", "推荐", "更新后的笔记", "对"} {
		if got := queryPaper(ftsindex.Term{Text: q}); len(got) != 1 || got[0] != 1 {
			t.Fatalf("paper query %q: got %v, want [1]", q, got)
		}
	}
	if got := queryPaper(ftsindex.Term{Text: "好论文"}); len(got) != 0 {
		t.Fatalf("old paper note still matched: %v", got)
	}
	if got := queryPaper(ftsindex.Term{Text: "Delete"}); len(got) != 0 {
		t.Fatalf("deleted paper still matched: %v", got)
	}

	// Step 2: clear and rebuild, verify identical results
	tx2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.ClearPaperBodies(ctx, tx2); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.ClearPapers(ctx, tx2); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaperBody(ctx, tx2, 10, ftsindex.PaperBodyDoc{Body: "更新后的对比学习分块"}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaper(ctx, tx2, 1, ftsindex.PaperDoc{
		Title:    "SCARF: Self-Supervised Contrastive Learning",
		Creators: "Dara Bahri",
		Abstract: "表格数据对比学习",
		Venue:    "ICLR",
		Tags:     "表格 推荐",
		Notes:    "更新后的笔记",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}

	for _, q := range []string{"SCARF", "Bahri", "对比学习", "ICLR", "推荐", "更新后的笔记", "对"} {
		if got := queryPaper(ftsindex.Term{Text: q}); len(got) != 1 || got[0] != 1 {
			t.Fatalf("after rebuild paper query %q: got %v, want [1]", q, got)
		}
	}
	if got := queryChunk(ftsindex.Term{Text: "对比学习"}); len(got) != 1 || got[0] != 10 {
		t.Fatalf("after rebuild chunk mismatch: %v", got)
	}
}

func TestNilTxError(t *testing.T) {
	ctx := context.Background()
	if err := ftsindex.InsertPaperBody(ctx, nil, 1, ftsindex.PaperBodyDoc{Body: "a"}); err == nil {
		t.Fatal("expected error on nil tx")
	}
	if err := ftsindex.ReplacePaperBody(ctx, nil, 1, ftsindex.PaperBodyDoc{Body: "a"}); err == nil {
		t.Fatal("expected error on nil tx")
	}
	if err := ftsindex.DeletePaperBody(ctx, nil, 1); err == nil {
		t.Fatal("expected error on nil tx")
	}
	if err := ftsindex.ClearPaperBodies(ctx, nil); err == nil {
		t.Fatal("expected error on nil tx")
	}
	if err := ftsindex.InsertPaper(ctx, nil, 1, ftsindex.PaperDoc{}); err == nil {
		t.Fatal("expected error on nil tx")
	}
	if err := ftsindex.ReplacePaper(ctx, nil, 1, ftsindex.PaperDoc{}); err == nil {
		t.Fatal("expected error on nil tx")
	}
	if err := ftsindex.DeletePaper(ctx, nil, 1); err == nil {
		t.Fatal("expected error on nil tx")
	}
	if err := ftsindex.ClearPapers(ctx, nil); err == nil {
		t.Fatal("expected error on nil tx")
	}
}

func TestMatchExpr_BooleanTree(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	docs := []struct {
		id   int64
		text string
	}{
		{1, "对比学习在表格数据上的应用"},
		{2, "自监督学习综述"},
		{3, "对比学习综述与展望"},
	}
	for _, d := range docs {
		if err := ftsindex.InsertPaperBody(ctx, tx, d.id, ftsindex.PaperBodyDoc{Body: d.text}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// (对比学习 OR 自监督学习) AND NOT 综述 -> should match doc 1 only
	expr := ftsindex.AndExpr{
		Left: ftsindex.OrExpr{
			Left:  ftsindex.TermExpr{Term: ftsindex.Term{Text: "对比学习"}},
			Right: ftsindex.TermExpr{Term: ftsindex.Term{Text: "自监督学习"}},
		},
		Right: ftsindex.NotExpr{
			Child: ftsindex.TermExpr{Term: ftsindex.Term{Text: "综述"}},
		},
	}
	m := ftsindex.MatchExpr(expr)
	rows, err := db.QueryContext(ctx, `SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ? ORDER BY rowid`, m)
	if err != nil {
		t.Fatalf("MATCH %q: %v", m, err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("MATCH %q: got %v, want [1]", m, ids)
	}
}

func TestMixedQuotedPhraseAdjacencyAndOrder(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	docs := []struct {
		id   int64
		text string
	}{
		{1, "基于深度 GPU 的并行计算"},
		{2, "深度 elsewhere GPU 计算"},
		{3, "GPU 深度并行计算"},
		{4, "深度学习 GPU 加速"},
		{5, "深度GPU直接相连"},
		{6, "Deep 对比学习 GPU framework"},
		{7, "Deep 对比学习 elsewhere GPU framework"},
		{8, "GPU 对比学习 Deep framework"},
		{9, "GPU elsewhere 深度"},
		{10, "GPU 深度学习加速"},
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if err := ftsindex.InsertPaperBody(ctx, tx, d.id, ftsindex.PaperBodyDoc{Body: d.text}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	searchPhrase := func(phrase string) []int64 {
		t.Helper()
		m := ftsindex.MatchQuery([]ftsindex.Term{{Text: phrase, Phrase: true}})
		rows, err := db.QueryContext(ctx, `SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ? ORDER BY rowid`, m)
		if err != nil {
			t.Fatalf("MATCH %q (for %q): %v", m, phrase, err)
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		return ids
	}

	// "深度 GPU" must hit doc 1 and doc 5, and exclude doc 2 ("深度 elsewhere GPU"), doc 3 ("GPU 深度"), doc 4 ("深度学习 GPU").
	if got := searchPhrase("深度 GPU"); len(got) != 2 || got[0] != 1 || got[1] != 5 {
		t.Fatalf(`phrase "深度 GPU": got %v, want [1 5]`, got)
	}
	// "深度GPU" (no space) must match the same adjacent docs.
	if got := searchPhrase("深度GPU"); len(got) != 2 || got[0] != 1 || got[1] != 5 {
		t.Fatalf(`phrase "深度GPU": got %v, want [1 5]`, got)
	}
	// "GPU 深度" must hit doc 3 and doc 10 ("GPU 深度..."), and exclude doc 1, doc 2, doc 4 ("深度学习 GPU"), doc 5, doc 9 ("GPU elsewhere 深度").
	if got := searchPhrase("GPU 深度"); len(got) != 2 || got[0] != 3 || got[1] != 10 {
		t.Fatalf(`phrase "GPU 深度": got %v, want [3 10]`, got)
	}
	// "Deep 对比学习 GPU" must hit doc 6 only, excluding doc 7 (elsewhere) and doc 8 (reversed order).
	if got := searchPhrase("Deep 对比学习 GPU"); len(got) != 1 || got[0] != 6 {
		t.Fatalf(`phrase "Deep 对比学习 GPU": got %v, want [6]`, got)
	}
}

func TestMatchExpr_DoesNotDropOrNegation(t *testing.T) {
	expr := ftsindex.OrExpr{
		Left: ftsindex.TermExpr{Term: ftsindex.Term{Text: "alpha"}},
		Right: ftsindex.NotExpr{
			Child: ftsindex.TermExpr{Term: ftsindex.Term{Text: "beta"}},
		},
	}
	if got := ftsindex.MatchExpr(expr); got != "" {
		t.Fatalf("MatchExpr(alpha OR -beta) = %q, want empty (must not silently drop -beta)", got)
	}
	if _, err := ftsindex.TryMatchExpr(expr); !errors.Is(err, ftsindex.ErrUnsupportedMatchExpr) {
		t.Fatalf("TryMatchExpr(alpha OR -beta) err = %v, want ErrUnsupportedMatchExpr", err)
	}
	onlyNeg := ftsindex.NotExpr{Child: ftsindex.TermExpr{Term: ftsindex.Term{Text: "综述"}}}
	if _, err := ftsindex.TryMatchExpr(onlyNeg); !errors.Is(err, ftsindex.ErrUnsupportedMatchExpr) {
		t.Fatalf("TryMatchExpr(-综述) err = %v, want ErrUnsupportedMatchExpr", err)
	}
}

func TestCompileSQL_SetOperations(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	if _, err := db.Exec(`INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES ('p1', 1, 'P1', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	docs := []struct {
		id   int64
		text string
	}{
		{1, "alpha only"},
		{2, "alpha and beta"},
		{3, "beta 综述"},
		{4, "gamma only"},
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		attID := "att-" + string(rune('0'+d.id))
		if _, err := tx.Exec(`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at) VALUES (?, 'p1', 'other', 'managed', ?, 'application/pdf', 'sha', 1, 1, 1)`, attID, attID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO paper_docs(seq, attachment_id, paper_id, attachment_sha256, parser, parser_version, config_hash, status, outline_json, text_z, updated_at) VALUES (?, ?, 'p1', 'sha', 'builtin', '2.0.0', 'cfg', 'ok', '{}', X'00', 1)`, d.id, attID); err != nil {
			t.Fatal(err)
		}
		if err := ftsindex.InsertPaperBody(ctx, tx, d.id, ftsindex.PaperBodyDoc{Body: d.text}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	eval := func(expr ftsindex.Expr) []int64 {
		t.Helper()
		where, args, err := ftsindex.CompileSQL(expr, "paper_body_fts", "paper_docs.seq")
		if err != nil {
			t.Fatalf("CompileSQL: %v", err)
		}
		q := "SELECT paper_docs.seq FROM paper_docs"
		if where != "" {
			q += " WHERE " + where
		}
		q += " ORDER BY paper_docs.seq"
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			t.Fatalf("query %q: %v", q, err)
		}
		defer rows.Close()
		var got []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		return got
	}

	// Only negation: -综述 -> excludes chunk 3, returns [1, 2, 4].
	if got := eval(ftsindex.NotExpr{Child: ftsindex.TermExpr{Term: ftsindex.Term{Text: "综述"}}}); !slices.Equal(got, []int64{1, 2, 4}) {
		t.Fatalf("-综述 got %v, want [1 2 4]", got)
	}
	// alpha OR -beta -> chunk 1 (alpha), chunk 2 (alpha), chunk 4 (neither -> -beta true); excludes chunk 3 (beta without alpha).
	if got := eval(ftsindex.OrExpr{
		Left:  ftsindex.TermExpr{Term: ftsindex.Term{Text: "alpha"}},
		Right: ftsindex.NotExpr{Child: ftsindex.TermExpr{Term: ftsindex.Term{Text: "beta"}}},
	}); !slices.Equal(got, []int64{1, 2, 4}) {
		t.Fatalf("alpha OR -beta got %v, want [1 2 4]", got)
	}
	// -alpha OR beta -> chunk 2 (beta), chunk 3 (not alpha + beta), chunk 4 (not alpha); excludes chunk 1 (alpha without beta).
	if got := eval(ftsindex.OrExpr{
		Left:  ftsindex.NotExpr{Child: ftsindex.TermExpr{Term: ftsindex.Term{Text: "alpha"}}},
		Right: ftsindex.TermExpr{Term: ftsindex.Term{Text: "beta"}},
	}); !slices.Equal(got, []int64{2, 3, 4}) {
		t.Fatalf("-alpha OR beta got %v, want [2 3 4]", got)
	}
	// -alpha AND -beta -> chunk 4 only.
	if got := eval(ftsindex.AndExpr{
		Left:  ftsindex.NotExpr{Child: ftsindex.TermExpr{Term: ftsindex.Term{Text: "alpha"}}},
		Right: ftsindex.NotExpr{Child: ftsindex.TermExpr{Term: ftsindex.Term{Text: "beta"}}},
	}); !slices.Equal(got, []int64{4}) {
		t.Fatalf("-alpha AND -beta got %v, want [4]", got)
	}
}

func TestBuildNearQuery_EnglishCJKAndBooleanSkip(t *testing.T) {
	if q, ok := ftsindex.BuildNearQuery(ftsindex.TermExpr{Term: ftsindex.Term{Text: "model"}}, 150); ok || q != "" {
		t.Fatalf("single term NEAR = (%q, %v), want empty/false", q, ok)
	}
	// Minor 17: a single quoted phrase with trailing CJK must NOT split into a
	// redundant 2-operand NEAR query (requires >= 2 distinct query terms).
	if q, ok := ftsindex.BuildNearQuery(ftsindex.TermExpr{Term: ftsindex.Term{Text: "attention 机制", Phrase: true}}, 150); ok || q != "" {
		t.Fatalf("single quoted phrase with trailing CJK NEAR = (%q, %v), want empty/false", q, ok)
	}
	if q, ok := ftsindex.BuildNearQuery(ftsindex.OrExpr{
		Left:  ftsindex.TermExpr{Term: ftsindex.Term{Text: "speech"}},
		Right: ftsindex.TermExpr{Term: ftsindex.Term{Text: "vision"}},
	}, 150); ok || q != "" {
		t.Fatalf("OR NEAR = (%q, %v), want empty/false", q, ok)
	}
	if q, ok := ftsindex.BuildNearQuery(ftsindex.AndExpr{
		Left:  ftsindex.TermExpr{Term: ftsindex.Term{Text: "speech"}},
		Right: ftsindex.NotExpr{Child: ftsindex.TermExpr{Term: ftsindex.Term{Text: "music"}}},
	}, 150); ok || q != "" {
		t.Fatalf("NOT NEAR = (%q, %v), want empty/false", q, ok)
	}

	db := openTestDB(t)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaperBody(ctx, tx, 1, ftsindex.PaperBodyDoc{
		Headings: "1 Introduction",
		Body:     "We propose residual speech quantization for codec modeling. 本文研究语音识别与残差量化框架。",
	}); err != nil {
		t.Fatal(err)
	}
	filler := strings.Repeat(" padding", 200)
	if err := ftsindex.InsertPaperBody(ctx, tx, 2, ftsindex.PaperBodyDoc{
		Headings: "1 Intro",
		Body:     "speech" + filler + " quantization. 语音识别" + filler + " 量化。",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	engNear, ok := ftsindex.BuildNearQuery(ftsindex.AndExpr{
		Left:  ftsindex.TermExpr{Term: ftsindex.Term{Text: "speech"}},
		Right: ftsindex.TermExpr{Term: ftsindex.Term{Text: "quantization"}},
	}, 150)
	if !ok {
		t.Fatal("expected valid English NEAR query")
	}
	rows, err := db.QueryContext(ctx, `SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ?`, engNear)
	if err != nil {
		t.Fatalf("exec English NEAR %q: %v", engNear, err)
	}
	var gotEng []int64
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		gotEng = append(gotEng, id)
	}
	rows.Close()
	if !slices.Equal(gotEng, []int64{1}) {
		t.Fatalf("English NEAR(%q) hits = %v, want [1]", engNear, gotEng)
	}

	cjkNear, ok := ftsindex.BuildNearQuery(ftsindex.AndExpr{
		Left:  ftsindex.TermExpr{Term: ftsindex.Term{Text: "语音识别"}},
		Right: ftsindex.TermExpr{Term: ftsindex.Term{Text: "量化"}},
	}, 150)
	if !ok {
		t.Fatal("expected valid CJK NEAR query")
	}
	rows, err = db.QueryContext(ctx, `SELECT rowid FROM paper_body_fts WHERE paper_body_fts MATCH ?`, cjkNear)
	if err != nil {
		t.Fatalf("exec CJK NEAR %q: %v", cjkNear, err)
	}
	var gotCJK []int64
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		gotCJK = append(gotCJK, id)
	}
	rows.Close()
	if !slices.Equal(gotCJK, []int64{1}) {
		t.Fatalf("CJK NEAR(%q) hits = %v, want [1]", cjkNear, gotCJK)
	}
}

func TestInsertPaperBody_NoCrossBlockCJKPhantomBigrams(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Two separate headings ("摘要", "引言") and two separate paragraphs ("第一段尾", "首字第二段")
	// plus one intra-line PDF gap ("曲 面求交").
	if err := ftsindex.InsertPaperBody(ctx, tx, 1, ftsindex.PaperBodyDoc{
		Headings: "摘要\n引言",
		Body:     "第一段尾\n首字第二段\n曲 面求交",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	count := func(q string) int {
		t.Helper()
		m := ftsindex.MatchQuery([]ftsindex.Term{{Text: q}})
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_fts WHERE paper_body_fts MATCH ?`, m).Scan(&n); err != nil {
			t.Fatalf("MATCH %q (%q): %v", q, m, err)
		}
		return n
	}

	// Intra-line CJK space gap MUST still join into "曲面".
	if got := count("曲面求交"); got != 1 {
		t.Fatalf("intra-line CJK gap 曲面求交: got %d, want 1", got)
	}
	// Cross-block heading boundary ("要引") and paragraph boundary ("尾首") MUST NOT match.
	if got := count("要引"); got != 0 {
		t.Fatalf("cross-heading phantom CJK bigram 要引 matched %d rows, want 0", got)
	}
	if got := count("尾首"); got != 0 {
		t.Fatalf("cross-paragraph phantom CJK bigram 尾首 matched %d rows, want 0", got)
	}
}
