package sites

import (
	"strings"

	"golang.org/x/net/html"
)

// domQueryAll evaluates a subset of CSS selectors (comma-separated, descendant,
// direct child '>', adjacent sibling '+', tag, #id, .class, and [attr...]
// predicates including case-insensitive 'i' flag and :not(...)) against root.
func domQueryAll(root *html.Node, selector string) []*html.Node {
	if root == nil || strings.TrimSpace(selector) == "" {
		return nil
	}
	groups := splitSelectorGroups(selector)
	var out []*html.Node
	seen := make(map[*html.Node]bool)

	for _, grp := range groups {
		chains := parseCombinatorChain(grp)
		if len(chains) == 0 {
			continue
		}
		for c := root.FirstChild; c != nil; c = c.NextSibling {
			walkElements(c, func(n *html.Node) {
				if seen[n] {
					return
				}
				if matchSelectorChain(n, chains, len(chains)-1) {
					seen[n] = true
					out = append(out, n)
				}
			})
		}
	}
	return out
}

func domQueryFirst(root *html.Node, selector string) *html.Node {
	if root == nil || strings.TrimSpace(selector) == "" {
		return nil
	}
	groups := splitSelectorGroups(selector)
	var chainsList [][]selectorStep
	for _, grp := range groups {
		if ch := parseCombinatorChain(grp); len(ch) > 0 {
			chainsList = append(chainsList, ch)
		}
	}
	if len(chainsList) == 0 {
		return nil
	}
	var found *html.Node
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		if walkElementsUntil(c, func(n *html.Node) bool {
			for _, ch := range chainsList {
				if matchSelectorChain(n, ch, len(ch)-1) {
					found = n
					return true
				}
			}
			return false
		}) {
			break
		}
	}
	return found
}

func walkElements(n *html.Node, fn func(*html.Node)) {
	if n == nil {
		return
	}
	if n.Type == html.ElementNode {
		fn(n)
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkElements(c, fn)
	}
}

func walkElementsUntil(n *html.Node, fn func(*html.Node) bool) bool {
	if n == nil {
		return false
	}
	if n.Type == html.ElementNode {
		if fn(n) {
			return true
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if walkElementsUntil(c, fn) {
			return true
		}
	}
	return false
}

func domAttr(n *html.Node, key string) string {
	if n == nil {
		return ""
	}
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func domHasAttr(n *html.Node, key string) bool {
	if n == nil {
		return false
	}
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return true
		}
	}
	return false
}

func domText(n *html.Node) string {
	if n == nil {
		return ""
	}
	return nodeText(n)
}

func domInnerText(n *html.Node) string {
	if n == nil {
		return ""
	}
	return cleanText(nodeTextWithoutScripts(n))
}

func domTextExcluding(n *html.Node, excludeSelectors ...string) string {
	if n == nil {
		return ""
	}
	var excl []compoundSelector
	for _, s := range excludeSelectors {
		for _, grp := range splitSelectorGroups(s) {
			if grp != "" {
				excl = append(excl, parseCompoundSelector(grp))
			}
		}
	}
	var b strings.Builder
	var rec func(*html.Node)
	rec = func(cur *html.Node) {
		if cur.Type == html.ElementNode {
			tag := strings.ToLower(cur.Data)
			if tag == "script" || tag == "style" {
				return
			}
			if cur != n {
				for _, cs := range excl {
					if matchCompound(cur, cs) {
						return
					}
				}
			}
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			rec(c)
		}
	}
	rec(n)
	return cleanText(b.String())
}

type selectorStep struct {
	combinator byte // 0 (first), ' ' (descendant), '>' (child), '+' (adjacent sibling)
	compound   compoundSelector
}

type attrMatcher struct {
	name            string
	op              string // "", "=", "*=", "^=", "$=", "~="
	val             string
	caseInsensitive bool
}

type compoundSelector struct {
	tag        string
	id         string
	classes    []string
	attrs      []attrMatcher
	not        []compoundSelector
	firstChild bool
	lastChild  bool
	onlyChild  bool
	empty      bool
}

func splitSelectorGroups(sel string) []string {
	var groups []string
	var cur strings.Builder
	inQuote := byte(0)
	bracket := 0
	paren := 0
	for i := 0; i < len(sel); i++ {
		c := sel[i]
		if inQuote != 0 {
			cur.WriteByte(c)
			if c == '\\' && i+1 < len(sel) {
				i++
				cur.WriteByte(sel[i])
			} else if c == inQuote {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inQuote = c
			cur.WriteByte(c)
		case '[':
			bracket++
			cur.WriteByte(c)
		case ']':
			if bracket > 0 {
				bracket--
			}
			cur.WriteByte(c)
		case '(':
			paren++
			cur.WriteByte(c)
		case ')':
			if paren > 0 {
				paren--
			}
			cur.WriteByte(c)
		case ',':
			if bracket == 0 && paren == 0 {
				if s := strings.TrimSpace(cur.String()); s != "" {
					groups = append(groups, s)
				}
				cur.Reset()
				continue
			}
			cur.WriteByte(c)
		default:
			cur.WriteByte(c)
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		groups = append(groups, s)
	}
	return groups
}

func parseCombinatorChain(sel string) []selectorStep {
	var steps []selectorStep
	i := 0
	n := len(sel)
	var pendingComb byte

	skipWS := func() bool {
		had := false
		for i < n && (sel[i] == ' ' || sel[i] == '\t' || sel[i] == '\n' || sel[i] == '\r') {
			i++
			had = true
		}
		return had
	}

	skipWS()
	for i < n {
		start := i
		inQuote := byte(0)
		bracket := 0
		paren := 0
		for i < n {
			c := sel[i]
			if inQuote != 0 {
				if c == '\\' && i+1 < n {
					i += 2
					continue
				}
				if c == inQuote {
					inQuote = 0
				}
				i++
				continue
			}
			if c == '"' || c == '\'' {
				inQuote = c
				i++
				continue
			}
			if c == '[' {
				bracket++
				i++
				continue
			}
			if c == ']' {
				if bracket > 0 {
					bracket--
				}
				i++
				continue
			}
			if c == '(' {
				paren++
				i++
				continue
			}
			if c == ')' {
				if paren > 0 {
					paren--
				}
				i++
				continue
			}
			if bracket == 0 && paren == 0 && (c == ' ' || c == '\t' || c == '>' || c == '+') {
				break
			}
			i++
		}
		token := sel[start:i]
		if token != "" {
			steps = append(steps, selectorStep{
				combinator: pendingComb,
				compound:   parseCompoundSelector(token),
			})
			pendingComb = 0
		}
		hadWS := skipWS()
		if i < n && (sel[i] == '>' || sel[i] == '+') {
			pendingComb = sel[i]
			i++
			skipWS()
		} else if hadWS && i < n {
			pendingComb = ' '
		}
	}
	return steps
}

func parseCompoundSelector(tok string) compoundSelector {
	var cs compoundSelector
	i := 0
	n := len(tok)
	for i < n {
		switch tok[i] {
		case '#':
			i++
			start := i
			for i < n && !isSimpleBoundary(tok[i]) {
				i++
			}
			cs.id = tok[start:i]
		case '.':
			i++
			start := i
			for i < n && !isSimpleBoundary(tok[i]) {
				i++
			}
			if cls := tok[start:i]; cls != "" {
				cs.classes = append(cs.classes, cls)
			}
		case '[':
			i++
			end := findMatchingBracket(tok, i)
			cs.attrs = append(cs.attrs, parseAttrMatcher(tok[i:end]))
			i = end
			if i < n && tok[i] == ']' {
				i++
			}
		case ':':
			i++
			start := i
			for i < n && !isSimpleBoundary(tok[i]) && tok[i] != '(' {
				i++
			}
			pseudo := strings.ToLower(tok[start:i])
			if i < n && tok[i] == '(' {
				i++
				pStart := i
				depth := 1
				for i < n && depth > 0 {
					if tok[i] == '(' {
						depth++
					} else if tok[i] == ')' {
						depth--
						if depth == 0 {
							break
						}
					}
					i++
				}
				arg := strings.TrimSpace(tok[pStart:i])
				if i < n && tok[i] == ')' {
					i++
				}
				if pseudo == "not" && arg != "" {
					for _, sub := range splitSelectorGroups(arg) {
						cs.not = append(cs.not, parseCompoundSelector(sub))
					}
				}
			} else {
				switch pseudo {
				case "first-child":
					cs.firstChild = true
				case "last-child":
					cs.lastChild = true
				case "only-child":
					cs.onlyChild = true
				case "empty":
					cs.empty = true
				}
			}
		default:
			start := i
			for i < n && !isSimpleBoundary(tok[i]) {
				i++
			}
			if tag := tok[start:i]; tag != "" && tag != "*" {
				cs.tag = strings.ToLower(tag)
			}
		}
	}
	return cs
}

func isSimpleBoundary(b byte) bool {
	return b == '#' || b == '.' || b == '[' || b == ':'
}

func findMatchingBracket(s string, start int) int {
	inQuote := byte(0)
	for i := start; i < len(s); i++ {
		c := s[i]
		if inQuote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
		} else if c == ']' {
			return i
		}
	}
	return len(s)
}

func parseAttrMatcher(expr string) attrMatcher {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return attrMatcher{}
	}
	var m attrMatcher
	for _, op := range []string{"*=", "^=", "$=", "~=", "="} {
		if idx := strings.Index(expr, op); idx >= 0 {
			m.name = strings.ToLower(strings.TrimSpace(expr[:idx]))
			m.op = op
			rest := strings.TrimSpace(expr[idx+len(op):])
			if strings.HasSuffix(rest, " i") || strings.HasSuffix(rest, " I") {
				m.caseInsensitive = true
				rest = strings.TrimSpace(rest[:len(rest)-2])
			}
			if len(rest) >= 2 && ((rest[0] == '"' && rest[len(rest)-1] == '"') || (rest[0] == '\'' && rest[len(rest)-1] == '\'')) {
				rest = rest[1 : len(rest)-1]
			}
			m.val = rest
			return m
		}
	}
	m.name = strings.ToLower(expr)
	return m
}

func matchSelectorChain(n *html.Node, steps []selectorStep, idx int) bool {
	if n == nil || n.Type != html.ElementNode || idx < 0 {
		return false
	}
	if !matchCompound(n, steps[idx].compound) {
		return false
	}
	if idx == 0 {
		return true
	}
	switch steps[idx].combinator {
	case '>':
		return matchSelectorChain(n.Parent, steps, idx-1)
	case '+':
		prev := prevElementSibling(n)
		return matchSelectorChain(prev, steps, idx-1)
	case ' ':
		for p := n.Parent; p != nil && p.Type == html.ElementNode; p = p.Parent {
			if matchSelectorChain(p, steps, idx-1) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func prevElementSibling(n *html.Node) *html.Node {
	if n == nil {
		return nil
	}
	for s := n.PrevSibling; s != nil; s = s.PrevSibling {
		if s.Type == html.ElementNode {
			return s
		}
	}
	return nil
}

func nextElementSibling(n *html.Node) *html.Node {
	if n == nil {
		return nil
	}
	for s := n.NextSibling; s != nil; s = s.NextSibling {
		if s.Type == html.ElementNode {
			return s
		}
	}
	return nil
}

func isElementEmpty(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			return false
		}
		if c.Type == html.TextNode && strings.TrimSpace(c.Data) != "" {
			return false
		}
	}
	return true
}

func matchCompound(n *html.Node, cs compoundSelector) bool {
	if n == nil || n.Type != html.ElementNode {
		return false
	}
	if cs.tag != "" && !strings.EqualFold(n.Data, cs.tag) {
		return false
	}
	if cs.id != "" && domAttr(n, "id") != cs.id {
		return false
	}
	if len(cs.classes) > 0 {
		nodeClasses := strings.Fields(domAttr(n, "class"))
		for _, want := range cs.classes {
			found := false
			for _, got := range nodeClasses {
				if got == want {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	for _, am := range cs.attrs {
		if !matchAttr(n, am) {
			return false
		}
	}
	if cs.firstChild && prevElementSibling(n) != nil {
		return false
	}
	if cs.lastChild && nextElementSibling(n) != nil {
		return false
	}
	if cs.onlyChild && (prevElementSibling(n) != nil || nextElementSibling(n) != nil) {
		return false
	}
	if cs.empty && !isElementEmpty(n) {
		return false
	}
	for _, neg := range cs.not {
		if matchCompound(n, neg) {
			return false
		}
	}
	return true
}

func matchAttr(n *html.Node, am attrMatcher) bool {
	if am.name == "" {
		return false
	}
	if am.op == "" {
		return domHasAttr(n, am.name)
	}
	if !domHasAttr(n, am.name) {
		return false
	}
	got := domAttr(n, am.name)
	want := am.val
	if am.caseInsensitive {
		got = strings.ToLower(got)
		want = strings.ToLower(want)
	}
	switch am.op {
	case "=":
		return got == want
	case "*=":
		return want != "" && strings.Contains(got, want)
	case "^=":
		return want != "" && strings.HasPrefix(got, want)
	case "$=":
		return want != "" && strings.HasSuffix(got, want)
	case "~=":
		for _, tok := range strings.Fields(got) {
			if tok == want {
				return true
			}
		}
		return false
	default:
		return false
	}
}
