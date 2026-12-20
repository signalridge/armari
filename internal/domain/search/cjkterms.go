package search

import (
	_ "embed"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// A single Japanese or Chinese term ("強化学習", "扩散模型") is a poor query for the
// fast profile's static embeddings: with two or three tokens the vector lands near
// unrelated CJK text instead of the English papers about the topic, and the
// keyword leg cannot cross scripts at all. When a
// query token is an entry of a small curated glossary, it is rewritten to
// `term OR "english phrase" ...` so the keyword leg also matches the English text
// and the semantic text carries the English words next to the original term.
// With several tokens the query is expanded the same way only when every
// token is a glossary term. Anything else (operators, field filters, quotes, any
// token outside the glossary) is left untouched.

//go:embed cjkterms.tsv
var cjkTermsTSV string

// maxCJKTermForms caps the glossary so it stays a reviewable, curated list.
const maxCJKTermForms = 300

var cjkTerms = sync.OnceValue(func() map[string][]string {
	return parseCJKTerms(cjkTermsTSV)
})

// parseCJKTerms reads the glossary: tab-separated "ja forms<TAB>zh forms<TAB>english
// forms" lines with "|" between forms, "-" for none, and "#" comments.
func parseCJKTerms(tsv string) map[string][]string {
	out := make(map[string][]string)
	for _, line := range strings.Split(tsv, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) != 3 {
			continue
		}
		var english []string
		for _, e := range strings.Split(cols[2], "|") {
			if e = strings.TrimSpace(e); e != "" {
				english = append(english, e)
			}
		}
		if len(english) == 0 {
			continue
		}
		for _, col := range cols[:2] {
			if col == "-" {
				continue
			}
			for _, form := range strings.Split(col, "|") {
				if key := cjkTermKey(form); key != "" {
					out[key] = english
				}
			}
		}
	}
	return out
}

// cjkTermKey normalises a glossary key or query (NFKC, trimmed, lower-case) and
// returns "" unless it is one bare term: CJK letters plus at most ASCII letters,
// digits and the katakana marks ー・, with no spaces, quotes, operators or filters.
func cjkTermKey(s string) string {
	s = strings.ToLower(norm.NFKC.String(strings.TrimSpace(s)))
	cjk := false
	for _, r := range s {
		switch {
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana):
			cjk = true
		case r == 'ー' || r == '・' || r == '々':
		case r < 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r)):
		default:
			return ""
		}
	}
	if !cjk {
		return ""
	}
	return s
}

// expandCJKQuery rewrites a query that is plain space-separated tokens when EVERY
// token is a glossary term: each becomes `(term OR "english" ...)`, AND-ed together. A query that is exactly one term becomes
// `term OR "english" ...` without parentheses. Queries with quotes, parentheses,
// field filters, negation, the OR operator, or any token that is not a glossary term
// return ok == false and are used unchanged: expanding only some tokens helped
// mixed queries but cost recall on held-out queries.
func expandCJKQuery(raw string) (string, bool) {
	toks := strings.Fields(raw)
	if len(toks) == 0 {
		return "", false
	}
	out := make([]string, len(toks))
	hits := 0
	termCount := 0
	for i, tok := range toks {
		if tok == "AND" {
			if i == 0 || i == len(toks)-1 || toks[i-1] == "AND" {
				return "", false
			}
			out[i] = "AND"
			continue
		}
		termCount++
		if strings.ContainsAny(tok, `"():`) || strings.HasPrefix(tok, "-") || tok == "OR" {
			return "", false
		}
		key := cjkTermKey(tok)
		english, known := cjkTerms()[key]
		if key == "" || !known {
			out[i] = tok
			continue
		}
		hits++
		var b strings.Builder
		if len(toks) > 1 {
			b.WriteByte('(')
		}
		b.WriteString(key)
		for _, e := range english {
			b.WriteString(` OR "`)
			b.WriteString(e)
			b.WriteByte('"')
		}
		if len(toks) > 1 {
			b.WriteByte(')')
		}
		out[i] = b.String()
	}
	if hits == 0 || hits != termCount {
		return "", false
	}
	return strings.Join(out, " "), true
}
