package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library/query"
)

// HighlightTerm represents a positive search term or phrase used for snippet highlighting.
type HighlightTerm struct {
	Text   string
	Phrase bool
}

// parsedQuery holds the split filter, FTS match expression, embedding text, and highlight terms.
type parsedQuery struct {
	Filter       query.Filter
	Text         query.Text
	FTSExpr      ftsindex.Expr
	MatchExpr    string
	UseFTSSQL    bool
	HasNegation  bool
	BareTermOnly bool
	// IdentifierTerms are the terms the identifier / citation-key lookup uses;
	// they come from the query as typed, before any CJK expansion.
	IdentifierTerms []HighlightTerm
	SemanticText    string
	HighlightTerms  []HighlightTerm
}

func parseAndSplitQuery(rawQuery, extraFilter string) (parsedQuery, error) {
	// BareTermOnly is judged on the query as typed: expanding a glossary term
	// into an OR group must not take a single term off the identifier path.
	origBare, expandedQuery := false, false
	var origTerms []HighlightTerm
	if expanded, ok := expandCJKQuery(rawQuery); ok {
		expandedQuery = true
		if oast, oerr := query.Parse(rawQuery); oerr == nil {
			if _, ot, serr := query.Split(oast); serr == nil && !ot.Empty() {
				_, origBare = ot.Expr.(query.TermExpr)
				origTerms = extractPositiveTerms(ot.Expr)
			}
		}
		rawQuery = expanded
	}
	ast, err := query.Parse(rawQuery)
	if err != nil {
		return parsedQuery{}, err
	}
	f, t, err := query.Split(ast)
	if err != nil {
		return parsedQuery{}, err
	}

	if strings.TrimSpace(extraFilter) != "" {
		fast, err := query.Parse(extraFilter)
		if err != nil {
			return parsedQuery{}, fmt.Errorf("%w: %v", ErrInvalidFilter, err)
		}
		ff, ft, err := query.Split(fast)
		if err != nil {
			return parsedQuery{}, fmt.Errorf("%w: %v", ErrInvalidFilter, err)
		}
		if !ft.Empty() {
			return parsedQuery{}, fmt.Errorf("%w: filter must contain only field predicates", ErrInvalidFilter)
		}
		f = mergeFilters(f, ff)
	}

	var ftsAST ftsindex.Expr
	var matchExpr string
	var useFTSSQL bool
	var hasNegation bool
	var bareTermOnly bool
	var identTerms []HighlightTerm
	var semanticText string
	var highlights []HighlightTerm
	if !t.Empty() {
		ftsAST = query.ToFTSExpr(t.Expr)
		hasNegation = exprHasNegation(t.Expr)
		_, bareTermOnly = t.Expr.(query.TermExpr)
		if expandedQuery {
			bareTermOnly = origBare
			identTerms = origTerms
		}
		if expr, merr := ftsindex.TryMatchExpr(ftsAST); merr == nil {
			matchExpr = expr
		} else if errors.Is(merr, ftsindex.ErrUnsupportedMatchExpr) {
			if sqlWhere, _, cerr := ftsindex.CompileSQL(ftsAST, "paper_fts", "p.seq"); cerr == nil && sqlWhere != "" {
				useFTSSQL = true
			}
		}
		highlights = extractPositiveTerms(t.Expr)
		if !expandedQuery {
			identTerms = highlights
		}
		semanticText = buildSemanticQueryText(highlights)
	}

	return parsedQuery{
		Filter:          f,
		Text:            t,
		FTSExpr:         ftsAST,
		MatchExpr:       matchExpr,
		UseFTSSQL:       useFTSSQL,
		HasNegation:     hasNegation,
		BareTermOnly:    bareTermOnly,
		IdentifierTerms: identTerms,
		SemanticText:    semanticText,
		HighlightTerms:  highlights,
	}, nil
}

func mergeFilters(a, b query.Filter) query.Filter {
	if a.Empty() {
		return b
	}
	if b.Empty() {
		return a
	}
	return query.Filter{
		Expr: query.AndExpr{
			Pos:   a.Expr.SpanPos(),
			Left:  a.Expr,
			Right: b.Expr,
		},
	}
}

func exprHasNegation(e query.Expr) bool {
	switch n := e.(type) {
	case nil:
		return false
	case query.NotExpr:
		return true
	case query.AndExpr:
		return exprHasNegation(n.Left) || exprHasNegation(n.Right)
	case query.OrExpr:
		return exprHasNegation(n.Left) || exprHasNegation(n.Right)
	default:
		return false
	}
}

func extractPositiveTerms(e query.Expr) []HighlightTerm {
	var out []HighlightTerm
	var walk func(query.Expr)
	walk = func(node query.Expr) {
		switch n := node.(type) {
		case nil, query.NotExpr:
			return
		case query.AndExpr:
			walk(n.Left)
			walk(n.Right)
		case query.OrExpr:
			walk(n.Left)
			walk(n.Right)
		case query.TermExpr:
			if strings.TrimSpace(n.Value) != "" {
				out = append(out, HighlightTerm{
					Text:   n.Value,
					Phrase: n.Phrase,
				})
			}
		}
	}
	walk(e)
	return out
}

func buildSemanticQueryText(terms []HighlightTerm) string {
	if len(terms) == 0 {
		return ""
	}
	parts := make([]string, 0, len(terms))
	for _, t := range terms {
		s := strings.TrimSpace(t.Text)
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " ")
}

type paperCandidate struct {
	ID      string
	Seq     int64
	AddedAt int64
}

type candidateSet struct {
	AllPapers bool // true when no user filter, no paperIDs, and zero excluded papers exist in DB
	Papers    []paperCandidate
	BySeq     map[int64]paperCandidate
	ByID      map[string]paperCandidate
}

func buildPaperWhere(f query.Filter, paperIDs []string, excludePrivate bool) (string, []any, error) {
	clauses := []string{"papers.deleted_at IS NULL"}
	var args []any

	if excludePrivate {
		clauses = append(clauses, "papers.private = 0")
	}

	if !f.Empty() {
		fWhere, fArgs, err := query.CompileFilter(f)
		if err != nil {
			return "", nil, err
		}
		if fWhere != "" {
			clauses = append(clauses, "("+fWhere+")")
			args = append(args, fArgs...)
		}
	}

	if paperIDs != nil {
		if len(paperIDs) == 0 {
			clauses = append(clauses, "1 = 0")
		} else {
			placeholders := strings.Repeat("?,", len(paperIDs)-1) + "?"
			clauses = append(clauses, "papers.id IN ("+placeholders+")")
			for _, id := range paperIDs {
				args = append(args, id)
			}
		}
	}

	return strings.Join(clauses, " AND "), args, nil
}

// hasExcludedPapers checks quickly whether any row in papers would be excluded
// by deleted_at IS NOT NULL or (when excludePrivate) private = 1.
func hasExcludedPapers(ctx context.Context, db *sql.DB, excludePrivate bool) (bool, error) {
	q := `SELECT EXISTS (SELECT 1 FROM papers WHERE deleted_at IS NOT NULL)`
	if excludePrivate {
		q = `SELECT EXISTS (SELECT 1 FROM papers WHERE deleted_at IS NOT NULL OR private = 1)`
	}
	var exists int
	if err := db.QueryRowContext(ctx, q).Scan(&exists); err != nil {
		return false, fmt.Errorf("search: check excluded papers: %w", err)
	}
	return exists != 0, nil
}

func loadCandidates(ctx context.Context, db *sql.DB, f query.Filter, paperIDs []string, excludePrivate bool) (candidateSet, error) {
	if paperIDs != nil && len(paperIDs) == 0 {
		return candidateSet{}, nil
	}
	// Only materialize candidate maps when the user actually supplied a metadata
	// filter or explicit paperIDs scope (P1-1). Soft-deleted and private papers
	// are filtered directly inside SQL queries and adaptive vector over-fetch, so
	// a single trashed/private paper never loads 156k rows into Go memory.
	if f.Empty() && paperIDs == nil {
		return candidateSet{AllPapers: true}, nil
	}

	where, args, err := buildPaperWhere(f, paperIDs, excludePrivate)
	if err != nil {
		return candidateSet{}, err
	}

	sqlStr := `SELECT papers.id, papers.seq, papers.added_at FROM papers WHERE ` + where + ` ORDER BY papers.added_at DESC, papers.id ASC`
	rows, err := db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return candidateSet{}, fmt.Errorf("search: query candidate papers: %w", err)
	}
	defer rows.Close()

	var cs candidateSet
	cs.BySeq = make(map[int64]paperCandidate)
	cs.ByID = make(map[string]paperCandidate)
	for rows.Next() {
		var p paperCandidate
		if err := rows.Scan(&p.ID, &p.Seq, &p.AddedAt); err != nil {
			return candidateSet{}, fmt.Errorf("search: scan candidate paper: %w", err)
		}
		cs.Papers = append(cs.Papers, p)
		cs.BySeq[p.Seq] = p
		cs.ByID[p.ID] = p
	}
	if err := rows.Err(); err != nil {
		return candidateSet{}, fmt.Errorf("search: iterate candidate papers: %w", err)
	}
	return cs, nil
}

// MatchAnyQuery turns a plain multi-word keyword query ("a b c") into its match-any form
// ("a OR b OR c"). It reports false for everything else: a single word, quoted phrases, explicit
// OR or negation, grouping and field filters keep their own semantics and are never relaxed.
func MatchAnyQuery(raw string) (relaxed string, terms []string, ok bool) {
	ast, err := query.Parse(raw)
	if err != nil {
		return "", nil, false
	}
	f, t, err := query.Split(ast)
	if err != nil || !f.Empty() || t.Empty() {
		return "", nil, false
	}
	var walk func(query.Expr) bool
	walk = func(e query.Expr) bool {
		switch n := e.(type) {
		case query.AndExpr:
			return walk(n.Left) && walk(n.Right)
		case query.TermExpr:
			if n.Phrase || strings.TrimSpace(n.Value) == "" {
				return false
			}
			terms = append(terms, n.Value)
			return true
		default:
			return false
		}
	}
	if !walk(t.Expr) || len(terms) < 2 {
		return "", nil, false
	}
	return strings.Join(terms, " OR "), terms, true
}
