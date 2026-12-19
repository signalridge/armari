package search

import (
	"context"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

type forestHitNode struct {
	paperID    string
	doc        *scoredDoc
	node       docjson.OutlineNode
	score      float64
	paperRRF   float64
	paperAdded int64
	bestBlock  scoredBlock
	fallback   bool
}

// buildForest constructs the RIT-RAG cross-paper sub-forest directly from L2
// block scores without re-decompressing text_z (Spec §5.3):
//  1. s(v) = max_{b in v} s(b) over innermost non-refs outline nodes;
//  2. retain global Top-30 highest-scoring nodes across the candidate pool;
//  3. compute ancestor closures via outline_json Parent links;
//  4. group by paper descending, paginate, and attach highlighted excerpts with
//     lazy layout_z locators for up to top 10 displayed papers' best node.
func (s *Searcher) buildForest(
	ctx context.Context,
	l2 *l2Result,
	fusedScoreByPaper map[string]float64,
	addedAtByPaper map[string]int64,
	allowedPapers map[string]bool,
	vecHitSet map[string]bool,
	disableKeyword bool,
	terms []HighlightTerm,
	limit, offset int,
	excludePrivate bool,
) ([]ForestPaper, int, error) {
	if l2 == nil || len(l2.docsByPaper) == 0 {
		return []ForestPaper{}, 0, nil
	}

	var allNodeHits []forestHitNode
	if !disableKeyword {
		for paperID, docs := range l2.docsByPaper {
			if allowedPapers != nil && !allowedPapers[paperID] {
				continue
			}
			paperRRF := fusedScoreByPaper[paperID]
			paperAdded := addedAtByPaper[paperID]

			for _, doc := range docs {
				if len(doc.blocks) == 0 || len(doc.outline.Nodes) == 0 {
					continue
				}
				// Map each scored block to its innermost non-refs outline node and take max_b s(b).
				bestByNode := make(map[string]forestHitNode)
				for _, blk := range doc.blocks {
					if blk.score <= 0 {
						continue
					}
					nd := findInnermostNode(doc.outline.Nodes, blk.byteOff)
					if nd == nil || nd.Kind == docjson.OutlineKindRefs {
						continue
					}
					cur, ok := bestByNode[nd.ID]
					if !ok || blk.score > cur.score {
						bestByNode[nd.ID] = forestHitNode{
							paperID:    paperID,
							doc:        doc,
							node:       *nd,
							score:      blk.score,
							paperRRF:   paperRRF,
							paperAdded: paperAdded,
							bestBlock:  blk,
						}
					}
				}
				for _, nh := range bestByNode {
					allNodeHits = append(allNodeHits, nh)
				}
			}
		}
	}

	// Pure-semantic forest fallback: when DisableKeyword is true or semantic
	// hits have no lexical block overlap, surface each paper's lead Abstract/Introduction
	// (or first non-refs) outline node ordered by fused RRF score so forest is never empty.
	// Skipping the lexical block loop above when disableKeyword=true prevents mixing
	// incomparable BM25 scores (2..12) with paper RRF scores (0.01..0.06).
	if disableKeyword || (len(allNodeHits) == 0 && len(vecHitSet) > 0) {
		hasLexNode := make(map[string]bool, len(allNodeHits))
		for _, nh := range allNodeHits {
			hasLexNode[nh.paperID] = true
		}
		for paperID, docs := range l2.docsByPaper {
			if allowedPapers != nil && !allowedPapers[paperID] {
				continue
			}
			if hasLexNode[paperID] {
				continue
			}
			if !disableKeyword && !vecHitSet[paperID] {
				continue
			}
			paperRRF := fusedScoreByPaper[paperID]
			paperAdded := addedAtByPaper[paperID]
			for _, doc := range docs {
				if len(doc.outline.Nodes) == 0 {
					continue
				}
				lead := findLeadContentOutlineNode(doc.outline.Nodes)
				if lead == nil {
					for i := range doc.outline.Nodes {
						if doc.outline.Nodes[i].Kind != docjson.OutlineKindRefs && doc.outline.Nodes[i].Len > 0 {
							lead = &doc.outline.Nodes[i]
							break
						}
					}
				}
				if lead == nil {
					continue
				}
				off := clampInt(lead.Off, 0, len(doc.text))
				end := clampInt(lead.Off+lead.Len, off, len(doc.text))
				lineIdx := 0
				if off > 0 {
					lineIdx = strings.Count(doc.text[:off], "\n")
				}
				// Advance past a leading heading line when the section has body text
				// so the fallback snippet and locator point at the lead body line.
				snipOff := off
				if nl := strings.IndexByte(doc.text[off:end], '\n'); nl >= 0 && off+nl+1 < end {
					snipOff = off + nl + 1
					lineIdx++
				}
				snipEnd := end
				if nl := strings.IndexByte(doc.text[snipOff:end], '\n'); nl >= 0 {
					snipEnd = snipOff + nl
				}
				byteLen := clampUTF8PrefixBytes(doc.text[snipOff:snipEnd], 400)
				blk := scoredBlock{lineIdx: lineIdx, byteOff: snipOff, byteLen: byteLen}
				allNodeHits = append(allNodeHits, forestHitNode{
					paperID:    paperID,
					doc:        doc,
					node:       *lead,
					score:      paperRRF,
					paperRRF:   paperRRF,
					paperAdded: paperAdded,
					bestBlock:  blk,
					fallback:   true,
				})
				break
			}
		}
	}

	if len(allNodeHits) == 0 {
		return []ForestPaper{}, 0, nil
	}

	// Global Top-30 nodes across the candidate pool.
	sort.Slice(allNodeHits, func(i, j int) bool {
		if allNodeHits[i].score != allNodeHits[j].score {
			return allNodeHits[i].score > allNodeHits[j].score
		}
		if allNodeHits[i].paperRRF != allNodeHits[j].paperRRF {
			return allNodeHits[i].paperRRF > allNodeHits[j].paperRRF
		}
		if allNodeHits[i].paperAdded != allNodeHits[j].paperAdded {
			return allNodeHits[i].paperAdded > allNodeHits[j].paperAdded
		}
		if allNodeHits[i].paperID != allNodeHits[j].paperID {
			return allNodeHits[i].paperID < allNodeHits[j].paperID
		}
		return allNodeHits[i].node.Off < allNodeHits[j].node.Off
	})
	if len(allNodeHits) > forestTopNodes {
		allNodeHits = allNodeHits[:forestTopNodes]
	}

	// Group Top-30 nodes by paper (selecting the highest-scoring attachment per paper).
	type paperGroup struct {
		paperID    string
		bestDoc    *scoredDoc
		maxScore   float64
		paperRRF   float64
		paperAdded int64
		bestNodeID string
		hitByNode  map[string]forestHitNode
	}
	groups := make(map[string]*paperGroup)
	for _, nh := range allNodeHits {
		g, ok := groups[nh.paperID]
		if !ok {
			g = &paperGroup{
				paperID:    nh.paperID,
				bestDoc:    nh.doc,
				maxScore:   nh.score,
				paperRRF:   nh.paperRRF,
				paperAdded: nh.paperAdded,
				bestNodeID: nh.node.ID,
				hitByNode:  make(map[string]forestHitNode),
			}
			groups[nh.paperID] = g
		}
		if nh.doc.attachmentID != g.bestDoc.attachmentID {
			continue
		}
		if cur, exists := g.hitByNode[nh.node.ID]; !exists || nh.score > cur.score {
			g.hitByNode[nh.node.ID] = nh
		}
		if nh.score > g.maxScore {
			g.maxScore = nh.score
			g.bestNodeID = nh.node.ID
		}
	}

	rankedGroups := make([]*paperGroup, 0, len(groups))
	for _, g := range groups {
		rankedGroups = append(rankedGroups, g)
	}
	sort.Slice(rankedGroups, func(i, j int) bool {
		if rankedGroups[i].maxScore != rankedGroups[j].maxScore {
			return rankedGroups[i].maxScore > rankedGroups[j].maxScore
		}
		if rankedGroups[i].paperRRF != rankedGroups[j].paperRRF {
			return rankedGroups[i].paperRRF > rankedGroups[j].paperRRF
		}
		if rankedGroups[i].paperAdded != rankedGroups[j].paperAdded {
			return rankedGroups[i].paperAdded > rankedGroups[j].paperAdded
		}
		return rankedGroups[i].paperID < rankedGroups[j].paperID
	})

	total := len(rankedGroups)
	if offset >= total {
		return []ForestPaper{}, total, nil
	}
	end := min(offset+limit, total)
	pageGroups := rankedGroups[offset:end]

	paperIDs := make([]string, len(pageGroups))
	snippetSeqs := make([]int64, 0, min(len(pageGroups), forestSnippetTopPapers))
	for i, g := range pageGroups {
		paperIDs[i] = g.paperID
		if i < forestSnippetTopPapers {
			snippetSeqs = append(snippetSeqs, g.bestDoc.seq)
		}
	}

	metaMap, err := s.loadPaperDetails(ctx, paperIDs, excludePrivate)
	if err != nil {
		return nil, 0, err
	}
	allAtts, err := s.loadAllPaperAttachments(ctx, paperIDs, excludePrivate)
	if err != nil {
		return nil, 0, err
	}
	layoutsBySeq, err := s.loadDecodedLayoutsBySeq(ctx, snippetSeqs)
	if err != nil {
		return nil, 0, err
	}

	out := make([]ForestPaper, 0, len(pageGroups))
	for idx, g := range pageGroups {
		pm, ok := metaMap[g.paperID]
		if !ok {
			continue
		}

		// Compute ancestor closure using outline_json Parent pointers.
		nodeByID := make(map[string]docjson.OutlineNode, len(g.bestDoc.outline.Nodes))
		for _, n := range g.bestDoc.outline.Nodes {
			nodeByID[n.ID] = n
		}
		included := make(map[string]bool, len(g.hitByNode)*2)
		for nid := range g.hitByNode {
			cur := nid
			for depth := 0; cur != "" && depth < 16; depth++ {
				if included[cur] {
					break
				}
				nd, exists := nodeByID[cur]
				if !exists {
					break
				}
				included[cur] = true
				cur = nd.Parent
			}
		}

		// Preserve outline tree order for included nodes.
		var forestNodes []ForestNode
		for _, nd := range g.bestDoc.outline.Nodes {
			if !included[nd.ID] {
				continue
			}
			nh, hasHit := g.hitByNode[nd.ID]
			fn := ForestNode{
				ID:     nd.ID,
				Title:  nd.Title,
				Level:  nd.Level,
				Parent: nd.Parent,
				Kind:   nd.Kind,
				Pages:  nd.Pages,
				PageLabels: [2]string{
					pageLabelFor(g.bestDoc.outline.Pages, nd.Pages[0]),
					pageLabelFor(g.bestDoc.outline.Pages, nd.Pages[1]),
				},
				Tokens:    nd.Tokens,
				Hash:      nd.Hash,
				DirectHit: hasHit && !nh.fallback,
			}
			if hasHit {
				fn.Score = nh.score
				if idx < forestSnippetTopPapers && nd.ID == g.bestNodeID {
					snip := s.buildBlockSnippet(g.bestDoc, nh.bestBlock, layoutsBySeq[g.bestDoc.seq], terms)
					fn.Snippet = &snip
				}
			}
			forestNodes = append(forestNodes, fn)
		}

		attList := allAtts[g.paperID]
		summaries := make([]AttachmentSummary, 0, len(attList))
		for _, a := range attList {
			summaries = append(summaries, AttachmentSummary{ID: a.ID, Role: a.Role})
		}

		out = append(out, ForestPaper{
			PaperID:       pm.id,
			CitationKey:   pm.citationKey,
			Title:         pm.title,
			Authors:       pm.authors,
			Year:          pm.year,
			Venue:         pm.venue,
			Retracted:     pm.retracted,
			CitationCount: pm.citationCount,
			AttachmentID:  g.bestDoc.attachmentID,
			Attachments:   summaries,
			Score:         g.maxScore,
			Nodes:         forestNodes,
		})
	}

	return out, total, nil
}

func (s *Searcher) buildBlockSnippet(
	doc *scoredDoc,
	blk scoredBlock,
	layout []docjson.LayoutBlock,
	terms []HighlightTerm,
) Snippet {
	blockText := ""
	if blk.byteOff >= 0 && blk.byteOff+blk.byteLen <= len(doc.text) {
		blockText = doc.text[blk.byteOff : blk.byteOff+blk.byteLen]
	}

	// Small table inline (<= 900 tokens) per Spec §5.3.
	var lb *docjson.LayoutBlock
	if blk.lineIdx >= 0 && blk.lineIdx < len(layout) {
		lb = &layout[blk.lineIdx]
	}
	var snip Snippet
	if lb != nil && lb.Type == docjson.BlockTable && lb.TableID != "" {
		for _, tbl := range doc.outline.Tables {
			if tbl.ID == lb.TableID && tbl.Tokens <= smallTableInlineMaxTokens && tbl.Off >= 0 && tbl.Off+tbl.Len <= len(doc.text) {
				tblText := doc.text[tbl.Off : tbl.Off+tbl.Len]
				snip = Snippet{
					Text:       tblText,
					Highlights: ComputeTextHighlights(tblText, terms),
				}
				break
			}
		}
	}
	if snip.Text == "" {
		snip = BuildSnippet(blockText, terms, s.snippetMaxRunes)
	}

	if lb != nil {
		var rects []model.Rect
		if lb.Rect != nil {
			rects = []model.Rect{*lb.Rect}
		}
		snip.Locator = &model.Locator{
			AttachmentID: doc.attachmentID,
			SHA256:       doc.sha256,
			PageIndex:    lb.Page,
			PageLabel:    pageLabelFor(doc.outline.Pages, lb.Page),
			Rects:        rects,
			Quote:        truncateRunes(snip.Text, 200),
		}
	}
	return snip
}

func truncateRunes(s string, maxRunes int) string {
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes])
}

// clampUTF8PrefixBytes returns the largest byte length <= maxBytes that ends on
// a valid UTF-8 rune boundary in s.
func clampUTF8PrefixBytes(s string, maxBytes int) int {
	if maxBytes <= 0 || len(s) == 0 {
		return 0
	}
	if len(s) <= maxBytes {
		return len(s)
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}
