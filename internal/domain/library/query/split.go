package query

// Split separates a parsed query AST into metadata Filter conditions and
// full-text search Text terms (spec.md §9.1).
//
// Conjunctions (space-separated terms) distribute their filter and text
// branches into the respective outputs. If an OR expression mixes a filter
// condition with a full-text term, Split returns a SyntaxError because SQL
// filtering and FTS retrieval are combined by intersection.
func Split(ast Expr) (Filter, Text, error) {
	if ast == nil {
		return Filter{}, Text{}, nil
	}

	var filters []Expr
	var texts []Expr

	var collect func(Expr) error
	collect = func(e Expr) error {
		switch n := e.(type) {
		case nil:
			return nil
		case AndExpr:
			if err := collect(n.Left); err != nil {
				return err
			}
			return collect(n.Right)
		case FieldExpr:
			filters = append(filters, n)
			return nil
		case TermExpr:
			texts = append(texts, n)
			return nil
		case NotExpr:
			k, err := classifyPure(n.Child)
			if err != nil {
				return err
			}
			if k == exprFilter {
				filters = append(filters, n)
			} else {
				texts = append(texts, n)
			}
			return nil
		case OrExpr:
			lk, err := classifyPure(n.Left)
			if err != nil {
				return err
			}
			rk, err := classifyPure(n.Right)
			if err != nil {
				return err
			}
			if lk != rk {
				return &SyntaxError{
					Pos:     n.Pos,
					Message: "OR 两侧不能混用过滤条件与检索词",
				}
			}
			if lk == exprFilter {
				filters = append(filters, n)
			} else {
				texts = append(texts, n)
			}
			return nil
		default:
			return &SyntaxError{Pos: e.SpanPos(), Message: "未知的查询表达式节点"}
		}
	}

	if err := collect(ast); err != nil {
		return Filter{}, Text{}, err
	}

	return Filter{Expr: joinAnd(filters)}, Text{Expr: joinAnd(texts)}, nil
}

type exprKind int

const (
	exprFilter exprKind = iota + 1
	exprText
)

func classifyPure(e Expr) (exprKind, error) {
	switch n := e.(type) {
	case FieldExpr:
		return exprFilter, nil
	case TermExpr:
		return exprText, nil
	case NotExpr:
		return classifyPure(n.Child)
	case OrExpr:
		lk, err := classifyPure(n.Left)
		if err != nil {
			return 0, err
		}
		rk, err := classifyPure(n.Right)
		if err != nil {
			return 0, err
		}
		if lk != rk {
			return 0, &SyntaxError{
				Pos:     n.Pos,
				Message: "OR 两侧不能混用过滤条件与检索词",
			}
		}
		return lk, nil
	case AndExpr:
		lk, err := classifyPure(n.Left)
		if err != nil {
			return 0, err
		}
		rk, err := classifyPure(n.Right)
		if err != nil {
			return 0, err
		}
		if lk != rk {
			return 0, &SyntaxError{
				Pos:     n.Pos,
				Message: "逻辑表达式两侧不能混用过滤条件与检索词",
			}
		}
		return lk, nil
	default:
		return 0, &SyntaxError{Pos: e.SpanPos(), Message: "未知的查询表达式节点"}
	}
}

func joinAnd(exprs []Expr) Expr {
	if len(exprs) == 0 {
		return nil
	}
	cur := exprs[0]
	for _, e := range exprs[1:] {
		cur = AndExpr{Pos: cur.SpanPos(), Left: cur, Right: e}
	}
	return cur
}
