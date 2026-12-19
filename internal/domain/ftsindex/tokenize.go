package ftsindex

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// IsCJK reports whether r should be split into unigrams and bigrams for FTS5
// unicode61 indexing. It covers Han ideographs, Japanese Hiragana/Katakana,
// Korean Hangul, and Japanese/CJK word-internal marks (ー, 々, 〆, 〇).
func IsCJK(r rune) bool {
	if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
		return true
	}
	switch r {
	case 'ー', '々', '〆', '〇':
		return true
	}
	return false
}

// isFTS5TokenChar reports whether r is treated as a token character by FTS5's
// unicode61 tokenizer (letters and numbers, excluding separators/punctuation).
func isFTS5TokenChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

func hasTokenChar(s string) bool {
	for _, r := range s {
		if isFTS5TokenChar(r) {
			return true
		}
	}
	return false
}

// joinCJKGaps removes whitespace that sits directly between two CJK runes.
// Chinese and Japanese are written without word spaces, so such a gap is a
// layout artifact (PDF line wraps and justified text routinely yield
// "曲 面求交"); without this the gap would end the CJK run and the bigram that
// spans it ("曲面") would never be indexed. Indexing and quoted-phrase queries
// both apply it so they stay consistent. Unquoted query terms are not touched:
// a space between them separates two terms.
func joinCJKGaps(s string) string {
	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	lastCJK := false
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if unicode.IsSpace(r) && lastCJK {
			j := i
			for j < len(runes) && unicode.IsSpace(runes[j]) {
				j++
			}
			if j < len(runes) && IsCJK(runes[j]) {
				i = j - 1
				continue
			}
		}
		b.WriteRune(r)
		lastCJK = IsCJK(r)
	}
	return b.String()
}

// IndexText converts s into space-separated FTS5 index text for the
// `unicode61 remove_diacritics 2` tokenizer. It applies NFKC normalization,
// keeps non-CJK text intact (whitespace between two CJK characters is dropped,
// see joinCJKGaps), and expands each contiguous CJK run into single
// character unigrams followed by adjacent character bigrams.
func IndexText(s string) string {
	if s == "" {
		return ""
	}
	s = joinCJKGaps(norm.NFKC.String(s))

	var b strings.Builder
	b.Grow(len(s) * 2)

	var cjkRun []rune
	lastSpace := true // true at start to avoid leading space

	flushCJK := func() {
		if len(cjkRun) == 0 {
			return
		}
		if !lastSpace {
			b.WriteByte(' ')
		}
		for i, r := range cjkRun {
			if i > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
		}
		if len(cjkRun) >= 2 {
			for i := 0; i < len(cjkRun)-1; i++ {
				b.WriteByte(' ')
				b.WriteRune(cjkRun[i])
				b.WriteRune(cjkRun[i+1])
			}
		}
		cjkRun = cjkRun[:0]
		lastSpace = false
	}

	prevWasCJK := false
	for _, r := range s {
		if IsCJK(r) {
			cjkRun = append(cjkRun, r)
			prevWasCJK = true
			continue
		}
		if prevWasCJK {
			flushCJK()
			if !unicode.IsSpace(r) {
				b.WriteByte(' ')
				lastSpace = true
			}
			prevWasCJK = false
		}
		b.WriteRune(r)
		lastSpace = unicode.IsSpace(r)
	}
	flushCJK()

	return b.String()
}

// Term represents a single search term or quoted phrase for FTS5 MATCH building.
type Term struct {
	Text    string
	Phrase  bool
	Negated bool
}

// Expr is a boolean search expression tree over FTS5 terms.
type Expr interface {
	isExpr()
}

// TermExpr is a leaf expression wrapping a single Term.
type TermExpr struct {
	Term Term
}

func (TermExpr) isExpr() {}

// AndExpr matches documents matching both Left and Right.
type AndExpr struct {
	Left  Expr
	Right Expr
}

func (AndExpr) isExpr() {}

// OrExpr matches documents matching either Left or Right.
type OrExpr struct {
	Left  Expr
	Right Expr
}

func (OrExpr) isExpr() {}

// NotExpr negates Child (meaningful only when combined with a positive expression).
type NotExpr struct {
	Child Expr
}

func (NotExpr) isExpr() {}

// quoteFTS5 wraps s as an FTS5 string literal, doubling internal quotes so that
// FTS5 operators (AND, OR, NOT, NEAR), column filters (:), prefix (*), and
// grouping parentheses are treated purely as literal text.
func quoteFTS5(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		if r == '"' {
			b.WriteString(`""`)
		} else {
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

type phraseSeg struct {
	isCJK bool
	text  string
}

func formatCJKUnigrams(run []rune) string {
	var b strings.Builder
	for i, r := range run {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func formatCJKBigrams(run []rune) string {
	if len(run) == 1 {
		return string(run[0])
	}
	var b strings.Builder
	for i := 0; i < len(run)-1; i++ {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(run[i])
		b.WriteRune(run[i+1])
	}
	return b.String()
}

// formatPositiveTerm turns a single term (ignoring Negated) into a safe FTS5
// expression. Returns "" if the term contains no tokenizable characters.
func formatPositiveTerm(t Term) string {
	s := norm.NFKC.String(t.Text)
	if s == "" {
		return ""
	}

	if t.Phrase {
		return formatPhraseTerm(joinCJKGaps(s))
	}

	var parts []string
	var cjkRun []rune
	var nonCJK strings.Builder

	flushCJK := func() {
		if len(cjkRun) == 0 {
			return
		}
		parts = append(parts, quoteFTS5(formatCJKBigrams(cjkRun)))
		cjkRun = cjkRun[:0]
	}

	flushNonCJK := func() {
		if nonCJK.Len() == 0 {
			return
		}
		chunk := strings.TrimSpace(nonCJK.String())
		nonCJK.Reset()
		if !hasTokenChar(chunk) {
			return
		}
		for _, field := range strings.Fields(chunk) {
			if hasTokenChar(field) {
				parts = append(parts, quoteFTS5(field))
			}
		}
	}

	for _, r := range s {
		if IsCJK(r) {
			flushNonCJK()
			cjkRun = append(cjkRun, r)
		} else {
			flushCJK()
			nonCJK.WriteRune(r)
		}
	}
	flushCJK()
	flushNonCJK()

	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return "(" + strings.Join(parts, " ") + ")"
}

// formatPhraseTerm preserves token order and adjacency across CJK runs and
// non-CJK words inside a quoted phrase, matching IndexText's unigram+bigram layout.
func formatPhraseTerm(s string) string {
	var segs []phraseSeg
	var cjkRun []rune
	var nonCJK strings.Builder

	flushCJK := func() {
		if len(cjkRun) == 0 {
			return
		}
		segs = append(segs, phraseSeg{isCJK: true, text: string(cjkRun)})
		cjkRun = cjkRun[:0]
	}

	flushNonCJK := func() {
		if nonCJK.Len() == 0 {
			return
		}
		chunk := strings.TrimSpace(nonCJK.String())
		nonCJK.Reset()
		if !hasTokenChar(chunk) {
			return
		}
		segs = append(segs, phraseSeg{isCJK: false, text: chunk})
	}

	for _, r := range s {
		if IsCJK(r) {
			flushNonCJK()
			cjkRun = append(cjkRun, r)
		} else {
			flushCJK()
			nonCJK.WriteRune(r)
		}
	}
	flushCJK()
	flushNonCJK()

	if len(segs) == 0 {
		return ""
	}
	if len(segs) == 1 {
		if !segs[0].isCJK {
			return quoteFTS5(segs[0].text)
		}
		return quoteFTS5(formatCJKBigrams([]rune(segs[0].text)))
	}

	mainTokens := make([]string, 0, len(segs)*2)
	var tailBigrams string
	for i, seg := range segs {
		if !seg.isCJK {
			mainTokens = append(mainTokens, seg.text)
			continue
		}
		run := []rune(seg.text)
		if len(run) == 1 {
			mainTokens = append(mainTokens, string(run[0]))
			continue
		}
		uni := formatCJKUnigrams(run)
		bi := formatCJKBigrams(run)
		switch {
		case i == 0:
			// Leading CJK run: extra CJK chars may precede it in the document,
			// so its bigrams are directly adjacent to segs[1].
			mainTokens = append(mainTokens, bi)
		case i == len(segs)-1:
			// Trailing CJK run: extra CJK chars may follow it in the document,
			// so its unigrams are adjacent to segs[i-1] while bigrams ensure
			// the CJK characters themselves are contiguous.
			mainTokens = append(mainTokens, uni)
			tailBigrams = bi
		default:
			// Bounded on both sides: IndexText emits unigrams then bigrams.
			mainTokens = append(mainTokens, uni, bi)
		}
	}

	mainExpr := quoteFTS5(strings.Join(mainTokens, " "))
	if tailBigrams == "" {
		return mainExpr
	}
	return "(" + mainExpr + " " + quoteFTS5(tailBigrams) + ")"
}

// MatchQuery builds a safe FTS5 MATCH expression from a list of terms.
// All terms are combined with implicit AND, except negated terms which are
// excluded via NOT. Returns "" if there are no positive indexable terms.
func MatchQuery(terms []Term) string {
	if len(terms) == 0 {
		return ""
	}
	var root Expr
	for _, t := range terms {
		var node Expr = TermExpr{Term: Term{Text: t.Text, Phrase: t.Phrase}}
		if t.Negated {
			node = NotExpr{Child: node}
		}
		if root == nil {
			root = node
		} else {
			root = AndExpr{Left: root, Right: node}
		}
	}
	return MatchExpr(root)
}

// ErrUnsupportedMatchExpr indicates an expression cannot be represented as a
// single FTS5 MATCH string (e.g. standalone negation or OR containing negation).
var ErrUnsupportedMatchExpr = errors.New("ftsindex: expression cannot be represented as a single FTS5 MATCH query")

// compiledExpr pairs an FTS5 fragment with whether it has at least one positive
// (non-negated) match branch. FTS5 forbids standalone NOT queries and OR with NOT.
type compiledExpr struct {
	sql         string
	positive    bool
	unsupported bool
}

// TryMatchExpr builds a safe FTS5 MATCH expression from a boolean Expr tree.
// Returns ("", nil) if the expression contains no indexable terms, or
// ErrUnsupportedMatchExpr when SQL set operations (CompileSQL) are required.
func TryMatchExpr(expr Expr) (string, error) {
	c := compileExpr(expr)
	if c.unsupported {
		return "", ErrUnsupportedMatchExpr
	}
	if c.sql == "" {
		return "", nil
	}
	if !c.positive {
		return "", ErrUnsupportedMatchExpr
	}
	return c.sql, nil
}

// MatchExpr builds a safe FTS5 MATCH expression from a boolean Expr tree.
// Returns "" if the expression has no indexable terms or cannot be represented
// as a single FTS5 MATCH query (use TryMatchExpr / CompileSQL for full boolean support).
func MatchExpr(expr Expr) string {
	s, err := TryMatchExpr(expr)
	if err != nil {
		return ""
	}
	return s
}

// BuildNearQuery compiles a purely positive conjunction Expr into an FTS5
// NEAR("op1" "op2" ..., distance) proximity query when at least two valid
// quoted operands can be extracted without any nested OR/NOT operators.
// Returns ("", false) when the query has fewer than 2 positive operands or
// contains OR/NOT, allowing callers to skip the body-NEAR branch cleanly.
func BuildNearQuery(expr Expr, distance int) (string, bool) {
	if expr == nil {
		return "", false
	}
	if distance <= 0 {
		distance = 150
	}
	terms, ok := collectPurePositiveTerms(expr)
	if !ok || len(terms) == 0 {
		return "", false
	}
	// Require at least 2 distinct query terms (or non-phrase multi-token term
	// with >= 2 operands) so a single quoted phrase with trailing CJK does not
	// split into a redundant 2-operand NEAR query (Minor 17).
	if len(terms) == 1 && terms[0].Phrase {
		return "", false
	}
	var operands []string
	termsWithOps := 0
	for _, t := range terms {
		ops := nearOperandsForTerm(t)
		if len(ops) > 0 {
			termsWithOps++
			operands = append(operands, ops...)
		}
	}
	if len(operands) < 2 || (len(terms) >= 2 && termsWithOps < 2) {
		return "", false
	}
	if len(operands) > 12 {
		operands = operands[:12]
	}
	return fmt.Sprintf("NEAR(%s, %d)", strings.Join(operands, " "), distance), true
}

// BuildOrQuery builds a relaxed FTS5 OR query across all positive terms of expr
// (used as an L1 fallback when AND ∪ NEAR returns too few candidates).
func BuildOrQuery(expr Expr) (string, bool) {
	if expr == nil {
		return "", false
	}
	terms, ok := collectPurePositiveTerms(expr)
	if !ok || len(terms) == 0 {
		return "", false
	}
	var parts []string
	for _, t := range terms {
		if s := formatPositiveTerm(t); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) < 2 {
		return "", false
	}
	return "(" + strings.Join(parts, " OR ") + ")", true
}

func collectPurePositiveTerms(expr Expr) ([]Term, bool) {
	switch e := expr.(type) {
	case nil:
		return nil, true
	case TermExpr:
		if e.Term.Negated {
			return nil, false
		}
		return []Term{e.Term}, true
	case AndExpr:
		l, ok := collectPurePositiveTerms(e.Left)
		if !ok {
			return nil, false
		}
		r, ok := collectPurePositiveTerms(e.Right)
		if !ok {
			return nil, false
		}
		return append(l, r...), true
	default:
		// OrExpr / NotExpr cannot be safely placed inside FTS5 NEAR(...).
		return nil, false
	}
}

func nearOperandsForTerm(t Term) []string {
	s := norm.NFKC.String(t.Text)
	if s == "" {
		return nil
	}
	if t.Phrase {
		fp := formatPhraseTerm(joinCJKGaps(s))
		if fp == "" {
			return nil
		}
		// formatPhraseTerm returns either `"..."` or `("..." "...")` for trailing CJK.
		if strings.HasPrefix(fp, "(") && strings.HasSuffix(fp, ")") {
			return splitQuotedOperands(fp[1 : len(fp)-1])
		}
		return []string{fp}
	}

	var ops []string
	var cjkRun []rune
	var nonCJK strings.Builder

	flushCJK := func() {
		if len(cjkRun) == 0 {
			return
		}
		ops = append(ops, quoteFTS5(formatCJKBigrams(cjkRun)))
		cjkRun = cjkRun[:0]
	}
	flushNonCJK := func() {
		if nonCJK.Len() == 0 {
			return
		}
		chunk := strings.TrimSpace(nonCJK.String())
		nonCJK.Reset()
		if !hasTokenChar(chunk) {
			return
		}
		for _, field := range strings.Fields(chunk) {
			if hasTokenChar(field) {
				ops = append(ops, quoteFTS5(field))
			}
		}
	}

	for _, r := range s {
		if IsCJK(r) {
			flushNonCJK()
			cjkRun = append(cjkRun, r)
		} else {
			flushCJK()
			nonCJK.WriteRune(r)
		}
	}
	flushCJK()
	flushNonCJK()
	return ops
}

func splitQuotedOperands(s string) []string {
	var out []string
	inQuote := false
	start := -1
	for i := 0; i < len(s); i++ {
		if s[i] == '"' {
			if !inQuote {
				inQuote = true
				start = i
			} else if i+1 < len(s) && s[i+1] == '"' {
				i++ // escaped quote inside FTS5 string literal
			} else {
				inQuote = false
				out = append(out, s[start:i+1])
				start = -1
			}
		}
	}
	return out
}

func compileExpr(expr Expr) compiledExpr {
	switch e := expr.(type) {
	case nil:
		return compiledExpr{}
	case TermExpr:
		s := formatPositiveTerm(e.Term)
		if s == "" {
			return compiledExpr{}
		}
		if e.Term.Negated {
			return compiledExpr{sql: s, positive: false}
		}
		return compiledExpr{sql: s, positive: true}
	case NotExpr:
		inner := compileExpr(e.Child)
		if inner.unsupported {
			return compiledExpr{unsupported: true}
		}
		if inner.sql == "" {
			return compiledExpr{}
		}
		if !inner.positive {
			return compiledExpr{unsupported: true}
		}
		return compiledExpr{sql: inner.sql, positive: false}
	case AndExpr:
		l := compileExpr(e.Left)
		r := compileExpr(e.Right)
		if l.unsupported || r.unsupported {
			return compiledExpr{unsupported: true}
		}
		if l.sql == "" {
			return r
		}
		if r.sql == "" {
			return l
		}
		switch {
		case l.positive && r.positive:
			return compiledExpr{sql: "(" + l.sql + " AND " + r.sql + ")", positive: true}
		case l.positive && !r.positive:
			return compiledExpr{sql: "(" + l.sql + " NOT " + r.sql + ")", positive: true}
		case !l.positive && r.positive:
			return compiledExpr{sql: "(" + r.sql + " NOT " + l.sql + ")", positive: true}
		default:
			// Both negated: combine as OR of negated sub-expressions for when a
			// positive sibling eventually wraps them: NOT (A OR B).
			return compiledExpr{sql: "(" + l.sql + " OR " + r.sql + ")", positive: false}
		}
	case OrExpr:
		l := compileExpr(e.Left)
		r := compileExpr(e.Right)
		if l.unsupported || r.unsupported {
			return compiledExpr{unsupported: true}
		}
		if l.sql == "" && r.sql == "" {
			return compiledExpr{}
		}
		if l.sql == "" {
			return r
		}
		if r.sql == "" {
			return l
		}
		if l.positive && r.positive {
			return compiledExpr{sql: "(" + l.sql + " OR " + r.sql + ")", positive: true}
		}
		return compiledExpr{unsupported: true}
	default:
		return compiledExpr{}
	}
}

// CompileSQL compiles any boolean Expr (including standalone negations and OR
// with negated branches) into a parameterized SQL WHERE predicate against
// rowidCol using set operations over ftsTable.
// Returns ("", nil, nil) when expr contains no indexable terms.
func CompileSQL(expr Expr, ftsTable, rowidCol string) (where string, args []any, err error) {
	if !isSafeSQLIdent(ftsTable) {
		return "", nil, fmt.Errorf("ftsindex: invalid FTS table identifier %q", ftsTable)
	}
	if !isSafeSQLIdent(rowidCol) {
		return "", nil, fmt.Errorf("ftsindex: invalid rowid column identifier %q", rowidCol)
	}
	c := &sqlCompiler{ftsTable: ftsTable, rowidCol: rowidCol}
	sqlStr, err := c.compile(expr)
	if err != nil {
		return "", nil, err
	}
	if sqlStr == "" {
		return "", nil, nil
	}
	return sqlStr, c.args, nil
}

type sqlCompiler struct {
	ftsTable string
	rowidCol string
	args     []any
}

func (c *sqlCompiler) matchSubquery(matchStr string) string {
	c.args = append(c.args, matchStr)
	return c.rowidCol + " IN (SELECT rowid FROM " + c.ftsTable + " WHERE " + c.ftsTable + " MATCH ?)"
}

func (c *sqlCompiler) compile(expr Expr) (string, error) {
	if expr == nil {
		return "", nil
	}
	if m, err := TryMatchExpr(expr); err == nil {
		if m == "" {
			return "", nil
		}
		return c.matchSubquery(m), nil
	}

	switch e := expr.(type) {
	case TermExpr:
		m := formatPositiveTerm(Term{Text: e.Term.Text, Phrase: e.Term.Phrase})
		if m == "" {
			return "", nil
		}
		cond := c.matchSubquery(m)
		if e.Term.Negated {
			return "NOT (" + cond + ")", nil
		}
		return cond, nil
	case NotExpr:
		inner, err := c.compile(e.Child)
		if err != nil || inner == "" {
			return "", err
		}
		return "NOT (" + inner + ")", nil
	case AndExpr:
		l, err := c.compile(e.Left)
		if err != nil {
			return "", err
		}
		r, err := c.compile(e.Right)
		if err != nil {
			return "", err
		}
		if l == "" {
			return r, nil
		}
		if r == "" {
			return l, nil
		}
		return "(" + l + " AND " + r + ")", nil
	case OrExpr:
		l, err := c.compile(e.Left)
		if err != nil {
			return "", err
		}
		r, err := c.compile(e.Right)
		if err != nil {
			return "", err
		}
		if l == "" {
			return r, nil
		}
		if r == "" {
			return l, nil
		}
		return "(" + l + " OR " + r + ")", nil
	default:
		return "", fmt.Errorf("ftsindex: unsupported expression node %T", expr)
	}
}

func isSafeSQLIdent(s string) bool {
	if s == "" || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '.' {
			return false
		}
	}
	return true
}
