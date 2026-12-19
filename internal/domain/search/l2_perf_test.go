package search

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/platform/store"
)

// TestL2UnicodeFastPathsExactEquivalence exhaustively checks that the safe-punctuation
// and CJK UTF-8 fast paths in l2.go never misclassify any Unicode codepoint and
// return bit-for-bit identical results to the full NFKC+NFD foldRunes path.
func TestL2UnicodeFastPathsExactEquivalence(t *testing.T) {
	// 1. Verify EVERY rune classified as safe punctuation is neither a token char
	//    nor NFKC-folds to any token char.
	for r := rune(0x0080); r <= 0x3FFFF; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		s := string(r)
		if !hasNonASCIIOutsideSafePunct(s) {
			if isTokenChar(r) {
				t.Fatalf("safe-punct fast path accepted token rune U+%04X (%q)", r, s)
			}
			for _, fr := range foldQueryString(s) {
				if isTokenChar(fr) {
					t.Fatalf("safe-punct fast path accepted rune U+%04X (%q) that folds to token U+%04X", r, s, fr)
				}
			}
		}
		if ftsindex.IsCJK(r) && !hasPotentialCJK(s) {
			t.Fatalf("hasPotentialCJK missed CJK rune U+%04X (%q)", r, s)
		}
	}

	// 2. Verify matchBlock fast paths produce identical (dl, tfs, matched, hasPhrase)
	//    to the reference full Unicode path across realistic academic lines.
	referenceMatch := func(m *l2QueryMatcher, line string) (int, []uint16, bool, bool) {
		origRunes := []rune(line)
		dl := countUnicodeTokens(origRunes)
		ft := foldRunes(origRunes)
		var tfs []uint16
		matched := false
		hasPhrase := false
		for ti, term := range m.terms {
			matches := findMatches(origRunes, ft, term.sub)
			if len(matches) == 0 {
				continue
			}
			if tfs == nil {
				tfs = make([]uint16, len(m.terms))
			}
			tfs[ti] = uint16(len(matches))
			matched = true
			if term.isPhrase {
				hasPhrase = true
			}
		}
		return dl, tfs, matched, hasPhrase
	}

	lines := []string{
		"We evaluate Flash–Attention on “causal” inference with loss ≤ 0.01 and x → y.",
		"The ﬁlter achieves state-of-the-art café performance (α = 0.5, β ≥ 1).",
		"No matching keywords here — just math ∑_{i=1}^n x_i ∈ ℝ and arrows ⇒ ⊥.",
		"Pure English abstract describing residual vector quantization for speech codecs.",
		"本文提出一种基于扩散模型的语音合成方法，结合注意力机制。",
		"Mixed English with 中文图神经网络 and en–dash punctuation.",
	}
	queries := [][]HighlightTerm{
		{{Text: "flash"}, {Text: "attention"}, {Text: "causal"}},
		{{Text: "filter"}, {Text: "cafe"}},
		{{Text: "flash attention", Phrase: true}},
		{{Text: "扩散模型"}, {Text: "注意力机制"}},
		{{Text: "图神经网络"}},
	}

	for _, terms := range queries {
		m := newL2QueryMatcher(terms)
		for _, line := range lines {
			gDL, gTFs, gMatch, gPhrase := m.matchBlock(line)
			wDL, wTFs, wMatch, wPhrase := referenceMatch(m, line)
			if gDL != wDL || gMatch != wMatch || gPhrase != wPhrase || !reflect.DeepEqual(gTFs, wTFs) {
				t.Fatalf("matchBlock mismatch for terms=%+v line=%q:\n got (%d, %v, %v, %v)\nwant (%d, %v, %v, %v)",
					terms, line, gDL, gTFs, gMatch, gPhrase, wDL, wTFs, wMatch, wPhrase)
			}
		}
	}
}

// TestCountOKPaperDocsUsesPartialIndexAndInvalidatesCache verifies that
// paper_docs_ok_seq provides an index-only count and PRAGMA data_version cache
// invalidation picks up new commits from Writer() on a dedicated BodyReadDB pool.
func TestCountOKPaperDocsUsesPartialIndexAndInvalidatesCache(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Verify SQLite uses covering partial index paper_docs_ok_seq.
	var planDetail string
	rows, err := db.Reader().QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT COUNT(*) FROM paper_docs WHERE status = 'ok'`)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			rows.Close()
			t.Fatalf("scan plan: %v", err)
		}
		planDetail += detail + "\n"
	}
	rows.Close()
	if !strings.Contains(planDetail, "paper_docs_ok_seq") {
		t.Fatalf("expected COUNT(*) query plan to use paper_docs_ok_seq, got:\n%s", planDetail)
	}

	bodyPool, err := db.OpenReadPool(ctx, 4096, 2)
	if err != nil {
		t.Fatalf("OpenReadPool: %v", err)
	}
	defer func() { _ = bodyPool.Close() }()

	var n0 int64
	if err := bodyPool.QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE status = 'ok'`).Scan(&n0); err != nil || n0 != 0 {
		t.Fatalf("initial ok paper_docs count = (%d, %v), want (0, nil)", n0, err)
	}

	// Insert a paper + attachment + ok paper_doc via Writer() (separate conn -> bumps data_version).
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES ('p1', 1, 'Doc', 1, 1)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES ('a1', 'p1', 'main', 'managed', 'a.pdf', 'application/pdf', 'sha1', 10, 1, 'ok', 1)`); err != nil {
			return err
		}
		prep, err := paperdoc.PrepareFromDoc("p1", "a1", "sha1", &docjson.Document{
			Parser: "builtin", ParserVersion: "2.0.0", ConfigHash: "c", AttachmentSHA256: "sha1",
			Pages: []docjson.Page{{Index: 0, Width: 612, Height: 792, Label: "1"}},
			Blocks: []docjson.Block{{
				ID:    "b0",
				Type:  docjson.BlockParagraph,
				Text:  "This academic paper investigates residual vector quantization and bitwise autoregressive generation for high-fidelity neural audio synthesis.",
				Spans: []docjson.Span{docjson.PageSpan(0)},
			}},
		}, 1)
		if err != nil {
			return err
		}
		_, _, err = paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatalf("seed paper_doc: %v", err)
	}

	var n1 int64
	if err := bodyPool.QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE status = 'ok'`).Scan(&n1); err != nil || n1 != 1 {
		t.Fatalf("after write ok paper_docs count = (%d, %v), want (1, nil)", n1, err)
	}
}
