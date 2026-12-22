package query_test

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library/query"
	"github.com/signalridge/armari/migrations"
)

func TestParseAndSplit(t *testing.T) {
	cases := []struct {
		name           string
		input          string
		wantEmptyF     bool
		wantEmptyT     bool
		wantTextTerms  []string // expected leaf term values when inspecting simple queries
		wantFilterDesc string
	}{
		{
			name:       "empty",
			input:      "",
			wantEmptyF: true,
			wantEmptyT: true,
		},
		{
			name:       "whitespace_only",
			input:      "   \t\n ",
			wantEmptyF: true,
			wantEmptyT: true,
		},
		{
			name:       "spec_6_3_example",
			input:      `对比学习 tag:表格 year:>=2022 author:"Kaiming He" venue:NeurIPS rating:>=4 is:unread has:pdf`,
			wantEmptyF: false,
			wantEmptyT: false,
		},
		{
			name:       "ui_mock_example",
			input:      `对比学习 表格预训练  tag:表格 year:>=2020`,
			wantEmptyF: false,
			wantEmptyT: false,
		},
		{
			name:       "pure_filter_sha256",
			input:      `sha256:9F2C41AB`,
			wantEmptyF: false,
			wantEmptyT: true,
		},
		{
			name:       "pure_text_lowercase_or_is_word",
			input:      `contrastive or generative`,
			wantEmptyF: true,
			wantEmptyT: false,
		},
		{
			name:       "quoted_OR_is_literal",
			input:      `"OR" -survey -"user study"`,
			wantEmptyF: true,
			wantEmptyT: false,
		},
		{
			name:       "escaped_quote_in_phrase",
			input:      `"hello \"world\""`,
			wantEmptyF: true,
			wantEmptyT: false,
		},
		{
			name:       "text_and_filter_with_OR",
			input:      `对比学习 tag:表格 OR tag:预训练`,
			wantEmptyF: false,
			wantEmptyT: false,
		},
		{
			name:       "text_OR_with_filter",
			input:      `对比学习 OR "contrastive learning" year:>=2022`,
			wantEmptyF: false,
			wantEmptyT: false,
		},
		{
			name:       "negated_filter_and_text",
			input:      `-tag:综述 -is:private -survey 对比学习`,
			wantEmptyF: false,
			wantEmptyT: false,
		},
		{
			name:       "parenthesized_filter_or_and",
			input:      `(tag:表格 OR tag:预训练) year:>=2022`,
			wantEmptyF: false,
			wantEmptyT: true,
		},
		{
			name:       "parenthesized_negated_group",
			input:      `-(tag:综述 OR is:private) (对比学习 OR "contrastive learning")`,
			wantEmptyF: false,
			wantEmptyT: false,
		},
		{
			name:       "parenthesized_top_level_mixed_and_distributes",
			input:      `(tag:表格 对比学习) year:>=2022`,
			wantEmptyF: false,
			wantEmptyT: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := query.Parse(tc.input)
			if err != nil {
				t.Fatalf("Parse(%q) unexpected error: %v", tc.input, err)
			}
			f, txt, err := query.Split(ast)
			if err != nil {
				t.Fatalf("Split(%q) unexpected error: %v", tc.input, err)
			}
			if f.Empty() != tc.wantEmptyF {
				t.Fatalf("Filter.Empty() = %v, want %v", f.Empty(), tc.wantEmptyF)
			}
			if txt.Empty() != tc.wantEmptyT {
				t.Fatalf("Text.Empty() = %v, want %v", txt.Empty(), tc.wantEmptyT)
			}
			if _, _, err := query.CompileFilter(f); err != nil {
				t.Fatalf("CompileFilter unexpected error: %v", err)
			}
		})
	}
}

func TestParse_ErrorsWithChineseAndPosition(t *testing.T) {
	cases := []struct {
		name        string
		input       string
		wantPos     int
		wantSubstr  string
		splitErrors bool // error occurs in Split rather than Parse
	}{
		{"unclosed_paren", "(tag:a OR tag:b", 1, "括号未闭合", false},
		{"unclosed_nested_paren", "((tag:a)", 1, "括号未闭合", false},
		{"unmatched_rparen", "tag:a)", 6, "多余的右括号", false},
		{"leading_rparen", ")", 1, "多余的右括号", false},
		{"empty_parens", "()", 1, "空括号分组", false},
		{"empty_negated_parens", "-()", 2, "空括号分组", false},
		{"dangling_or_before_rparen", "(tag:a OR)", 8, "缺少右侧", false},
		{"leading_or_after_lparen", "(OR tag:a)", 2, "缺少左侧", false},
		{"dangling_minus_before_rparen", "(tag:a -)", 8, "缺少检索词", false},
		{"field_value_starts_with_lparen", "tag:(a OR b)", 5, "不能以括号开头", false},
		{"mixed_inside_negated_group", "-(tag:a 对比学习)", 3, "混用", true},
		{"mixed_inside_grouped_or", "(tag:a 对比学习) OR tag:b", 2, "混用", true},
		{"unclosed_quote", `"对比学习`, 1, "引号未闭合", false},
		{"unclosed_field_quote", `author:"Kaiming He`, 8, "引号未闭合", false},
		{"empty_phrase", `""`, 1, "不能为空", false},
		{"empty_field_quoted", `tag:""`, 5, "不能为空", false},
		{"space_after_colon", `tag: 表格`, 4, "缺少值", false},
		{"eof_after_colon", `year:`, 5, "缺少值", false},
		{"missing_field_name", `:value`, 1, "缺少字段名", false},
		{"unknown_field_abstract", `abstract:attention`, 1, "不支持的过滤字段", false},
		{"unknown_field_doi", `doi:10.1234`, 1, "不支持的过滤字段", false},
		{"op_on_tag", `tag:>=foo`, 5, "不支持比较运算符", false},
		{"op_on_is", `is:=unread`, 4, "不支持比较运算符", false},
		{"op_missing_value", `year:>=`, 6, "缺少值", false},
		{"op_before_quote", `year:>="2022"`, 8, "不支持引号值", false},
		{"year_non_int", `year:abc`, 6, "非负整数", false},
		{"year_negative", `year:-2022`, 6, "非负整数", false},
		{"rating_non_int", `rating:high`, 8, "整数", false},
		{"rating_too_high", `rating:6`, 8, "0 到 5", false},
		{"rating_negative", `rating:-1`, 8, "0 到 5", false},
		{"invalid_is", `is:archived`, 4, "不支持的 is 状态", false},
		{"invalid_has", `has:video`, 5, "不支持的 has 条件", false},
		{"invalid_type", `type:blog`, 6, "不支持的文献类型", false},
		{"sha256_too_short", `sha256:9f2c41a`, 8, "8 位", false},
		{"sha256_non_hex", `sha256:9f2c41gz`, 8, "十六进制", false},
		{"sha256_too_long", `sha256:` + strings.Repeat("a", 65), 8, "64 位", false},
		{"dangling_minus", `对比学习 -`, 6, "缺少检索词", false},
		{"double_minus", `--tag:a`, 1, "连续", false},
		{"minus_before_OR", `-OR`, 2, "不能是运算符 OR", false},
		{"leading_OR", `OR tag:a`, 1, "缺少左侧", false},
		{"trailing_OR", `tag:a OR`, 7, "缺少右侧", false},
		{"consecutive_OR", `tag:a OR OR tag:b`, 10, "连续使用运算符 OR", false},
		{"quote_followed_by_word", `"foo"bar`, 6, "空格", false},
		{"mixed_OR_in_split", `对比学习 OR tag:表格`, 6, "混用", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := query.Parse(tc.input)
			if tc.splitErrors {
				if err != nil {
					t.Fatalf("expected Parse to succeed, got %v", err)
				}
				_, _, err = query.Split(ast)
			}
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tc.input)
			}
			var synErr *query.SyntaxError
			if !errors.As(err, &synErr) {
				t.Fatalf("expected *query.SyntaxError, got %T: %v", err, err)
			}
			if synErr.Pos != tc.wantPos {
				t.Fatalf("pos = %d, want %d (err: %v)", synErr.Pos, tc.wantPos, err)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestParse_SpecASTDetails(t *testing.T) {
	input := `对比学习 tag:表格 year:>=2022 author:"Kaiming He" venue:NeurIPS rating:>=4 is:unread has:pdf`
	ast, err := query.Parse(input)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	f, txt, err := query.Split(ast)
	if err != nil {
		t.Fatalf("Split failed: %v", err)
	}
	term, ok := txt.Expr.(query.TermExpr)
	if !ok || term.Value != "对比学习" || term.Phrase {
		t.Fatalf("unexpected text expr: %#v", txt.Expr)
	}

	// Flatten filter AndExprs
	var fields []query.FieldExpr
	var walk func(query.Expr)
	walk = func(e query.Expr) {
		switch n := e.(type) {
		case query.AndExpr:
			walk(n.Left)
			walk(n.Right)
		case query.FieldExpr:
			fields = append(fields, n)
		default:
			t.Fatalf("unexpected filter node: %#v", e)
		}
	}
	walk(f.Expr)

	if len(fields) != 7 {
		t.Fatalf("got %d filter fields, want 7", len(fields))
	}
	if fields[0].Field != query.FieldTag || fields[0].Value != "表格" {
		t.Fatalf("field[0] = %#v", fields[0])
	}
	if fields[1].Field != query.FieldYear || fields[1].Op != query.OpGe || fields[1].IntVal != 2022 {
		t.Fatalf("field[1] = %#v", fields[1])
	}
	if fields[2].Field != query.FieldAuthor || fields[2].Value != "Kaiming He" {
		t.Fatalf("field[2] = %#v", fields[2])
	}
	if fields[3].Field != query.FieldVenue || fields[3].Value != "NeurIPS" {
		t.Fatalf("field[3] = %#v", fields[3])
	}
	if fields[4].Field != query.FieldRating || fields[4].Op != query.OpGe || fields[4].IntVal != 4 {
		t.Fatalf("field[4] = %#v", fields[4])
	}
	if fields[5].Field != query.FieldIs || fields[5].Value != "unread" {
		t.Fatalf("field[5] = %#v", fields[5])
	}
	if fields[6].Field != query.FieldHas || fields[6].Value != "pdf" {
		t.Fatalf("field[6] = %#v", fields[6])
	}
}

func openQueryTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "query.db")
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
			t.Fatalf("pragma %q: %v", pragma, err)
		}
	}
	ddl, err := fs.ReadFile(migrations.FS, "0001_init.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := db.Exec(string(ddl)); err != nil {
		t.Fatalf("apply migration: %v", err)
	}
	seedTestLibrary(t, db)
	return db
}

func seedTestLibrary(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	// Papers:
	// p1: NeurIPS 2022, rating 5, unread, flagged=1, private=0, status=ok, type=conference, has abstract, doi, pdf, note, tag=表格, collection=Tabular
	// p2: ICLR 2020, rating 3, reading, flagged=0, private=1, status=ok, type=conference, has arxiv, pdf, tag=综述, collection=Tabular
	// p3: arXiv 2023, rating 4, read, flagged=0, private=0, status=needs_review, type=preprint, no pdf (supplement non-pdf only), tag=表格, collection=LLM
	// p4: year NULL, rating 0, unread, flagged=0, private=0, status=draft, type=article, no abstract, no pdf
	mustExec(`INSERT INTO papers(id, seq, status, type, title, abstract, year, venue, venue_short, doi, arxiv_id, rating, flagged, private, read_status, added_at, updated_at)
		VALUES ('p1', 1, 'ok', 'conference', 'Contrastive Tabular Learning', '对比学习方法研究', 2022, 'Advances in Neural Information Processing Systems', 'NeurIPS', '10.1000/p1', NULL, 5, 1, 0, 'unread', 1000, 1000)`)
	mustExec(`INSERT INTO papers(id, seq, status, type, title, abstract, year, venue, venue_short, doi, arxiv_id, rating, flagged, private, read_status, added_at, updated_at)
		VALUES ('p2', 2, 'ok', 'conference', 'A Survey on Self-Supervised Learning', '自监督学习综述', 2020, 'ICLR', '', NULL, '2001.00001', 3, 0, 1, 'reading', 2000, 2000)`)
	mustExec(`INSERT INTO papers(id, seq, status, type, title, abstract, year, venue, venue_short, doi, arxiv_id, rating, flagged, private, read_status, added_at, updated_at)
		VALUES ('p3', 3, 'needs_review', 'preprint', 'Deep Tabular Pretraining', '表格预训练研究', 2023, 'arXiv', 'arXiv', NULL, '2301.00002', 4, 0, 0, 'read', 3000, 3000)`)
	mustExec(`INSERT INTO papers(id, seq, status, type, title, abstract, year, venue, venue_short, doi, arxiv_id, rating, flagged, private, read_status, added_at, updated_at)
		VALUES ('p4', 4, 'draft', 'article', 'Draft Paper Without Year', '', NULL, '', '', NULL, NULL, 0, 0, 0, 'unread', 4000, 4000)`)

	mustExec(`UPDATE papers SET extra = '{"retraction":{"status":"retracted"}}' WHERE id = 'p2'`)
	mustExec(`UPDATE papers SET extra = '{"retraction":{"status":"concern"}}' WHERE id = 'p3'`)

	// Creators
	mustExec(`INSERT INTO creators(id, family, given, literal) VALUES ('c1', 'He', 'Kaiming', NULL)`)
	mustExec(`INSERT INTO creators(id, family, given, literal) VALUES ('c2', '何', '恺明', NULL)`)
	mustExec(`INSERT INTO creators(id, family, given, literal) VALUES ('c3', '', '', 'OpenAI')`)
	mustExec(`INSERT INTO creators(id, family, given, literal) VALUES ('c4', 'Editor', 'Jane', NULL)`)

	mustExec(`INSERT INTO paper_creators(paper_id, creator_id, role, position) VALUES ('p1', 'c1', 'author', 0)`)
	mustExec(`INSERT INTO paper_creators(paper_id, creator_id, role, position) VALUES ('p2', 'c2', 'author', 0)`)
	mustExec(`INSERT INTO paper_creators(paper_id, creator_id, role, position) VALUES ('p3', 'c3', 'author', 0)`)
	mustExec(`INSERT INTO paper_creators(paper_id, creator_id, role, position) VALUES ('p3', 'c4', 'editor', 0)`)

	// Tags
	mustExec(`INSERT INTO tags(id, name) VALUES ('t1', '表格')`)
	mustExec(`INSERT INTO tags(id, name) VALUES ('t2', '综述')`)
	mustExec(`INSERT INTO tags(id, name) VALUES ('t3', 'NLP')`)
	mustExec(`INSERT INTO paper_tags(paper_id, tag_id) VALUES ('p1', 't1')`)
	mustExec(`INSERT INTO paper_tags(paper_id, tag_id) VALUES ('p2', 't2')`)
	mustExec(`INSERT INTO paper_tags(paper_id, tag_id) VALUES ('p3', 't1')`)
	mustExec(`INSERT INTO paper_tags(paper_id, tag_id) VALUES ('p3', 't3')`)

	// Collections
	mustExec(`INSERT INTO collections(id, name, position) VALUES ('col-tab', 'Tabular', 0)`)
	mustExec(`INSERT INTO collections(id, name, position) VALUES ('col-llm', 'LLM', 1)`)
	mustExec(`INSERT INTO collection_papers(collection_id, paper_id) VALUES ('col-tab', 'p1')`)
	mustExec(`INSERT INTO collection_papers(collection_id, paper_id) VALUES ('col-tab', 'p2')`)
	mustExec(`INSERT INTO collection_papers(collection_id, paper_id) VALUES ('col-llm', 'p3')`)

	// Attachments
	mustExec(`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES ('a1', 'p1', 'main', 'managed', 'p1/a.pdf', 'application/pdf', '9f2c41ab0000111122223333444455556666777788889999aaaabbbbccccdddd', 100, 100, 'ok', 1000)`)
	mustExec(`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES ('a2', 'p2', 'main', 'managed', 'p2/b.pdf', 'application/pdf', '9f2c41acffffffff0000111122223333444455556666777788889999aaaabbbb', 200, 200, 'missing', 2000)`)
	mustExec(`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES ('a3', 'p3', 'supplement', 'managed', 'p3/data.csv', 'text/csv', 'deadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678', 50, 300, 'ok', 3000)`)

	// Notes
	mustExec(`INSERT INTO notes(id, paper_id, body_md, created_at, updated_at) VALUES ('n1', 'p1', '很好的对比学习基线', 1000, 1000)`)

	// FTS entries
	if err := ftsindex.InsertPaper(ctx, tx, 1, ftsindex.PaperDoc{
		Title:    "Contrastive Tabular Learning",
		Creators: "Kaiming He",
		Abstract: "对比学习方法研究",
		Venue:    "NeurIPS",
		Tags:     "表格",
		Notes:    "很好的对比学习基线",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaper(ctx, tx, 2, ftsindex.PaperDoc{
		Title:    "A Survey on Self-Supervised Learning",
		Creators: "何恺明",
		Abstract: "自监督学习综述",
		Venue:    "ICLR",
		Tags:     "综述",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaper(ctx, tx, 3, ftsindex.PaperDoc{
		Title:    "Deep Tabular Pretraining",
		Creators: "OpenAI",
		Abstract: "表格预训练研究",
		Venue:    "arXiv",
		Tags:     "表格 NLP",
	}); err != nil {
		t.Fatal(err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestCompileFilter_RealSQLite(t *testing.T) {
	db := openQueryTestDB(t)
	ctx := context.Background()

	cases := []struct {
		name    string
		query   string
		wantIDs []string
	}{
		{"empty", "", []string{"p1", "p2", "p3", "p4"}},
		{"spec_6_3_with_text", `对比学习 tag:表格 year:>=2022 author:"Kaiming He" venue:NeurIPS rating:>=4 is:unread has:pdf`, []string{"p1"}},
		{"tag_cjk", "tag:表格", []string{"p1", "p3"}},
		{"tag_case_insensitive", "tag:nlp", []string{"p3"}},
		{"year_eq_default", "year:2022", []string{"p1"}},
		{"year_eq_explicit", "year:=2020", []string{"p2"}},
		{"year_gt", "year:>2022", []string{"p3"}},
		{"year_le", "year:<=2022", []string{"p1", "p2"}},
		{"year_negated_includes_null", "-year:>=2022", []string{"p2", "p4"}},
		{"author_full_name", `author:"Kaiming He"`, []string{"p1"}},
		{"author_family_only", `author:He`, []string{"p1"}},
		{"author_chinese_combined", `author:何恺明`, []string{"p2"}},
		{"author_literal_org", `author:OpenAI`, []string{"p3"}},
		{"author_excludes_editor_role", `author:Editor`, nil},
		{"venue_short", `venue:neurips`, []string{"p1"}},
		{"venue_full", `venue:"Advances in Neural Information Processing Systems"`, []string{"p1"}},
		{"rating_ge", `rating:>=4`, []string{"p1", "p3"}},
		{"rating_lt", `rating:<4`, []string{"p2", "p4"}},
		{"rating_eq", `rating:0`, []string{"p4"}},
		{"is_unread", `is:unread`, []string{"p1", "p4"}},
		{"is_reading", `is:reading`, []string{"p2"}},
		{"is_read", `is:read`, []string{"p3"}},
		{"is_flagged", `is:flagged`, []string{"p1"}},
		{"is_private", `is:private`, []string{"p2"}},
		{"is_draft", `is:draft`, []string{"p4"}},
		{"is_needs_review", `is:needs_review`, []string{"p3"}},
		{"is_retracted", `is:retracted`, []string{"p2"}},
		{"is_concern", `is:concern`, []string{"p3"}},
		{"not_retracted", `-is:retracted`, []string{"p1", "p3", "p4"}},
		{"is_ok", `is:ok`, []string{"p1", "p2"}},
		{"has_pdf_includes_missing_state", `has:pdf`, []string{"p1", "p2"}},
		{"has_attachment", `has:attachment`, []string{"p1", "p2", "p3"}},
		{"has_note", `has:note`, []string{"p1"}},
		{"has_abstract", `has:abstract`, []string{"p1", "p2", "p3"}},
		{"has_doi", `has:doi`, []string{"p1"}},
		{"has_arxiv", `has:arxiv`, []string{"p2", "p3"}},
		{"type_conference", `type:conference`, []string{"p1", "p2"}},
		{"type_preprint", `type:preprint`, []string{"p3"}},
		{"collection_by_name", `collection:tabular`, []string{"p1", "p2"}},
		{"collection_by_id", `collection:col-llm`, []string{"p3"}},
		{"sha256_8_prefix", `sha256:9f2c41ab`, []string{"p1"}},
		{"sha256_8_prefix_upper", `sha256:9F2C41AC`, []string{"p2"}},
		{"sha256_full_64", `sha256:deadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678`, []string{"p3"}},
		{"sha256_no_match", `sha256:9f2c41ad`, nil},
		{"OR_tags", `tag:综述 OR tag:NLP`, []string{"p2", "p3"}},
		{"negated_tag_and_has_pdf", `-tag:综述 has:pdf`, []string{"p1"}},
		{"negated_private", `-is:private`, []string{"p1", "p3", "p4"}},
		{"sql_injection_tag", `tag:"'; DROP TABLE papers; --"`, nil},
		{"sql_injection_author", `author:"' OR '1'='1"`, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := query.Parse(tc.query)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.query, err)
			}
			filter, _, err := query.Split(ast)
			if err != nil {
				t.Fatalf("Split(%q): %v", tc.query, err)
			}
			where, args, err := query.CompileFilter(filter)
			if err != nil {
				t.Fatalf("CompileFilter(%q): %v", tc.query, err)
			}
			sqlStr := "SELECT papers.id FROM papers"
			if where != "" {
				sqlStr += " WHERE " + where
			}
			sqlStr += " ORDER BY papers.id"

			rows, err := db.QueryContext(ctx, sqlStr, args...)
			if err != nil {
				t.Fatalf("SQL %q args=%v failed: %v", sqlStr, args, err)
			}
			defer rows.Close()

			var got []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				got = append(got, id)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.wantIDs) {
				t.Fatalf("query %q: got %v, want %v (sql=%s)", tc.query, got, tc.wantIDs, sqlStr)
			}
		})
	}
}

func TestEndToEnd_SplitFilterAndFTS5(t *testing.T) {
	db := openQueryTestDB(t)
	ctx := context.Background()

	// Both p1 and p3 have tag:表格, only p1 mentions 对比学习.
	ast, err := query.Parse(`对比学习 tag:表格`)
	if err != nil {
		t.Fatal(err)
	}
	filter, text, err := query.Split(ast)
	if err != nil {
		t.Fatal(err)
	}
	where, args, err := query.CompileFilter(filter)
	if err != nil {
		t.Fatal(err)
	}
	match := ftsindex.MatchExpr(query.ToFTSExpr(text.Expr))

	sqlStr := `SELECT papers.id FROM papers
		JOIN paper_fts ON paper_fts.rowid = papers.seq
		WHERE (` + where + `) AND paper_fts MATCH ?
		ORDER BY bm25(paper_fts)`
	args = append(args, match)

	rows, err := db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if !slices.Equal(ids, []string{"p1"}) {
		t.Fatalf("got %v, want [p1]", ids)
	}
}

func TestCompileFilter_ManualInvalidInputs(t *testing.T) {
	if _, _, err := query.CompileFilter(query.Filter{Expr: query.TermExpr{Value: "x"}}); err == nil {
		t.Fatal("expected error when filter contains TermExpr")
	}
	if _, _, err := query.CompileFilter(query.Filter{Expr: query.FieldExpr{Field: query.FieldSHA256, Value: "short"}}); err == nil {
		t.Fatal("expected error for short sha256 in CompileFilter")
	}
	if _, _, err := query.CompileFilter(query.Filter{Expr: query.FieldExpr{Field: query.FieldRating, IntVal: 9}}); err == nil {
		t.Fatal("expected error for out-of-range rating in CompileFilter")
	}
}

func TestEndToEnd_NegationOnlyOrExclusionAndMixedPhrase(t *testing.T) {
	db := openQueryTestDB(t)
	ctx := context.Background()

	// Add two extra papers to test mixed-language quoted phrases end-to-end.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, status, type, title, abstract, added_at, updated_at)
		VALUES ('p5', 5, 'ok', 'article', '深度 GPU 加速计算', '深度GPU框架', 5000, 5000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, status, type, title, abstract, added_at, updated_at)
		VALUES ('p6', 6, 'ok', 'article', '深度 elsewhere GPU', 'GPU 深度', 6000, 6000)`); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaper(ctx, tx, 5, ftsindex.PaperDoc{Title: "深度 GPU 加速计算", Abstract: "深度GPU框架"}); err != nil {
		t.Fatal(err)
	}
	if err := ftsindex.InsertPaper(ctx, tx, 6, ftsindex.PaperDoc{Title: "深度 elsewhere GPU", Abstract: "GPU 深度"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		input   string
		wantIDs []string
	}{
		// Standalone negation must exclude p2 (which has 综述), not return empty MATCH.
		{"only_negation", `-综述`, []string{"p1", "p3", "p4", "p5", "p6"}},
		// Filter + standalone negation.
		{"filter_plus_only_negation", `collection:Tabular -综述`, []string{"p1"}},
		// OR with negation: Contrastive (p1) OR -综述 (p1, p3, p4, p5, p6) -> excludes p2.
		{"or_with_negation", `Contrastive OR -综述`, []string{"p1", "p3", "p4", "p5", "p6"}},
		// Mixed CJK+Latin quoted phrase preserves order and adjacency (hits p5, excludes p6).
		{"mixed_cjk_latin_phrase", `"深度 GPU"`, []string{"p5"}},
		{"mixed_cjk_latin_nospace_phrase", `"深度GPU"`, []string{"p5"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := query.Parse(tc.input)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.input, err)
			}
			filter, text, err := query.Split(ast)
			if err != nil {
				t.Fatalf("Split(%q): %v", tc.input, err)
			}
			var clauses []string
			var args []any
			if !filter.Empty() {
				w, a, err := query.CompileFilter(filter)
				if err != nil {
					t.Fatalf("CompileFilter: %v", err)
				}
				clauses = append(clauses, "("+w+")")
				args = append(args, a...)
			}
			if !text.Empty() {
				w, a, err := ftsindex.CompileSQL(query.ToFTSExpr(text.Expr), "paper_fts", "papers.seq")
				if err != nil {
					t.Fatalf("CompileSQL: %v", err)
				}
				if w != "" {
					clauses = append(clauses, "("+w+")")
					args = append(args, a...)
				}
			}

			sqlStr := "SELECT papers.id FROM papers"
			if len(clauses) > 0 {
				sqlStr += " WHERE " + strings.Join(clauses, " AND ")
			}
			sqlStr += " ORDER BY papers.id"

			rows, err := db.QueryContext(ctx, sqlStr, args...)
			if err != nil {
				t.Fatalf("SQL %q failed: %v", sqlStr, err)
			}
			defer rows.Close()
			var got []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				got = append(got, id)
			}
			if !slices.Equal(got, tc.wantIDs) {
				t.Fatalf("query %q: got %v, want %v", tc.input, got, tc.wantIDs)
			}
		})
	}
}

func TestParenthesizedGrouping_ASTAndSQLAndFTSTranslation(t *testing.T) {
	// 1. AST precedence check: "(a b) OR c" differs from "a b OR c".
	astGrouped, err := query.Parse(`(alpha beta) OR gamma`)
	if err != nil {
		t.Fatalf("Parse grouped: %v", err)
	}
	orNode, ok := astGrouped.(query.OrExpr)
	if !ok {
		t.Fatalf("expected top-level OrExpr for '(alpha beta) OR gamma', got %#v", astGrouped)
	}
	if _, ok := orNode.Left.(query.AndExpr); !ok {
		t.Fatalf("expected Left to be AndExpr, got %#v", orNode.Left)
	}

	astUngrouped, err := query.Parse(`alpha beta OR gamma`)
	if err != nil {
		t.Fatalf("Parse ungrouped: %v", err)
	}
	andNode, ok := astUngrouped.(query.AndExpr)
	if !ok {
		t.Fatalf("expected top-level AndExpr for 'alpha beta OR gamma', got %#v", astUngrouped)
	}
	if _, ok := andNode.Right.(query.OrExpr); !ok {
		t.Fatalf("expected Right to be OrExpr, got %#v", andNode.Right)
	}

	// 2. Real SQLite end-to-end execution of parenthesized SQL filters AND FTS5 MATCH / CompileSQL.
	db := openQueryTestDB(t)
	ctx := context.Background()

	cases := []struct {
		name            string
		input           string
		wantIDs         []string
		expectFTSSingle bool // true when TryMatchExpr succeeds as a single FTS5 MATCH query
	}{
		// Metadata filter grouping (matches seedTestLibrary):
		// p1: tag=表格, year=2022, venue=NeurIPS, rating=5, private=0
		// p2: tag=综述, year=2020, venue=ICLR, rating=3, private=1
		// p3: tag=表格+NLP, year=2023, venue=arXiv, rating=4, private=0
		// p4: draft, year=NULL, rating=0, private=0
		{
			name:    "filter_and_inside_or",
			input:   `(tag:表格 year:>=2023) OR venue:ICLR`,
			wantIDs: []string{"p2", "p3"},
		},
		{
			name:    "filter_nested_parens_and_negation",
			input:   `-(venue:arXiv OR is:private) (tag:表格 OR is:draft)`,
			wantIDs: []string{"p1", "p4"},
		},
		{
			name:    "filter_quoted_author_inside_parens",
			input:   `(author:"Kaiming He" OR venue:ICLR) -is:private`,
			wantIDs: []string{"p1"},
		},
		// Full-text grouping translated to single FTS5 MATCH:
		{
			name:            "fts_grouped_and_or",
			input:           `(Contrastive Tabular) OR (Survey Learning)`,
			wantIDs:         []string{"p1", "p2"},
			expectFTSSingle: true,
		},
		{
			name:            "fts_grouped_or_with_exclusion",
			input:           `(对比学习 OR 综述) -Survey`,
			wantIDs:         []string{"p1"},
			expectFTSSingle: true,
		},
		{
			name:            "fts_positive_excluding_grouped_or",
			input:           `Tabular -(Contrastive OR Survey)`,
			wantIDs:         []string{"p3"},
			expectFTSSingle: true,
		},
		// Complex negated full-text grouping translated via ftsindex.CompileSQL:
		{
			name:    "fts_negated_grouped_or",
			input:   `-(Contrastive OR 综述)`,
			wantIDs: []string{"p3", "p4"},
		},
		{
			name:    "fts_negated_grouped_and",
			input:   `-(Tabular Contrastive)`,
			wantIDs: []string{"p2", "p3", "p4"},
		},
		// Combined parenthesized metadata filter + parenthesized full-text:
		{
			name:            "combined_grouped_filter_and_grouped_text",
			input:           `(year:>=2022 -is:private) (对比学习 OR Pretraining)`,
			wantIDs:         []string{"p1", "p3"},
			expectFTSSingle: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := query.Parse(tc.input)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.input, err)
			}
			filter, text, err := query.Split(ast)
			if err != nil {
				t.Fatalf("Split(%q): %v", tc.input, err)
			}

			var clauses []string
			var args []any
			var joinSQL string

			if !filter.Empty() {
				w, a, err := query.CompileFilter(filter)
				if err != nil {
					t.Fatalf("CompileFilter(%q): %v", tc.input, err)
				}
				clauses = append(clauses, "("+w+")")
				args = append(args, a...)
			}
			if !text.Empty() {
				ftsExpr := query.ToFTSExpr(text.Expr)
				matchStr, matchErr := ftsindex.TryMatchExpr(ftsExpr)
				if tc.expectFTSSingle && (matchErr != nil || matchStr == "") {
					t.Fatalf("expected single FTS5 MATCH expr for %q, got match=%q err=%v", tc.input, matchStr, matchErr)
				}
				if matchErr == nil && matchStr != "" {
					joinSQL = "JOIN paper_fts ON paper_fts.rowid = papers.seq"
					clauses = append(clauses, "paper_fts MATCH ?")
					args = append(args, matchStr)
				} else {
					w, a, err := ftsindex.CompileSQL(ftsExpr, "paper_fts", "papers.seq")
					if err != nil {
						t.Fatalf("CompileSQL(%q): %v", tc.input, err)
					}
					clauses = append(clauses, "("+w+")")
					args = append(args, a...)
				}
			}

			sqlStr := "SELECT papers.id FROM papers " + joinSQL
			if len(clauses) > 0 {
				sqlStr += " WHERE " + strings.Join(clauses, " AND ")
			}
			sqlStr += " ORDER BY papers.id"

			rows, err := db.QueryContext(ctx, sqlStr, args...)
			if err != nil {
				t.Fatalf("SQL %q (args=%v) failed: %v", sqlStr, args, err)
			}
			defer rows.Close()
			var got []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				got = append(got, id)
			}
			if !slices.Equal(got, tc.wantIDs) {
				t.Fatalf("query %q: got %v, want %v (sql=%s args=%v)", tc.input, got, tc.wantIDs, sqlStr, args)
			}
		})
	}
}

func TestEndToEnd_OriginFilter(t *testing.T) {
	db := openQueryTestDB(t)
	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, status, type, title, origin, added_at, updated_at)
		VALUES
		('p-mcp-bare', 10, 'ok', 'article', 'MCP Bare Paper', 'mcp', 5000, 5000),
		('p-mcp-client', 11, 'ok', 'article', 'MCP Client Paper', 'mcp:claude-code', 6000, 6000),
		('p-http', 12, 'ok', 'article', 'HTTP Paper', 'http:alice', 7000, 7000)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if _, err := query.Parse("origin:>=mcp"); err == nil {
		t.Fatal("expected comparison operator error on origin field")
	}
	if _, _, err := query.CompileFilter(query.Filter{Expr: query.FieldExpr{Field: query.FieldOrigin, Value: "   "}}); err == nil {
		t.Fatal("expected error for empty origin value")
	}

	cases := []struct {
		name    string
		input   string
		wantIDs []string
	}{
		{"origin_mcp_matches_bare_and_prefixed", "origin:mcp", []string{"p-mcp-bare", "p-mcp-client"}},
		{"origin_mcp_client_exact", `origin:"mcp:claude-code"`, []string{"p-mcp-client"}},
		{"origin_http_exact", `origin:"http:alice"`, []string{"p-http"}},
		{"origin_user_excludes_non_user", "origin:user", []string{"p1", "p2", "p3", "p4"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := query.Parse(tc.input)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.input, err)
			}
			filter, text, err := query.Split(ast)
			if err != nil || !text.Empty() {
				t.Fatalf("Split(%q): err=%v textEmpty=%v", tc.input, err, text.Empty())
			}
			w, args, err := query.CompileFilter(filter)
			if err != nil {
				t.Fatalf("CompileFilter(%q): %v", tc.input, err)
			}
			rows, err := db.QueryContext(ctx, "SELECT id FROM papers WHERE "+w+" ORDER BY id", args...)
			if err != nil {
				t.Fatalf("query %q: %v", w, err)
			}
			defer rows.Close()
			var got []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				got = append(got, id)
			}
			if !slices.Equal(got, tc.wantIDs) {
				t.Fatalf("query %q: got %v, want %v", tc.input, got, tc.wantIDs)
			}
		})
	}
}

func TestEndToEnd_LibraryStateFilters(t *testing.T) {
	db := openQueryTestDB(t)
	ctx := context.Background()
	now := time.Now()
	may := time.Date(2020, 5, 10, 12, 0, 0, 0, time.Local).UnixMilli()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM papers`, nil},
		{`INSERT INTO papers(id, seq, title, citation_key, added_at, updated_at) VALUES
			('new', 1, 'Attention 100% Explained', 'Vaswani2017', ?, 1),
			('old', 2, 'Graph Networks', NULL, ?, 1)`, []any{now.Add(-48 * time.Hour).UnixMilli(), may}},
		{`INSERT INTO collections(id, name, position) VALUES ('c1', 'Inbox', 0)`, nil},
		{`INSERT INTO collection_papers(collection_id, paper_id) VALUES ('c1', 'old')`, nil},
		{`INSERT INTO tags(id, name) VALUES ('t-state', 'state')`, nil},
		{`INSERT INTO paper_tags(paper_id, tag_id) VALUES ('old', 't-state')`, nil},
		{`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at)
			VALUES ('att-state', 'new', 'main', 'managed', 'x.pdf', 'application/pdf', 'feed', 1, 1, 1)`, nil},
		{`INSERT INTO annotations(id, attachment_id, type, page_index, rects, sort_index, created_at, updated_at)
			VALUES ('ann-state', 'att-state', 'highlight', 0, '[]', '0', 1, 1)`, nil},
	} {
		if _, err := db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("%s: %v", stmt.sql, err)
		}
	}
	for input, want := range map[string]string{
		"added:7d":             "new",
		"-added:7d":            "old",
		"added:2020":           "old",
		"added:2020-05":        "old",
		"added:2020-05-10":     "old",
		"added:2020-05-09":     "",
		"added:>2020-05-10":    "new",
		"added:>=2020-05-10":   "new,old",
		"added:<2020-05-10":    "",
		"added:<=2020-05-10":   "old",
		`title:"attention 10"`: "new",
		"title:100%":           "new",
		"title:1_0":            "",
		"key:vaswani2017":      "new",
		"key:@Vaswani2017":     "new",
		"-key:vaswani2017":     "old",
		"is:unfiled":           "new",
		"has:tag":              "old",
		"has:annotation":       "new",
	} {
		ast, err := query.ParseSearch(input)
		if err != nil {
			t.Errorf("Parse(%q): %v", input, err)
			continue
		}
		filter, text, err := query.Split(ast)
		if err != nil || !text.Empty() {
			t.Errorf("Split(%q): %v", input, err)
			continue
		}
		where, args, err := query.CompileFilter(filter)
		if err != nil {
			t.Errorf("CompileFilter(%q): %v", input, err)
			continue
		}
		var got string
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(GROUP_CONCAT(id, ','), '') FROM (SELECT id FROM papers WHERE `+where+` ORDER BY id)`, args...).Scan(&got); err != nil {
			t.Errorf("%q: %v", input, err)
		} else if got != want {
			t.Errorf("%q matched %q, want %q", input, got, want)
		}
	}
	for _, bad := range []string{"added:soon", "added:>7d", "added:2020-13", "added:0d", "title:>x"} {
		if _, err := query.Parse(bad); err == nil {
			t.Errorf("Parse(%q) succeeded", bad)
		}
	}
}

func TestParseAndCompile_AuditFixes(t *testing.T) {
	// 1. Explicit uppercase AND works in both Parse and ParseSearch; invalid positions fail cleanly.
	for _, valid := range []string{
		`year:2022 AND is:unread`,
		`tag:表格 AND year:>=2022 AND has:pdf`,
		`(tag:表格 OR tag:NLP) AND -is:private`,
		`contrastive AND learning`,
	} {
		ast, err := query.Parse(valid)
		if err != nil {
			t.Fatalf("Parse(%q) unexpected error: %v", valid, err)
		}
		if _, _, err := query.Split(ast); err != nil {
			t.Fatalf("Split(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		`AND tag:a`,
		`tag:a AND`,
		`tag:a AND AND tag:b`,
		`tag:a AND OR tag:b`,
		`tag:a OR AND tag:b`,
		`-AND`,
		`(tag:a AND)`,
	} {
		if _, err := query.Parse(invalid); err == nil {
			t.Fatalf("Parse(%q) expected syntax error, got nil", invalid)
		}
	}

	// 2. ParseSearch accepts colons on unknown prefixes (titles, DOIs, arXiv, URLs) while preserving known filters.
	for _, q := range []string{
		`QLoRA: Efficient Finetuning of Quantized LLMs`,
		`TAG: Type Auxiliary Guiding for Code Comment Generation`,
		`Origin: How Language Models Work`,
		`Attention : is all you need`,
		`doi:10.1000/p1`,
		`arXiv:2001.00001`,
		`https://doi.org/10.1000/p1`,
		`QLoRA: Efficient venue:NeurIPS`,
	} {
		ast, err := query.ParseSearch(q)
		if err != nil {
			t.Fatalf("ParseSearch(%q) unexpected error: %v", q, err)
		}
		if _, txt, err := query.Split(ast); err != nil || txt.Empty() {
			t.Fatalf("Split(ParseSearch(%q)): err=%v textEmpty=%v", q, err, txt.Empty())
		}
	}
	// Leading colon attached to value and malformed syntax still fail cleanly in ParseSearch.
	for _, bad := range []string{`:::`, `:value`, `((()))`, `"unclosed`, `year:>=`} {
		if _, err := query.ParseSearch(bad); err == nil {
			t.Fatalf("ParseSearch(%q) expected error, got nil", bad)
		}
	}
	// Strict Parse still rejects unknown filter fields (used by --filter).
	if _, err := query.Parse(`bogus:yes`); err == nil {
		t.Fatal("strict Parse must reject unknown field bogus:yes")
	}

	// 3. Venue word-bounded / parenthetical acronym matching (#8) + non-correlated collection/tag/author IN.
	db := openQueryTestDB(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO papers(id, seq, status, type, title, abstract, year, venue, venue_short, added_at, updated_at) VALUES
		('p-icml', 20, 'ok', 'conference', 'ICML Paper', '', 2025, 'International Conference on Machine Learning (ICML)', '', 5000, 5000),
		('p-cvpr', 21, 'ok', 'conference', 'CVPR Paper', '', 2025, 'IEEE/CVF Conference on Computer Vision and Pattern Recognition (CVPR)', '', 6000, 6000),
		('p-naacl', 22, 'ok', 'conference', 'NAACL Paper', '', 2025, 'North American Chapter Conference (NAACL)', '', 7000, 7000)
	`); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		input   string
		wantIDs []string
	}{
		{"venue_parenthetical_acronym", `venue:ICML`, []string{"p-icml"}},
		{"venue_full_without_parens", `venue:"International Conference on Machine Learning"`, []string{"p-icml"}},
		{"venue_slash_delimited", `venue:"IEEE/CVF"`, []string{"p-cvpr"}},
		{"venue_cvpr_acronym", `venue:CVPR`, []string{"p-cvpr"}},
		{"venue_no_substring_false_positive", `venue:ML`, nil},
		{"venue_acl_no_naacl_false_positive", `venue:ACL`, nil},
		{"venue_naacl_exact", `venue:NAACL`, []string{"p-naacl"}},
		{"venue_punct_only_no_wildcard", `venue:"("`, nil},
		{"explicit_AND_filters", `year:2025 AND venue:ICML`, []string{"p-icml"}},
		{"negated_collection_IN", `-collection:Tabular year:<=2023`, []string{"p3"}},
		{"negated_tag_IN", `-tag:表格 year:<=2023`, []string{"p2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ast, err := query.Parse(tc.input)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.input, err)
			}
			f, _, err := query.Split(ast)
			if err != nil {
				t.Fatalf("Split(%q): %v", tc.input, err)
			}
			w, args, err := query.CompileFilter(f)
			if err != nil {
				t.Fatalf("CompileFilter(%q): %v", tc.input, err)
			}
			rows, err := db.QueryContext(ctx, "SELECT id FROM papers WHERE "+w+" ORDER BY id", args...)
			if err != nil {
				t.Fatalf("SQL %q: %v", w, err)
			}
			defer rows.Close()
			var got []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				got = append(got, id)
			}
			if !slices.Equal(got, tc.wantIDs) {
				t.Fatalf("query %q: got %v, want %v", tc.input, got, tc.wantIDs)
			}
		})
	}
}
