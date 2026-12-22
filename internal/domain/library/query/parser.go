package query

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type tokenKind int

const (
	tokEOF tokenKind = iota
	tokWord
	tokPhrase
	tokField
	tokOR
	tokAND
	tokMinus
	tokLParen
	tokRParen
)

const maxParenDepth = 64

type token struct {
	kind   tokenKind
	pos    int // 1-based rune offset of token start
	opPos  int // 1-based rune offset of comparison operator (if any)
	valPos int // 1-based rune offset of field value start
	field  string
	op     CompareOp
	hasOp  bool
	val    string
	quoted bool
}

type lexer struct {
	src           string
	bytePos       int
	runePos       int
	lenientColons bool
}

func newLexer(s string, lenientColons bool) *lexer {
	return &lexer{src: s, runePos: 1, lenientColons: lenientColons}
}

func isKnownField(name string) bool {
	switch Field(strings.ToLower(name)) {
	case FieldTag, FieldYear, FieldAuthor, FieldVenue, FieldRating,
		FieldIs, FieldHas, FieldType, FieldCollection, FieldSHA256, FieldOrigin,
		FieldAdded, FieldTitle, FieldKey:
		return true
	default:
		return false
	}
}

func (l *lexer) eof() bool {
	return l.bytePos >= len(l.src)
}

func (l *lexer) peek() rune {
	r, _ := utf8.DecodeRuneInString(l.src[l.bytePos:])
	return r
}

func (l *lexer) advance() rune {
	r, size := utf8.DecodeRuneInString(l.src[l.bytePos:])
	l.bytePos += size
	l.runePos++
	return r
}

func (l *lexer) skipSpace() {
	for !l.eof() && unicode.IsSpace(l.peek()) {
		l.advance()
	}
}

// isFollowedByBoundary reports whether the byte at bytePos+offset is EOF,
// whitespace, or a closing parenthesis.
func (l *lexer) isFollowedByBoundary(offset int) bool {
	idx := l.bytePos + offset
	if idx >= len(l.src) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(l.src[idx:])
	return unicode.IsSpace(r) || r == ')'
}

func (l *lexer) scanQuoted(startPos int) (string, error) {
	l.advance() // consume opening '"'
	var b strings.Builder
	for {
		if l.eof() {
			return "", &SyntaxError{Pos: startPos, Message: "引号未闭合"}
		}
		r := l.advance()
		if r == '"' {
			return b.String(), nil
		}
		if r == '\\' {
			if l.eof() {
				return "", &SyntaxError{Pos: startPos, Message: "引号未闭合"}
			}
			next := l.advance()
			if next == '"' || next == '\\' {
				b.WriteRune(next)
			} else {
				b.WriteRune('\\')
				b.WriteRune(next)
			}
			continue
		}
		b.WriteRune(r)
	}
}

func (l *lexer) nextToken() (token, error) {
	l.skipSpace()
	if l.eof() {
		return token{kind: tokEOF, pos: l.runePos}, nil
	}

	startPos := l.runePos
	r := l.peek()

	if r == '(' {
		l.advance()
		return token{kind: tokLParen, pos: startPos, val: "("}, nil
	}
	if r == ')' {
		l.advance()
		return token{kind: tokRParen, pos: startPos, val: ")"}, nil
	}

	if r == '"' {
		val, err := l.scanQuoted(startPos)
		if err != nil {
			return token{}, err
		}
		if val == "" {
			return token{}, &SyntaxError{Pos: startPos, Message: "引号短语不能为空"}
		}
		if !l.eof() {
			next := l.peek()
			if !unicode.IsSpace(next) && next != ')' {
				return token{}, &SyntaxError{Pos: l.runePos, Message: "引号后需要空格分隔"}
			}
		}
		return token{kind: tokPhrase, pos: startPos, val: val, quoted: true}, nil
	}

	if r == '-' {
		l.advance()
		if l.eof() || unicode.IsSpace(l.peek()) || l.peek() == ')' {
			return token{}, &SyntaxError{Pos: startPos, Message: "'-' 后面缺少检索词或过滤条件"}
		}
		next := l.peek()
		if next == '-' {
			return token{}, &SyntaxError{Pos: startPos, Message: "不支持连续的 '-' 排除符"}
		}
		return token{kind: tokMinus, pos: startPos}, nil
	}

	var buf strings.Builder
	for !l.eof() {
		ch := l.peek()
		if unicode.IsSpace(ch) || ch == '(' || ch == ')' {
			break
		}
		if ch == '"' {
			return token{}, &SyntaxError{Pos: l.runePos, Message: "未加引号的词中不能包含引号"}
		}
		if ch == ':' {
			colonPos := l.runePos
			fieldName := buf.String()
			if fieldName == "" {
				if l.lenientColons && l.isFollowedByBoundary(1) {
					buf.WriteRune(l.advance())
					continue
				}
				return token{}, &SyntaxError{Pos: colonPos, Message: "':' 前缺少字段名"}
			}
			if l.lenientColons && (!isKnownField(fieldName) || l.isFollowedByBoundary(1)) {
				buf.WriteRune(l.advance())
				continue
			}
			l.advance() // consume ':'
			return l.scanFieldValue(startPos, colonPos, fieldName)
		}
		buf.WriteRune(l.advance())
	}

	word := buf.String()
	if word == "OR" {
		return token{kind: tokOR, pos: startPos, val: word}, nil
	}
	if word == "AND" {
		return token{kind: tokAND, pos: startPos, val: word}, nil
	}
	return token{kind: tokWord, pos: startPos, val: word}, nil
}

func (l *lexer) scanFieldValue(startPos, colonPos int, fieldName string) (token, error) {
	if l.eof() || unicode.IsSpace(l.peek()) || l.peek() == ')' {
		return token{}, &SyntaxError{Pos: colonPos, Message: fmt.Sprintf("字段 %s 缺少值", fieldName)}
	}
	next := l.peek()
	if next == '(' {
		return token{}, &SyntaxError{Pos: l.runePos, Message: fmt.Sprintf("字段 %s 的值不能以括号开头", fieldName)}
	}

	if next == '"' {
		valPos := l.runePos
		val, err := l.scanQuoted(valPos)
		if err != nil {
			return token{}, err
		}
		if val == "" {
			return token{}, &SyntaxError{Pos: valPos, Message: fmt.Sprintf("字段 %s 的值不能为空", fieldName)}
		}
		if !l.eof() {
			after := l.peek()
			if !unicode.IsSpace(after) && after != ')' {
				return token{}, &SyntaxError{Pos: l.runePos, Message: "引号后需要空格分隔"}
			}
		}
		return token{
			kind:   tokField,
			pos:    startPos,
			valPos: valPos,
			field:  fieldName,
			val:    val,
			quoted: true,
		}, nil
	}

	opPos := l.runePos
	var op CompareOp
	var hasOp bool
	rem := l.src[l.bytePos:]
	switch {
	case strings.HasPrefix(rem, ">="):
		op, hasOp = OpGe, true
		l.advance()
		l.advance()
	case strings.HasPrefix(rem, "<="):
		op, hasOp = OpLe, true
		l.advance()
		l.advance()
	case strings.HasPrefix(rem, ">"):
		op, hasOp = OpGt, true
		l.advance()
	case strings.HasPrefix(rem, "<"):
		op, hasOp = OpLt, true
		l.advance()
	case strings.HasPrefix(rem, "="):
		op, hasOp = OpEq, true
		l.advance()
	}

	if hasOp {
		if l.eof() || unicode.IsSpace(l.peek()) || l.peek() == ')' {
			return token{}, &SyntaxError{Pos: opPos, Message: fmt.Sprintf("字段 %s 在运算符 %s 后缺少值", fieldName, op)}
		}
		ch := l.peek()
		if ch == '(' {
			return token{}, &SyntaxError{Pos: l.runePos, Message: fmt.Sprintf("运算符 %s 后不能以括号开头", op)}
		}
		if ch == '"' {
			return token{}, &SyntaxError{Pos: l.runePos, Message: fmt.Sprintf("运算符 %s 后不支持引号值", op)}
		}
	}

	valPos := l.runePos
	var valBuf strings.Builder
	for !l.eof() {
		ch := l.peek()
		if unicode.IsSpace(ch) || ch == ')' {
			break
		}
		if ch == '(' {
			return token{}, &SyntaxError{Pos: l.runePos, Message: "未加引号的值中不能包含括号"}
		}
		if ch == '"' {
			return token{}, &SyntaxError{Pos: l.runePos, Message: "未加引号的值中不能包含引号"}
		}
		valBuf.WriteRune(l.advance())
	}

	return token{
		kind:   tokField,
		pos:    startPos,
		opPos:  opPos,
		valPos: valPos,
		field:  fieldName,
		op:     op,
		hasOp:  hasOp,
		val:    valBuf.String(),
	}, nil
}

// Parse parses a query string according to spec.md §6.3 into an AST.
// An empty or whitespace-only input returns (nil, nil).
func Parse(input string) (Expr, error) {
	return parseInput(input, false)
}

// ParseSearch parses a free-form search query into an AST while treating colons
// attached to non-filter prefixes (such as paper titles "QLoRA: ...", "doi:...",
// "arXiv:...", and URLs "https://...") as literal search words rather than
// unknown filter field errors. Known filter fields (tag:, year:, venue:, etc.)
// keep full filter syntax.
func ParseSearch(input string) (Expr, error) {
	return parseInput(input, true)
}

func parseInput(input string, lenientColons bool) (Expr, error) {
	l := newLexer(input, lenientColons)
	var tokens []token
	for {
		tok, err := l.nextToken()
		if err != nil {
			return nil, err
		}
		if tok.kind == tokEOF {
			break
		}
		tokens = append(tokens, tok)
	}
	if len(tokens) == 0 {
		return nil, nil
	}

	p := &parser{tokens: tokens}
	expr, err := p.parseAnd(false)
	if err != nil {
		return nil, err
	}
	if p.hasNext() {
		t := p.peek()
		if t.kind == tokRParen {
			return nil, &SyntaxError{Pos: t.pos, Message: "多余的右括号 ')'"}
		}
		return nil, &SyntaxError{Pos: t.pos, Message: "意外的语法符号"}
	}
	return expr, nil
}

type parser struct {
	tokens []token
	idx    int
	depth  int
}

func (p *parser) hasNext() bool {
	return p.idx < len(p.tokens)
}

func (p *parser) peek() token {
	return p.tokens[p.idx]
}

func (p *parser) next() token {
	t := p.tokens[p.idx]
	p.idx++
	return t
}

// Grammar (OR binds tighter than space-separated/explicit AND; parentheses override grouping):
//
//	andExpr := orExpr (("AND")? orExpr)*
//	orExpr  := unary ("OR" unary)*
//	unary   := "-" primary | primary
//	primary := "(" andExpr ")" | WORD | PHRASE | FIELD
func (p *parser) parseAnd(stopAtRParen bool) (Expr, error) {
	if p.hasNext() && p.peek().kind == tokAND {
		t := p.next()
		return nil, &SyntaxError{Pos: t.pos, Message: "运算符 AND 缺少左侧表达式"}
	}
	left, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	for p.hasNext() {
		if p.peek().kind == tokRParen {
			if stopAtRParen {
				break
			}
			return nil, &SyntaxError{Pos: p.peek().pos, Message: "多余的右括号 ')'"}
		}
		if p.peek().kind == tokAND {
			andTok := p.next()
			if !p.hasNext() || p.peek().kind == tokRParen {
				return nil, &SyntaxError{Pos: andTok.pos, Message: "运算符 AND 缺少右侧表达式"}
			}
			if p.peek().kind == tokAND {
				return nil, &SyntaxError{Pos: p.peek().pos, Message: "不能连续使用运算符 AND"}
			}
			if p.peek().kind == tokOR {
				return nil, &SyntaxError{Pos: p.peek().pos, Message: "运算符 AND 后不能直接跟 OR"}
			}
		}
		right, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		left = AndExpr{Pos: left.SpanPos(), Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseOr() (Expr, error) {
	if p.hasNext() && p.peek().kind == tokOR {
		t := p.next()
		return nil, &SyntaxError{Pos: t.pos, Message: "运算符 OR 缺少左侧表达式"}
	}
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.hasNext() && p.peek().kind == tokOR {
		orTok := p.next()
		if !p.hasNext() || p.peek().kind == tokRParen {
			return nil, &SyntaxError{Pos: orTok.pos, Message: "运算符 OR 缺少右侧表达式"}
		}
		if p.peek().kind == tokOR {
			return nil, &SyntaxError{Pos: p.peek().pos, Message: "不能连续使用运算符 OR"}
		}
		if p.peek().kind == tokAND {
			return nil, &SyntaxError{Pos: p.peek().pos, Message: "运算符 OR 后不能直接跟 AND"}
		}
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = OrExpr{Pos: orTok.pos, Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseUnary() (Expr, error) {
	if p.hasNext() && p.peek().kind == tokMinus {
		minusTok := p.next()
		if !p.hasNext() || p.peek().kind == tokRParen {
			return nil, &SyntaxError{Pos: minusTok.pos, Message: "'-' 后面缺少检索词或过滤条件"}
		}
		if p.peek().kind == tokOR {
			return nil, &SyntaxError{Pos: p.peek().pos, Message: "'-' 后面不能是运算符 OR"}
		}
		if p.peek().kind == tokAND {
			return nil, &SyntaxError{Pos: p.peek().pos, Message: "'-' 后面不能是运算符 AND"}
		}
		child, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		return NotExpr{Pos: minusTok.pos, Child: child}, nil
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (Expr, error) {
	t := p.next()
	switch t.kind {
	case tokLParen:
		if p.depth >= maxParenDepth {
			return nil, &SyntaxError{Pos: t.pos, Message: "括号嵌套层级过深"}
		}
		if !p.hasNext() {
			return nil, &SyntaxError{Pos: t.pos, Message: "括号未闭合"}
		}
		if p.peek().kind == tokRParen {
			return nil, &SyntaxError{Pos: t.pos, Message: "空括号分组"}
		}
		p.depth++
		inner, err := p.parseAnd(true)
		p.depth--
		if err != nil {
			return nil, err
		}
		if !p.hasNext() || p.peek().kind != tokRParen {
			return nil, &SyntaxError{Pos: t.pos, Message: "括号未闭合"}
		}
		p.next() // consume ')'
		return inner, nil
	case tokRParen:
		return nil, &SyntaxError{Pos: t.pos, Message: "多余的右括号 ')'"}
	case tokWord:
		return TermExpr{Pos: t.pos, Value: t.val, Phrase: false}, nil
	case tokPhrase:
		return TermExpr{Pos: t.pos, Value: t.val, Phrase: true}, nil
	case tokField:
		return buildFieldExpr(t)
	case tokOR:
		return nil, &SyntaxError{Pos: t.pos, Message: "运算符 OR 缺少左侧表达式"}
	case tokAND:
		return nil, &SyntaxError{Pos: t.pos, Message: "运算符 AND 缺少左侧表达式"}
	default:
		return nil, &SyntaxError{Pos: t.pos, Message: "意外的语法符号"}
	}
}

func buildFieldExpr(t token) (FieldExpr, error) {
	field := Field(strings.ToLower(t.field))
	switch field {
	case FieldTag, FieldAuthor, FieldVenue, FieldCollection, FieldOrigin, FieldTitle, FieldKey:
		if t.hasOp {
			return FieldExpr{}, &SyntaxError{
				Pos:     t.opPos,
				Message: fmt.Sprintf("字段 %s 不支持比较运算符 %s", field, t.op),
			}
		}
		return FieldExpr{
			Pos:   t.pos,
			Field: field,
			Value: t.val,
		}, nil

	case FieldAdded:
		return buildAddedExpr(t)

	case FieldYear:
		op := t.op
		if !t.hasOp {
			op = OpEq
		}
		n, err := strconv.Atoi(t.val)
		if err != nil || n < 0 {
			return FieldExpr{}, &SyntaxError{
				Pos:     t.valPos,
				Message: "year 的值必须是非负整数",
			}
		}
		return FieldExpr{
			Pos:    t.pos,
			Field:  field,
			Op:     op,
			HasOp:  t.hasOp,
			Value:  t.val,
			IntVal: n,
		}, nil

	case FieldRating:
		op := t.op
		if !t.hasOp {
			op = OpEq
		}
		n, err := strconv.Atoi(t.val)
		if err != nil {
			return FieldExpr{}, &SyntaxError{
				Pos:     t.valPos,
				Message: "rating 的值必须是整数",
			}
		}
		if n < 0 || n > 5 {
			return FieldExpr{}, &SyntaxError{
				Pos:     t.valPos,
				Message: "rating 的值必须在 0 到 5 之间",
			}
		}
		return FieldExpr{
			Pos:    t.pos,
			Field:  field,
			Op:     op,
			HasOp:  t.hasOp,
			Value:  t.val,
			IntVal: n,
		}, nil

	case FieldIs:
		if t.hasOp {
			return FieldExpr{}, &SyntaxError{
				Pos:     t.opPos,
				Message: fmt.Sprintf("字段 is 不支持比较运算符 %s", t.op),
			}
		}
		norm := strings.ToLower(t.val)
		switch norm {
		case "unread", "reading", "read", "flagged", "private", "draft", "needs_review", "ok", "retracted", "concern", "unfiled":
		default:
			return FieldExpr{}, &SyntaxError{
				Pos:     t.valPos,
				Message: fmt.Sprintf("不支持的 is 状态 %q（支持 unread、reading、read、flagged、private、draft、needs_review、ok、retracted、concern、unfiled）", t.val),
			}
		}
		return FieldExpr{
			Pos:   t.pos,
			Field: field,
			Value: norm,
		}, nil

	case FieldHas:
		if t.hasOp {
			return FieldExpr{}, &SyntaxError{
				Pos:     t.opPos,
				Message: fmt.Sprintf("字段 has 不支持比较运算符 %s", t.op),
			}
		}
		norm := strings.ToLower(t.val)
		switch norm {
		case "pdf", "attachment", "note", "notes", "abstract", "doi", "arxiv", "annotation", "annotations", "tag", "tags":
		default:
			return FieldExpr{}, &SyntaxError{
				Pos:     t.valPos,
				Message: fmt.Sprintf("不支持的 has 条件 %q（支持 pdf、attachment、note、annotation、tag、abstract、doi、arxiv）", t.val),
			}
		}
		return FieldExpr{
			Pos:   t.pos,
			Field: field,
			Value: norm,
		}, nil

	case FieldType:
		if t.hasOp {
			return FieldExpr{}, &SyntaxError{
				Pos:     t.opPos,
				Message: fmt.Sprintf("字段 type 不支持比较运算符 %s", t.op),
			}
		}
		norm := strings.ToLower(t.val)
		switch norm {
		case "article", "conference", "preprint", "book", "chapter", "thesis", "report", "other":
		default:
			return FieldExpr{}, &SyntaxError{
				Pos:     t.valPos,
				Message: fmt.Sprintf("不支持的文献类型 %q（支持 article、conference、preprint、book、chapter、thesis、report、other）", t.val),
			}
		}
		return FieldExpr{
			Pos:   t.pos,
			Field: field,
			Value: norm,
		}, nil

	case FieldSHA256:
		if t.hasOp {
			return FieldExpr{}, &SyntaxError{
				Pos:     t.opPos,
				Message: fmt.Sprintf("字段 sha256 不支持比较运算符 %s", t.op),
			}
		}
		norm, err := validateSHA256Prefix(t.valPos, t.val)
		if err != nil {
			return FieldExpr{}, err
		}
		return FieldExpr{
			Pos:   t.pos,
			Field: field,
			Value: norm,
		}, nil

	default:
		return FieldExpr{}, &SyntaxError{
			Pos:     t.pos,
			Message: fmt.Sprintf("不支持的过滤字段 %q", t.field),
		}
	}
}

func validateSHA256Prefix(pos int, val string) (string, error) {
	if len(val) < 8 {
		return "", &SyntaxError{
			Pos:     pos,
			Message: "sha256 前缀至少需要 8 位十六进制字符",
		}
	}
	if len(val) > 64 {
		return "", &SyntaxError{
			Pos:     pos,
			Message: "sha256 前缀长度不能超过 64 位",
		}
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return "", &SyntaxError{
				Pos:     pos,
				Message: "sha256 值必须是十六进制字符（0-9、a-f）",
			}
		}
	}
	return strings.ToLower(val), nil
}
