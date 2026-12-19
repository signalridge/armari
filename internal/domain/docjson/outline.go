package docjson

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/model"
)

// OutlineNode kind constants stored in paper_docs.outline_json.
const (
	OutlineKindSection = "section"
	OutlineKindTable   = "table"
	OutlineKindRefs    = "refs"
	OutlineKindPage    = "page"
)

// OutlinePage records the printed page label for a 0-based physical page.
type OutlinePage struct {
	Label   string `json:"label"`
	Garbled bool   `json:"garbled,omitempty"`
}

// OutlineTable indexes a structured table inside text_z.
type OutlineTable struct {
	ID      string `json:"id"`
	Page    int    `json:"page"` // 0-based page index.
	Caption string `json:"caption,omitempty"`
	Rows    int    `json:"rows"`
	Off     int    `json:"off"`
	Len     int    `json:"len"`
	Tokens  int    `json:"tokens"`
	Hash    string `json:"hash"`
}

// OutlineNode represents one structural node in outline_json whose [Off, Off+Len)
// byte interval slices directly into the decompressed text_z payload.
type OutlineNode struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Level  int    `json:"level"`
	Parent string `json:"parent"`
	Kind   string `json:"kind"`
	Pages  [2]int `json:"pages"` // Inclusive [start, end] 0-based page indices.
	Off    int    `json:"off"`
	Len    int    `json:"len"`
	Tokens int    `json:"tokens"`
	Hash   string `json:"hash"`
}

// Outline is the compact uncompressed structure index persisted in
// paper_docs.outline_json.
type Outline struct {
	Pages  []OutlinePage  `json:"pages"`
	Tables []OutlineTable `json:"tables,omitempty"`
	Nodes  []OutlineNode  `json:"nodes"`
}

// LayoutBlock aligns 1:1 with each newline-delimited line of text_z, providing
// lazy locator resolution without decompressing layout_z during L2 scoring.
type LayoutBlock struct {
	Type    string      `json:"type"`
	Page    int         `json:"page"` // 0-based physical page index.
	Rect    *model.Rect `json:"bbox,omitempty"`
	TableID string      `json:"tableId,omitempty"`
}

// BuiltTextAndOutline holds the complete derived representation of a DocJSON
// Document ready for paper_docs and paper_body_fts persistence.
type BuiltTextAndOutline struct {
	Outline      Outline
	Text         string        // Newline-separated lines aligned 1:1 with Layout.
	Layout       []LayoutBlock // Same length as lines in Text.
	HeadingsText string        // Newline-separated section headings for paper_body_fts.headings.
	BodyText     string        // Non-reference body text for paper_body_fts.body.
	BodyHash     string        // SHA-256 hex digest of BodyText (reference-invariant).
}

type emittedBlock struct {
	block   Block
	page    int
	off     int
	length  int
	tableID string
}

type rawOutlineNode struct {
	id         string
	title      string
	level      int
	parent     string
	kind       string
	startPage  int
	endPage    int
	off        int
	end        int
	hasContent bool
}

// BuildTextAndOutline deterministically converts any DocJSON Document into
// newline-aligned text, layout metadata, compact outline_json, FTS texts, and
// a reference-invariant body hash.
func BuildTextAndOutline(doc *Document) BuiltTextAndOutline {
	if doc == nil {
		return BuiltTextAndOutline{}
	}

	outPages := make([]OutlinePage, len(doc.Pages))
	for i, p := range doc.Pages {
		lbl := strings.TrimSpace(p.Label)
		if lbl == "" {
			lbl = strconv.Itoa(p.Index + 1)
		}
		outPages[i] = OutlinePage{Label: lbl, Garbled: p.Garbled}
	}

	var (
		lines        []string
		layout       []LayoutBlock
		tables       []OutlineTable
		headingsText []string
		bodyText     []string
		byteCursor   int
	)

	emitted := make([]emittedBlock, 0, len(doc.Blocks))

	appendLine := func(line string, lb LayoutBlock) (int, int) {
		if len(lines) > 0 {
			byteCursor++ // '\n' separator
		}
		start := byteCursor
		lines = append(lines, line)
		layout = append(layout, lb)
		byteCursor += len(line)
		return start, len(line)
	}

	tableSeq := 0
	for i, blk := range doc.Blocks {
		raw := strings.TrimSpace(blk.Text)
		if blk.Type == BlockTable && strings.TrimSpace(blk.Markdown) != "" {
			raw = strings.TrimSpace(blk.Markdown)
		}
		if raw == "" {
			continue
		}

		pageIdx := 0
		var rect *model.Rect
		if len(blk.Spans) > 0 {
			pageIdx = blk.Spans[0].Page
			if blk.Spans[0].Rect != nil {
				r := *blk.Spans[0].Rect
				rect = &r
			}
		}

		var tableID string
		if blk.Type == BlockTable {
			tableSeq++
			tableID = fmt.Sprintf("t%02d", tableSeq)
		}

		// Normalize line endings and emit one layout entry per line so
		// len(strings.Split(Text, "\n")) == len(Layout) always holds.
		raw = strings.ReplaceAll(raw, "\r\n", "\n")
		raw = strings.ReplaceAll(raw, "\r", "\n")
		parts := strings.Split(raw, "\n")

		blockStart := -1
		blockEnd := 0
		for _, part := range parts {
			part = strings.TrimRight(part, " \t")
			if part == "" {
				continue
			}
			s, n := appendLine(part, LayoutBlock{
				Type:    blk.Type,
				Page:    pageIdx,
				Rect:    rect,
				TableID: tableID,
			})
			if blockStart < 0 {
				blockStart = s
			}
			blockEnd = s + n
		}
		if blockStart < 0 {
			continue
		}
		blockLen := blockEnd - blockStart

		if blk.Type == BlockHeading {
			headingsText = append(headingsText, strings.TrimSpace(blk.Text))
		}
		if blk.Type != BlockReference {
			bodyText = append(bodyText, raw)
		}

		if blk.Type == BlockTable {
			caption := findAdjacentTableCaption(doc.Blocks, i)
			rows := countMarkdownTableRows(raw)
			tables = append(tables, OutlineTable{
				ID:      tableID,
				Page:    pageIdx,
				Caption: caption,
				Rows:    rows,
				Off:     blockStart,
				Len:     blockLen,
				Tokens:  EstimateTokens(raw),
				Hash:    shortHash8(raw),
			})
		}

		emitted = append(emitted, emittedBlock{
			block:   blk,
			page:    pageIdx,
			off:     blockStart,
			length:  blockLen,
			tableID: tableID,
		})
	}

	fullText := strings.Join(lines, "\n")
	bodyJoined := strings.Join(bodyText, "\n")
	sum := sha256.Sum256([]byte(bodyJoined))
	bodyHash := hex.EncodeToString(sum[:])

	nodes := buildOutlineNodes(emitted, fullText, outPages)

	return BuiltTextAndOutline{
		Outline: Outline{
			Pages:  outPages,
			Tables: tables,
			Nodes:  nodes,
		},
		Text:         fullText,
		Layout:       layout,
		HeadingsText: strings.Join(headingsText, "\n"),
		BodyText:     bodyJoined,
		BodyHash:     bodyHash,
	}
}

func buildOutlineNodes(emitted []emittedBlock, fullText string, pages []OutlinePage) []OutlineNode {
	if len(emitted) == 0 {
		return nil
	}

	// Detect whether any explicit headings or structured section paths exist.
	hasSections := false
	for _, e := range emitted {
		if e.block.Type == BlockHeading || len(e.block.SectionPath) > 0 {
			hasSections = true
			break
		}
	}

	if !hasSections {
		return buildPageFallbackNodes(emitted, fullText, pages)
	}

	var nodes []rawOutlineNode
	type stackEntry struct {
		idx   int
		level int
	}
	var stack []stackEntry
	nodeSeq := 0

	newNode := func(title string, level int, kind string, page, off, end int) int {
		nodeSeq++
		if level < 1 {
			level = 1
		}
		if kind == OutlineKindRefs {
			level = 1
		}
		for len(stack) > 0 && stack[len(stack)-1].level >= level {
			stack = stack[:len(stack)-1]
		}
		parentID := ""
		if len(stack) > 0 && kind != OutlineKindRefs {
			parentID = nodes[stack[len(stack)-1].idx].id
		}
		idx := len(nodes)
		nodes = append(nodes, rawOutlineNode{
			id:         fmt.Sprintf("s%04d", nodeSeq),
			title:      title,
			level:      level,
			parent:     parentID,
			kind:       kind,
			startPage:  page,
			endPage:    page,
			off:        off,
			end:        end,
			hasContent: true,
		})
		stack = append(stack, stackEntry{idx: idx, level: level})
		return idx
	}

	curIdx := -1
	inRefs := false

	for _, e := range emitted {
		eEnd := e.off + e.length
		if e.block.Type == BlockReference {
			if !inRefs {
				curIdx = newNode("References", 1, OutlineKindRefs, e.page, e.off, eEnd)
				inRefs = true
			} else if curIdx >= 0 {
				extendRawNode(&nodes[curIdx], e.page, eEnd)
			}
			continue
		}
		if inRefs {
			// Leaving References: pop the refs node off the ancestor stack so
			// post-references content (e.g., Appendix headings of any level or
			// back-matter paragraphs) is neither swallowed into References nor
			// parented underneath it.
			inRefs = false
			stack = stack[:0]
			curIdx = -1
		}

		if e.block.Type == BlockHeading {
			lvl := e.block.Level
			if lvl <= 0 {
				lvl = len(e.block.SectionPath)
			}
			if lvl <= 0 {
				lvl = 1
			}
			title := strings.TrimSpace(e.block.Text)
			if title == "" {
				title = "Section"
			}
			curIdx = newNode(title, lvl, OutlineKindSection, e.page, e.off, eEnd)
			continue
		}

		// Non-heading block before any heading (e.g. Title / Abstract preamble)
		// or after References with no explicit heading.
		if curIdx < 0 {
			title := "Front Matter"
			if len(nodes) > 0 {
				title = "Back Matter"
			}
			if len(e.block.SectionPath) > 0 && strings.TrimSpace(e.block.SectionPath[0]) != "" {
				title = strings.TrimSpace(e.block.SectionPath[0])
			}
			curIdx = newNode(title, 1, OutlineKindSection, e.page, e.off, eEnd)
			continue
		}

		// Extend current node and all ancestor containers so parent off/len
		// spans its entire subtree cleanly.
		for _, st := range stack {
			extendRawNode(&nodes[st.idx], e.page, eEnd)
		}
	}

	out := make([]OutlineNode, 0, len(nodes))
	for _, rn := range nodes {
		if rn.off < 0 {
			rn.off = 0
		}
		if rn.end > len(fullText) {
			rn.end = len(fullText)
		}
		if rn.end < rn.off {
			rn.end = rn.off
		}
		slice := fullText[rn.off:rn.end]
		out = append(out, OutlineNode{
			ID:     rn.id,
			Title:  rn.title,
			Level:  rn.level,
			Parent: rn.parent,
			Kind:   rn.kind,
			Pages:  [2]int{rn.startPage, rn.endPage},
			Off:    rn.off,
			Len:    rn.end - rn.off,
			Tokens: EstimateTokens(slice),
			Hash:   shortHash8(slice),
		})
	}
	return mergeSamePageMicroSiblings(out, fullText)
}

func extendRawNode(n *rawOutlineNode, page, end int) {
	if page < n.startPage {
		n.startPage = page
	}
	if page > n.endPage {
		n.endPage = page
	}
	if end > n.end {
		n.end = end
	}
}

// mergeSamePageMicroSiblings performs lightweight merge_same_page consolidation
// (Spec §5.2): collapses duplicate-titled or empty micro-stub leaf siblings on
// the exact same page without erasing distinct academic headings.
func mergeSamePageMicroSiblings(nodes []OutlineNode, fullText string) []OutlineNode {
	if len(nodes) < 2 {
		return nodes
	}
	hasChildren := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if n.Parent != "" {
			hasChildren[n.Parent] = true
		}
	}

	out := make([]OutlineNode, 0, len(nodes))
	for _, cur := range nodes {
		if len(out) > 0 {
			prev := &out[len(out)-1]
			sameParent := prev.Parent == cur.Parent
			sameSinglePage := prev.Pages[0] == prev.Pages[1] && cur.Pages[0] == cur.Pages[1] && prev.Pages[0] == cur.Pages[0]
			bothLeaves := !hasChildren[prev.ID] && !hasChildren[cur.ID]
			sameKind := prev.Kind == cur.Kind && cur.Kind == OutlineKindSection
			dupOrMicro := strings.EqualFold(prev.Title, cur.Title) || (prev.Tokens < 20 && cur.Tokens < 20 && prev.Level == cur.Level && prev.Level >= 3)
			if sameParent && sameSinglePage && bothLeaves && sameKind && dupOrMicro {
				newEnd := cur.Off + cur.Len
				if newEnd > prev.Off+prev.Len {
					prev.Len = newEnd - prev.Off
				}
				if prev.Off >= 0 && prev.Off+prev.Len <= len(fullText) {
					slice := fullText[prev.Off : prev.Off+prev.Len]
					prev.Tokens = EstimateTokens(slice)
					prev.Hash = shortHash8(slice)
				}
				continue
			}
		}
		out = append(out, cur)
	}
	return out
}

func buildPageFallbackNodes(emitted []emittedBlock, fullText string, pages []OutlinePage) []OutlineNode {
	type pageSpan struct {
		page int
		off  int
		end  int
	}
	var spans []pageSpan
	byPage := make(map[int]int)
	for _, e := range emitted {
		idx, ok := byPage[e.page]
		if !ok {
			byPage[e.page] = len(spans)
			spans = append(spans, pageSpan{page: e.page, off: e.off, end: e.off + e.length})
		} else if e.off+e.length > spans[idx].end {
			spans[idx].end = e.off + e.length
		}
	}

	out := make([]OutlineNode, 0, len(spans))
	for i, sp := range spans {
		lbl := strconv.Itoa(sp.page + 1)
		if sp.page >= 0 && sp.page < len(pages) && pages[sp.page].Label != "" {
			lbl = pages[sp.page].Label
		}
		if sp.end > len(fullText) {
			sp.end = len(fullText)
		}
		slice := fullText[sp.off:sp.end]
		out = append(out, OutlineNode{
			ID:     fmt.Sprintf("p%04d", i+1),
			Title:  "Page " + lbl,
			Level:  1,
			Parent: "",
			Kind:   OutlineKindPage,
			Pages:  [2]int{sp.page, sp.page},
			Off:    sp.off,
			Len:    sp.end - sp.off,
			Tokens: EstimateTokens(slice),
			Hash:   shortHash8(slice),
		})
	}
	return out
}

func findAdjacentTableCaption(blocks []Block, idx int) string {
	for _, off := range []int{-1, 1} {
		j := idx + off
		if j < 0 || j >= len(blocks) {
			continue
		}
		b := blocks[j]
		if b.Type == BlockCaption {
			return strings.TrimSpace(b.Text)
		}
		if b.Type == BlockParagraph {
			t := strings.TrimSpace(b.Text)
			low := strings.ToLower(t)
			if strings.HasPrefix(low, "table ") || strings.HasPrefix(low, "tab. ") || strings.HasPrefix(t, "表") {
				if utf8.RuneCountInString(t) <= 300 {
					return t
				}
			}
		}
	}
	return ""
}

func countMarkdownTableRows(md string) int {
	n := 0
	for _, line := range strings.Split(md, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		// Exclude markdown alignment separator row ("| --- | --- |").
		stripped := strings.Trim(t, "| :-")
		if stripped == "" {
			continue
		}
		n++
	}
	return n
}

// EstimateTokens approximates token count for both Latin and CJK text without
// requiring an external tokenizer.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	words := 0
	cjk := 0
	inWord := false
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF || r >= 0x3400 && r <= 0x4DBF || r >= 0x3040 && r <= 0x30FF {
			cjk++
			inWord = false
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			inWord = false
			continue
		}
		if !inWord {
			words++
			inWord = true
		}
	}
	est := int(float64(words)*1.3) + cjk
	if est == 0 && strings.TrimSpace(s) != "" {
		return 1
	}
	return est
}

func shortHash8(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}
