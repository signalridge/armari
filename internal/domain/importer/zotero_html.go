package importer

import (
	"fmt"
	"strings"

	"golang.org/x/net/html"
)

// HTMLToMarkdown sanitizes Zotero rich-text HTML notes (dropping script/style/iframe
// and unsafe javascript: links) and renders clean Markdown text.
func HTMLToMarkdown(rawHTML string) string {
	trimmed := strings.TrimSpace(rawHTML)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "<") {
		return normalizeMarkdownWhitespace(trimmed)
	}

	doc, err := html.Parse(strings.NewReader(trimmed))
	if err != nil {
		return normalizeMarkdownWhitespace(trimmed)
	}

	var b strings.Builder
	renderHTMLNode(&b, doc, htmlRenderState{})
	return normalizeMarkdownWhitespace(b.String())
}

type htmlRenderState struct {
	inPre      bool
	listDepth  int
	listOrder  bool
	listIndex  int
	quoteDepth int
}

func renderHTMLNode(b *strings.Builder, n *html.Node, st htmlRenderState) {
	if n == nil {
		return
	}
	switch n.Type {
	case html.TextNode:
		if st.inPre {
			b.WriteString(n.Data)
			return
		}
		text := collapseInlineSpace(n.Data)
		if text == "" {
			return
		}
		if text == " " {
			if b.Len() == 0 {
				return
			}
			last := b.String()[b.Len()-1]
			if last == '\n' || last == ' ' || last == '\t' {
				return
			}
		}
		b.WriteString(text)

	case html.ElementNode:
		tag := strings.ToLower(n.Data)
		switch tag {
		case "script", "style", "iframe", "object", "embed", "noscript":
			// Strip active/unsafe elements completely.
			return
		case "br":
			b.WriteString("\n")
			writeQuotePrefix(b, st.quoteDepth)
			return
		case "hr":
			ensureBlankLine(b)
			b.WriteString("---\n\n")
			return
		case "h1", "h2", "h3", "h4", "h5", "h6":
			level := int(tag[1] - '0')
			ensureBlankLine(b)
			b.WriteString(strings.Repeat("#", level))
			b.WriteByte(' ')
			renderHTMLChildren(b, n, st)
			ensureBlankLine(b)
			return
		case "p", "div", "section", "article":
			if tag == "p" {
				ensureBlankLine(b)
			} else if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			writeQuotePrefix(b, st.quoteDepth)
			renderHTMLChildren(b, n, st)
			if tag == "p" {
				ensureBlankLine(b)
			} else if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			return
		case "blockquote":
			ensureBlankLine(b)
			childState := st
			childState.quoteDepth++
			writeQuotePrefix(b, childState.quoteDepth)
			renderHTMLChildren(b, n, childState)
			ensureBlankLine(b)
			return
		case "pre":
			ensureBlankLine(b)
			b.WriteString("```\n")
			childState := st
			childState.inPre = true
			renderHTMLChildren(b, n, childState)
			if !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			b.WriteString("```\n\n")
			return
		case "code":
			if st.inPre {
				renderHTMLChildren(b, n, st)
				return
			}
			var inner strings.Builder
			renderHTMLChildren(&inner, n, st)
			code := strings.TrimSpace(inner.String())
			if code != "" {
				b.WriteByte('`')
				b.WriteString(code)
				b.WriteByte('`')
			}
			return
		case "strong", "b":
			wrapInlineMarkdown(b, n, st, "**")
			return
		case "em", "i":
			wrapInlineMarkdown(b, n, st, "*")
			return
		case "del", "s", "strike":
			wrapInlineMarkdown(b, n, st, "~~")
			return
		case "a":
			href, safe := sanitizeMarkdownHref(getHTMLAttr(n, "href"))
			var label strings.Builder
			renderHTMLChildren(&label, n, st)
			text := strings.TrimSpace(label.String())
			if !safe || href == "" {
				b.WriteString(text)
				return
			}
			if text == "" || text == href {
				b.WriteString(href)
				return
			}
			fmt.Fprintf(b, "[%s](%s)", text, href)
			return
		case "ul", "ol":
			if st.listDepth == 0 {
				ensureBlankLine(b)
			} else if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			childState := st
			childState.listDepth++
			childState.listOrder = tag == "ol"
			idx := 0
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && strings.EqualFold(c.Data, "li") {
					idx++
					childState.listIndex = idx
					renderHTMLNode(b, c, childState)
				}
			}
			if st.listDepth == 0 {
				ensureBlankLine(b)
			}
			return
		case "li":
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			writeQuotePrefix(b, st.quoteDepth)
			indent := strings.Repeat("  ", maxInt(0, st.listDepth-1))
			b.WriteString(indent)
			if st.listOrder {
				fmt.Fprintf(b, "%d. ", maxInt(1, st.listIndex))
			} else {
				b.WriteString("- ")
			}
			renderHTMLChildren(b, n, st)
			if !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			return
		case "tr":
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			first := true
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && (strings.EqualFold(c.Data, "td") || strings.EqualFold(c.Data, "th")) {
					if !first {
						b.WriteString(" | ")
					}
					first = false
					var cell strings.Builder
					renderHTMLChildren(&cell, c, st)
					b.WriteString(strings.TrimSpace(cell.String()))
				}
			}
			b.WriteByte('\n')
			return
		default:
			renderHTMLChildren(b, n, st)
			return
		}
	default:
		renderHTMLChildren(b, n, st)
	}
}

func renderHTMLChildren(b *strings.Builder, n *html.Node, st htmlRenderState) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		renderHTMLNode(b, c, st)
	}
}

func wrapInlineMarkdown(b *strings.Builder, n *html.Node, st htmlRenderState, marker string) {
	var inner strings.Builder
	renderHTMLChildren(&inner, n, st)
	text := strings.TrimSpace(inner.String())
	if text == "" {
		return
	}
	b.WriteString(marker)
	b.WriteString(text)
	b.WriteString(marker)
}

func writeQuotePrefix(b *strings.Builder, depth int) {
	if depth <= 0 {
		return
	}
	s := b.String()
	if s == "" || strings.HasSuffix(s, "\n") {
		b.WriteString(strings.Repeat("> ", depth))
	}
}

func ensureBlankLine(b *strings.Builder) {
	if b.Len() == 0 {
		return
	}
	s := b.String()
	if strings.HasSuffix(s, "\n\n") {
		return
	}
	if strings.HasSuffix(s, "\n") {
		b.WriteByte('\n')
		return
	}
	b.WriteString("\n\n")
}

func collapseInlineSpace(s string) string {
	var out strings.Builder
	prevSpace := false
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' {
			if !prevSpace {
				out.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		out.WriteRune(r)
	}
	return out.String()
}

func normalizeMarkdownWhitespace(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	cleaned := make([]string, 0, len(lines))
	blankRun := 0
	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		if strings.TrimSpace(trimmed) == "" {
			if len(cleaned) == 0 {
				continue
			}
			blankRun++
			if blankRun <= 1 {
				cleaned = append(cleaned, "")
			}
			continue
		}
		blankRun = 0
		cleaned = append(cleaned, trimmed)
	}
	for len(cleaned) > 0 && cleaned[len(cleaned)-1] == "" {
		cleaned = cleaned[:len(cleaned)-1]
	}
	return strings.Join(cleaned, "\n")
}

func getHTMLAttr(n *html.Node, key string) string {
	for _, attr := range n.Attr {
		if strings.EqualFold(attr.Key, key) {
			return attr.Val
		}
	}
	return ""
}

// sanitizeMarkdownHref strips embedded ASCII control characters, enforces a
// strict allowlist of safe URL schemes (http, https, mailto, zotero), and
// escapes Markdown destination delimiters.
func sanitizeMarkdownHref(raw string) (string, bool) {
	var cleaned strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r <= 0x1F || r == 0x7F {
			continue
		}
		cleaned.WriteRune(r)
	}
	s := strings.TrimSpace(cleaned.String())
	if s == "" {
		return "", false
	}
	// Inspect scheme after stripping all ASCII whitespace to defeat obfuscation like "java script:".
	schemeCheck := strings.ToLower(strings.Join(strings.Fields(s), ""))
	allowed := strings.HasPrefix(schemeCheck, "http://") ||
		strings.HasPrefix(schemeCheck, "https://") ||
		strings.HasPrefix(schemeCheck, "mailto:") ||
		strings.HasPrefix(schemeCheck, "zotero://")
	if !allowed {
		return "", false
	}
	escaped := strings.NewReplacer(
		" ", "%20",
		"(", "%28",
		")", "%29",
		"<", "%3C",
		">", "%3E",
	).Replace(s)
	return escaped, true
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
