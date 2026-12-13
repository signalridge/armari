package query

import "github.com/signalridge/armari/internal/domain/ftsindex"

// ToFTSExpr converts a parsed query text expression tree into an ftsindex.Expr
// suitable for FTS5 MATCH generation or SQL compilation.
func ToFTSExpr(e Expr) ftsindex.Expr {
	switch n := e.(type) {
	case nil:
		return nil
	case TermExpr:
		return ftsindex.TermExpr{
			Term: ftsindex.Term{
				Text:   n.Value,
				Phrase: n.Phrase,
			},
		}
	case NotExpr:
		return ftsindex.NotExpr{Child: ToFTSExpr(n.Child)}
	case AndExpr:
		return ftsindex.AndExpr{Left: ToFTSExpr(n.Left), Right: ToFTSExpr(n.Right)}
	case OrExpr:
		return ftsindex.OrExpr{Left: ToFTSExpr(n.Left), Right: ToFTSExpr(n.Right)}
	default:
		return nil
	}
}
