// Package query parses, splits, and compiles armari's library search syntax (spec.md §6.3, §9.1).
package query

import "fmt"

// SyntaxError represents a user-facing parse or validation error with its 1-based rune offset.
type SyntaxError struct {
	Pos     int
	Message string
}

// Error formats the syntax error in Chinese with its 1-based character position.
func (e *SyntaxError) Error() string {
	if e.Pos > 0 {
		return fmt.Sprintf("第 %d 个字符处语法错误：%s", e.Pos, e.Message)
	}
	return fmt.Sprintf("语法错误：%s", e.Message)
}

// CompareOp identifies a numeric comparison operator for field filters.
type CompareOp string

const (
	OpEq CompareOp = "="
	OpGt CompareOp = ">"
	OpGe CompareOp = ">="
	OpLt CompareOp = "<"
	OpLe CompareOp = "<="
)

// Field identifies a supported metadata filter field from spec.md §6.3.
type Field string

const (
	FieldTag        Field = "tag"
	FieldYear       Field = "year"
	FieldAuthor     Field = "author"
	FieldVenue      Field = "venue"
	FieldRating     Field = "rating"
	FieldIs         Field = "is"
	FieldHas        Field = "has"
	FieldType       Field = "type"
	FieldCollection Field = "collection"
	FieldSHA256     Field = "sha256"
	FieldOrigin     Field = "origin"
	FieldAdded      Field = "added"
	FieldTitle      Field = "title"
	FieldKey        Field = "key"
)

// Expr is a node in the parsed query AST.
type Expr interface {
	isExpr()
	// SpanPos returns the 1-based rune position where this expression starts.
	SpanPos() int
}

// AndExpr represents an implicit space-separated conjunction (Left AND Right).
type AndExpr struct {
	Pos   int
	Left  Expr
	Right Expr
}

func (AndExpr) isExpr()        {}
func (e AndExpr) SpanPos() int { return e.Pos }

// OrExpr represents an explicit OR disjunction (Left OR Right).
type OrExpr struct {
	Pos   int
	Left  Expr
	Right Expr
}

func (OrExpr) isExpr()        {}
func (e OrExpr) SpanPos() int { return e.Pos }

// NotExpr represents a '-' exclusion prefix applied to Child.
type NotExpr struct {
	Pos   int
	Child Expr
}

func (NotExpr) isExpr()        {}
func (e NotExpr) SpanPos() int { return e.Pos }

// TermExpr represents a bare word or quoted phrase full-text term.
type TermExpr struct {
	Pos    int
	Value  string
	Phrase bool
}

func (TermExpr) isExpr()        {}
func (e TermExpr) SpanPos() int { return e.Pos }

// FieldExpr represents a `field:value` metadata filter predicate.
type FieldExpr struct {
	Pos    int
	Field  Field
	Op     CompareOp
	Value  string
	IntVal int  // populated for numeric fields (year, rating)
	HasOp  bool // true when user explicitly wrote =, >, >=, <, <=
}

func (FieldExpr) isExpr()        {}
func (e FieldExpr) SpanPos() int { return e.Pos }

// Filter holds the SQL-compilable filter portion extracted from a query AST.
type Filter struct {
	Expr Expr
}

// Empty reports whether Filter contains no filter conditions.
func (f Filter) Empty() bool {
	return f.Expr == nil
}

// Text holds the full-text search portion extracted from a query AST.
type Text struct {
	Expr Expr
}

// Empty reports whether Text contains no search terms.
func (t Text) Empty() bool {
	return t.Expr == nil
}
