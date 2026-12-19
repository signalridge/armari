package search

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
)

// Outline returns uncompressed outline_json trees, table inventories, and page
// labels for a paper's PDF attachments without decompressing text_z or layout_z
// (Spec §5.4).
func (s *Searcher) Outline(ctx context.Context, req OutlineRequest) (*OutlineResult, error) {
	if strings.TrimSpace(req.PaperID) == "" {
		return nil, ErrPaperNotFound
	}
	pm, err := s.loadVisiblePaperHeader(ctx, req.PaperID, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT a.id, a.role, a.sha256,
			COALESCE(d.parser, ''), COALESCE(d.parser_version, ''),
			COALESCE(d.status, 'unindexed'), COALESCE(d.has_garbled_pages, 0),
			COALESCE(d.page_count, COALESCE(a.page_count, 0)),
			COALESCE(d.outline_json, '{}')
		FROM attachments a
		LEFT JOIN paper_docs d ON d.attachment_id = a.id
		WHERE a.paper_id = ? AND a.content_type = 'application/pdf'`
	args := []any{req.PaperID}
	if strings.TrimSpace(req.AttachmentID) != "" {
		query += ` AND a.id = ?`
		args = append(args, strings.TrimSpace(req.AttachmentID))
	}
	query += ` ORDER BY CASE a.role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END ASC, a.added_at ASC, a.id ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search: query outline: %w", err)
	}
	defer rows.Close()

	var atts []AttachmentOutline
	for rows.Next() {
		var ao AttachmentOutline
		var garbledInt int
		var outlineRaw string
		if err := rows.Scan(
			&ao.AttachmentID, &ao.Role, &ao.SHA256,
			&ao.Parser, &ao.ParserVersion, &ao.Status, &garbledInt,
			&ao.PageCount, &outlineRaw,
		); err != nil {
			return nil, fmt.Errorf("search: scan outline: %w", err)
		}
		ao.HasGarbledPages = garbledInt != 0
		if outlineRaw != "" && outlineRaw != "{}" {
			var parsed docjson.Outline
			if err := json.Unmarshal([]byte(outlineRaw), &parsed); err == nil {
				ao.Pages = parsed.Pages
				ao.Tables = parsed.Tables
				if req.MaxDepth > 0 {
					for _, n := range parsed.Nodes {
						if n.Level <= req.MaxDepth {
							ao.Nodes = append(ao.Nodes, n)
						}
					}
				} else {
					ao.Nodes = parsed.Nodes
				}
			}
		}
		atts = append(atts, ao)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate outline: %w", err)
	}
	if strings.TrimSpace(req.AttachmentID) != "" && len(atts) == 0 {
		return nil, ErrAttachmentNotFound
	}

	return &OutlineResult{
		PaperID:     pm.id,
		Title:       pm.title,
		CitationKey: pm.citationKey,
		Attachments: atts,
	}, nil
}

// GetContent reads a section node, 1-based page range, structured table, or
// paginated full text from paper_docs.text_z. When the requested content's
// 8-hex hash is present in req.Known, it returns Unchanged=true (and skips
// text_z decompression for node and table requests) (Spec §5.4).
func (s *Searcher) GetContent(ctx context.Context, req ContentRequest) (*ContentResult, error) {
	if strings.TrimSpace(req.PaperID) == "" {
		return nil, ErrPaperNotFound
	}
	if _, err := s.loadVisiblePaperHeader(ctx, req.PaperID, req.ExcludePrivate); err != nil {
		return nil, err
	}

	selectors := 0
	if strings.TrimSpace(req.NodeID) != "" {
		selectors++
	}
	if strings.TrimSpace(req.Pages) != "" {
		selectors++
	}
	if strings.TrimSpace(req.TableID) != "" {
		selectors++
	}
	if selectors > 1 {
		return nil, fmt.Errorf("%w: node, pages, and table are mutually exclusive", ErrInvalidQuery)
	}

	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = "markdown"
	}
	if format != "markdown" && format != "csv" {
		return nil, fmt.Errorf("%w: unsupported format %q (use markdown or csv)", ErrInvalidQuery, req.Format)
	}

	attID, err := s.resolveContentAttachment(ctx, req.PaperID, req.AttachmentID)
	if err != nil {
		return nil, err
	}

	var (
		seq        int64
		sha256Hex  string
		status     string
		garbledInt int
		pageCount  int
		outlineRaw string
		textZ      []byte
		layoutZ    []byte
	)
	err = s.db.QueryRowContext(ctx, `
		SELECT seq, attachment_sha256, status, has_garbled_pages, page_count, outline_json, text_z, layout_z
		FROM paper_docs
		WHERE attachment_id = ?`, attID).Scan(
		&seq, &sha256Hex, &status, &garbledInt, &pageCount, &outlineRaw, &textZ, &layoutZ,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotIndexed
	}
	if err != nil {
		return nil, fmt.Errorf("search: query paper_docs for content: %w", err)
	}
	if status != paperdoc.StatusOK || len(textZ) == 0 {
		return nil, ErrNotIndexed
	}

	var outline docjson.Outline
	if outlineRaw != "" && outlineRaw != "{}" {
		_ = json.Unmarshal([]byte(outlineRaw), &outline)
	}
	knownSet := buildKnownHashSet(req.Known)

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = DefaultReadMaxTokens
	}
	if maxTokens > MaxReadMaxTokens {
		maxTokens = MaxReadMaxTokens
	}
	cursor := req.Cursor
	if cursor < 0 {
		cursor = 0
	}

	res := &ContentResult{
		PaperID:         req.PaperID,
		AttachmentID:    attID,
		SHA256:          sha256Hex,
		Format:          format,
		HasGarbledPages: garbledInt != 0,
	}

	var (
		fullText  string
		rawText   string
		firstPage int
		lastPage  int
		startOff  int
	)

	switch {
	case strings.TrimSpace(req.NodeID) != "":
		nodeID := strings.TrimSpace(req.NodeID)
		var target *docjson.OutlineNode
		for i := range outline.Nodes {
			if outline.Nodes[i].ID == nodeID {
				target = &outline.Nodes[i]
				break
			}
		}
		if target == nil {
			return nil, fmt.Errorf("%w: %s", ErrNodeNotFound, nodeID)
		}
		res.NodeID = target.ID
		res.Title = target.Title
		res.Hash = target.Hash
		res.Pages = target.Pages
		res.PageLabels = [2]string{
			pageLabelFor(outline.Pages, target.Pages[0]),
			pageLabelFor(outline.Pages, target.Pages[1]),
		}
		if cursor == 0 && knownSet[strings.ToLower(target.Hash)] {
			res.Unchanged = true
			return res, nil
		}
		dec, err := paperdoc.Decompress(textZ)
		if err != nil {
			return nil, fmt.Errorf("search: decompress text_z seq=%d: %w", seq, err)
		}
		fullText = string(dec)
		off := clampInt(target.Off, 0, len(fullText))
		end := clampInt(target.Off+target.Len, off, len(fullText))
		rawText = fullText[off:end]
		firstPage, lastPage = target.Pages[0], target.Pages[1]
		startOff = off

	case strings.TrimSpace(req.TableID) != "":
		tableID := strings.TrimSpace(req.TableID)
		var target *docjson.OutlineTable
		for i := range outline.Tables {
			if outline.Tables[i].ID == tableID {
				target = &outline.Tables[i]
				break
			}
		}
		if target == nil {
			return nil, fmt.Errorf("%w: %s", ErrTableNotFound, tableID)
		}
		tableHash := target.Hash
		if format == "csv" {
			tableHash = shortContentHash8("csv:" + target.Hash)
		}
		res.TableID = target.ID
		res.Title = target.Caption
		res.Hash = tableHash
		res.Pages = [2]int{target.Page, target.Page}
		lbl := pageLabelFor(outline.Pages, target.Page)
		res.PageLabels = [2]string{lbl, lbl}
		if cursor == 0 && knownSet[strings.ToLower(tableHash)] {
			res.Unchanged = true
			return res, nil
		}
		dec, err := paperdoc.Decompress(textZ)
		if err != nil {
			return nil, fmt.Errorf("search: decompress text_z seq=%d: %w", seq, err)
		}
		fullText = string(dec)
		off := clampInt(target.Off, 0, len(fullText))
		end := clampInt(target.Off+target.Len, off, len(fullText))
		rawText = fullText[off:end]
		if format == "csv" {
			rawText = markdownTableToCSV(rawText)
		}
		firstPage, lastPage = target.Page, target.Page
		startOff = off

	case strings.TrimSpace(req.Pages) != "":
		dec, err := paperdoc.Decompress(textZ)
		if err != nil {
			return nil, fmt.Errorf("search: decompress text_z seq=%d: %w", seq, err)
		}
		var layout []docjson.LayoutBlock
		if len(layoutZ) > 0 {
			layout, err = paperdoc.DecodeLayout(layoutZ)
			if err != nil {
				return nil, fmt.Errorf("search: decode layout_z seq=%d: %w", seq, err)
			}
		}
		maxPage := pageCount
		if len(outline.Pages) > maxPage {
			maxPage = len(outline.Pages)
		}
		for _, lb := range layout {
			if lb.Page+1 > maxPage {
				maxPage = lb.Page + 1
			}
		}
		if maxPage <= 0 {
			maxPage = 1
		}
		pageSet, minP, maxP, err := parseOneBasedPageRange(req.Pages, maxPage)
		if err != nil {
			return nil, err
		}

		lines := strings.Split(string(dec), "\n")
		var selected []string
		var selectedLineIdxs []int
		for i, line := range lines {
			var p int
			if i < len(layout) {
				p = layout[i].Page
			} else if len(layout) == 0 && maxPage <= 1 {
				// Single-page doc without layout_z: lines belong to page 0.
				p = 0
			} else {
				// Multi-page doc lacking layout mapping for this line: do not
				// misattribute arbitrary lines to page 1.
				continue
			}
			if !pageSet[p] {
				continue
			}
			selected = append(selected, line)
			selectedLineIdxs = append(selectedLineIdxs, i)
		}
		rawText = strings.Join(selected, "\n")
		h := shortContentHash8(rawText)
		res.Hash = h
		res.Pages = [2]int{minP, maxP}
		res.PageLabels = [2]string{
			pageLabelFor(outline.Pages, minP),
			pageLabelFor(outline.Pages, maxP),
		}
		if cursor == 0 && knownSet[h] {
			res.Unchanged = true
			return res, nil
		}
		paged, tokens, truncated, nextCursor := paginateLinesByTokens(rawText, cursor, maxTokens)
		res.Text = paged
		res.Tokens = tokens
		res.Truncated = truncated
		res.NextCursor = nextCursor
		locPage := minP
		var rects []model.Rect
		if cursor >= 0 && cursor < len(selectedLineIdxs) {
			srcIdx := selectedLineIdxs[cursor]
			if srcIdx >= 0 && srcIdx < len(layout) {
				locPage = layout[srcIdx].Page
				if layout[srcIdx].Rect != nil {
					rects = []model.Rect{*layout[srcIdx].Rect}
				} else {
					for j := cursor + 1; j < len(selectedLineIdxs); j++ {
						si := selectedLineIdxs[j]
						if si >= len(layout) || layout[si].Page != locPage {
							break
						}
						if layout[si].Rect != nil {
							rects = []model.Rect{*layout[si].Rect}
							break
						}
					}
				}
			}
		}
		res.Locator = &model.Locator{
			AttachmentID: attID,
			SHA256:       sha256Hex,
			PageIndex:    locPage,
			PageLabel:    pageLabelFor(outline.Pages, locPage),
			Rects:        rects,
			Quote:        truncateRunes(paged, 200),
		}
		return res, nil

	default:
		dec, err := paperdoc.Decompress(textZ)
		if err != nil {
			return nil, fmt.Errorf("search: decompress text_z seq=%d: %w", seq, err)
		}
		fullText = string(dec)
		rawText = fullText
		h := shortContentHash8(rawText)
		res.Hash = h
		firstPage = 0
		lastPage = max(0, max(pageCount, len(outline.Pages))-1)
		res.Pages = [2]int{firstPage, lastPage}
		res.PageLabels = [2]string{
			pageLabelFor(outline.Pages, firstPage),
			pageLabelFor(outline.Pages, lastPage),
		}
		if cursor == 0 && knownSet[h] {
			res.Unchanged = true
			return res, nil
		}
	}

	paged, tokens, truncated, nextCursor := paginateLinesByTokens(rawText, cursor, maxTokens)
	res.Text = paged
	res.Tokens = tokens
	res.Truncated = truncated
	res.NextCursor = nextCursor
	res.Pages = [2]int{firstPage, lastPage}
	res.PageLabels = [2]string{
		pageLabelFor(outline.Pages, firstPage),
		pageLabelFor(outline.Pages, lastPage),
	}

	// Resolve locator page + rect for the exact first returned line (accounting
	// for pagination cursor crossing page boundaries).
	locPage := firstPage
	var rects []model.Rect
	if len(layoutZ) > 0 {
		if layout, err := paperdoc.DecodeLayout(layoutZ); err == nil {
			lineNum := 0
			if startOff > 0 && startOff <= len(fullText) {
				lineNum = strings.Count(fullText[:startOff], "\n")
			}
			lineNum += cursor
			if lineNum >= 0 && lineNum < len(layout) {
				locPage = layout[lineNum].Page
				if layout[lineNum].Rect != nil {
					rects = []model.Rect{*layout[lineNum].Rect}
				}
			}
		}
	}
	res.Locator = &model.Locator{
		AttachmentID: attID,
		SHA256:       sha256Hex,
		PageIndex:    locPage,
		PageLabel:    pageLabelFor(outline.Pages, locPage),
		Rects:        rects,
		Quote:        truncateRunes(paged, 200),
	}
	return res, nil
}

// Grep runs linear-time Go RE2 pattern or literal search across 1..20 selected
// papers, decompressing text_z and lazily loading layout_z only for attachments
// with matches (Spec §5.4).
func (s *Searcher) Grep(ctx context.Context, req GrepRequest) (*GrepResult, error) {
	if len(req.PaperIDs) == 0 || len(req.PaperIDs) > MaxGrepPapers {
		return nil, fmt.Errorf("%w: paperIds must contain 1..%d papers", ErrInvalidQuery, MaxGrepPapers)
	}
	pattern := strings.TrimSpace(req.Pattern)
	litQuery := strings.TrimSpace(req.Query)
	if pattern == "" && litQuery == "" {
		return nil, fmt.Errorf("%w: pattern or query is required", ErrInvalidQuery)
	}

	reExpr := pattern
	if reExpr == "" {
		reExpr = regexp.QuoteMeta(litQuery)
	} else {
		// Validate user's raw RE2 syntax BEFORE adding case-insensitive flag so
		// unbalanced parentheses like "a)b" cannot become accidentally valid (P2-10).
		if _, err := regexp.Compile(reExpr); err != nil {
			return nil, fmt.Errorf("%w: invalid regular expression: %v", ErrInvalidQuery, err)
		}
	}
	if !req.CaseSensitive {
		reExpr = "(?i)" + reExpr
	}
	re, err := regexp.Compile(reExpr)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid regular expression: %v", ErrInvalidQuery, err)
	}

	limit := req.Limit
	if limit <= 0 {
		limit = DefaultGrepLimit
	}
	if limit > MaxGrepLimit {
		limit = MaxGrepLimit
	}

	// Deduplicate requested paper IDs preserving order.
	paperIDs := make([]string, 0, len(req.PaperIDs))
	seen := make(map[string]struct{}, len(req.PaperIDs))
	for _, id := range req.PaperIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			paperIDs = append(paperIDs, id)
		}
	}
	if len(paperIDs) == 0 {
		return nil, fmt.Errorf("%w: paperIds must contain 1..%d papers", ErrInvalidQuery, MaxGrepPapers)
	}

	metaMap, err := s.loadPaperDetails(ctx, paperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	rawDocs, err := s.loadPaperDocsForL2(ctx, paperIDs, req.ExcludePrivate)
	if err != nil {
		return nil, err
	}
	docsByPaper := make(map[string][]rawPaperDoc, len(paperIDs))
	for _, d := range rawDocs {
		docsByPaper[d.paperID] = append(docsByPaper[d.paperID], d)
	}

	type pendingMatch struct {
		match   GrepMatch
		docSeq  int64
		sha256  string
		lineIdx int
		outline docjson.Outline
	}
	var pending []pendingMatch
	hitSeqs := make([]int64, 0)
	seenSeq := make(map[int64]bool)
	truncated := false
	scannedPapers := 0

	for _, pid := range paperIDs {
		pm, visible := metaMap[pid]
		if !visible {
			continue
		}
		docs := docsByPaper[pid]
		if len(docs) == 0 {
			continue
		}
		scannedPapers++

		for _, raw := range docs {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			dec, err := paperdoc.Decompress(raw.textZ)
			if err != nil {
				return nil, fmt.Errorf("search: grep decompress seq=%d: %w", raw.seq, err)
			}
			text := string(dec)

			var outline docjson.Outline
			if raw.outlineJSON != "" && raw.outlineJSON != "{}" {
				_ = json.Unmarshal([]byte(raw.outlineJSON), &outline)
			}
			var refSpans [][2]int
			if !req.IncludeReferences {
				refSpans = collectRefByteSpans(outline.Nodes)
			}

			lines := strings.Split(text, "\n")
			byteOff := 0
			for i, line := range lines {
				if i > 0 {
					byteOff++ // '\n'
				}
				lineOff := byteOff
				byteOff += len(line)

				if len(line) == 0 || (!req.IncludeReferences && byteOffsetInSpans(lineOff, refSpans)) {
					continue
				}
				locs := re.FindAllStringIndex(line, -1)
				if len(locs) == 0 {
					continue
				}
				if len(pending) >= limit {
					truncated = true
					break
				}

				highlights := make([][2]int, 0, len(locs))
				for _, loc := range locs {
					rs := utf8.RuneCountInString(line[:loc[0]])
					reIdx := rs + utf8.RuneCountInString(line[loc[0]:loc[1]])
					if rs < reIdx {
						highlights = append(highlights, [2]int{rs, reIdx})
					}
				}
				ctxBefore := ""
				if i > 0 {
					ctxBefore = lines[i-1]
				}
				ctxAfter := ""
				if i+1 < len(lines) {
					ctxAfter = lines[i+1]
				}
				secID, secTitle := "", ""
				if nd := findInnermostNode(outline.Nodes, lineOff); nd != nil {
					secID = nd.ID
					secTitle = nd.Title
				}

				if !seenSeq[raw.seq] {
					seenSeq[raw.seq] = true
					hitSeqs = append(hitSeqs, raw.seq)
				}
				pending = append(pending, pendingMatch{
					match: GrepMatch{
						PaperID:       pid,
						CitationKey:   pm.citationKey,
						Title:         pm.title,
						AttachmentID:  raw.attachmentID,
						SectionID:     secID,
						Section:       secTitle,
						Line:          i + 1,
						Text:          line,
						ContextBefore: ctxBefore,
						ContextAfter:  ctxAfter,
						Highlights:    highlights,
					},
					docSeq:  raw.seq,
					sha256:  raw.sha256,
					lineIdx: i,
					outline: outline,
				})
			}
			if truncated {
				break
			}
		}
		if truncated {
			break
		}
	}

	layoutsBySeq, err := s.loadDecodedLayoutsBySeq(ctx, hitSeqs)
	if err != nil {
		return nil, err
	}

	matches := make([]GrepMatch, len(pending))
	for i, pm := range pending {
		m := pm.match
		layout := layoutsBySeq[pm.docSeq]
		if pm.lineIdx >= 0 && pm.lineIdx < len(layout) {
			lb := layout[pm.lineIdx]
			var rects []model.Rect
			if lb.Rect != nil {
				rects = []model.Rect{*lb.Rect}
			}
			m.Locator = &model.Locator{
				AttachmentID: m.AttachmentID,
				SHA256:       pm.sha256,
				PageIndex:    lb.Page,
				PageLabel:    pageLabelFor(pm.outline.Pages, lb.Page),
				Rects:        rects,
				Quote:        truncateRunes(m.Text, 200),
			}
		}
		matches[i] = m
	}

	return &GrepResult{
		Matches:       matches,
		Truncated:     truncated,
		ScannedPapers: scannedPapers,
	}, nil
}

type paperHeader struct {
	id          string
	title       string
	citationKey string
}

func (s *Searcher) loadVisiblePaperHeader(ctx context.Context, paperID string, excludePrivate bool) (paperHeader, error) {
	var (
		h         paperHeader
		deletedAt sql.NullInt64
		priv      int
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, title, COALESCE(citation_key, ''), deleted_at, private FROM papers WHERE id = ?`,
		paperID,
	).Scan(&h.id, &h.title, &h.citationKey, &deletedAt, &priv)
	if errors.Is(err, sql.ErrNoRows) || deletedAt.Valid || (excludePrivate && priv != 0) {
		return paperHeader{}, ErrPaperNotFound
	}
	if err != nil {
		return paperHeader{}, fmt.Errorf("search: check paper %s: %w", paperID, err)
	}
	return h, nil
}

func (s *Searcher) resolveContentAttachment(ctx context.Context, paperID, attachmentID string) (string, error) {
	if strings.TrimSpace(attachmentID) != "" {
		var id string
		err := s.db.QueryRowContext(ctx,
			`SELECT id FROM attachments WHERE id = ? AND paper_id = ?`,
			strings.TrimSpace(attachmentID), paperID,
		).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrAttachmentNotFound
		}
		if err != nil {
			return "", fmt.Errorf("search: check attachment %s: %w", attachmentID, err)
		}
		return id, nil
	}

	// Default: main PDF attachment if present, else first indexed PDF attachment.
	var id string
	err := s.db.QueryRowContext(ctx, `
		SELECT a.id
		FROM attachments a
		LEFT JOIN paper_docs d ON d.attachment_id = a.id
		WHERE a.paper_id = ? AND a.content_type = 'application/pdf'
		ORDER BY
			CASE WHEN a.role = 'main' THEN 0 ELSE 1 END ASC,
			CASE WHEN d.status = 'ok' THEN 0 ELSE 1 END ASC,
			a.added_at ASC, a.id ASC
		LIMIT 1`, paperID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrAttachmentNotFound
	}
	if err != nil {
		return "", fmt.Errorf("search: resolve default attachment for %s: %w", paperID, err)
	}
	return id, nil
}

func buildKnownHashSet(known []string) map[string]bool {
	if len(known) == 0 {
		return nil
	}
	out := make(map[string]bool, len(known))
	for _, h := range known {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			out[h] = true
		}
	}
	return out
}

func shortContentHash8(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func paginateLinesByTokens(text string, cursor, maxTokens int) (out string, tokens int, truncated bool, nextCursor int) {
	if text == "" {
		return "", 0, false, 0
	}
	lines := strings.Split(text, "\n")
	if cursor >= len(lines) {
		return "", 0, false, 0
	}
	var picked []string
	used := 0
	i := cursor
	for ; i < len(lines); i++ {
		lt := docjson.EstimateTokens(lines[i])
		if len(picked) > 0 && used+lt > maxTokens {
			truncated = true
			nextCursor = i
			break
		}
		picked = append(picked, lines[i])
		used += lt
	}
	return strings.Join(picked, "\n"), used, truncated, nextCursor
}

// parseOneBasedPageRange parses a 1-based page specification like "3-5,8" into
// a 0-based page set, returning (set, min0Based, max0Based, err).
func parseOneBasedPageRange(spec string, pageCount int) (map[int]bool, int, int, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, 0, 0, fmt.Errorf("%w: empty page range", ErrInvalidRange)
	}
	out := make(map[int]bool)
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, 0, 0, fmt.Errorf("%w: empty segment in %q", ErrInvalidRange, spec)
		}
		if dash := strings.IndexByte(part, '-'); dash >= 0 {
			loStr := strings.TrimSpace(part[:dash])
			hiStr := strings.TrimSpace(part[dash+1:])
			lo, err1 := strconv.Atoi(loStr)
			hi, err2 := strconv.Atoi(hiStr)
			if err1 != nil || err2 != nil || lo < 1 || hi < lo || hi > pageCount {
				return nil, 0, 0, fmt.Errorf("%w: segment %q outside 1..%d", ErrInvalidRange, part, pageCount)
			}
			for p := lo; p <= hi; p++ {
				out[p-1] = true
			}
		} else {
			p, err := strconv.Atoi(part)
			if err != nil || p < 1 || p > pageCount {
				return nil, 0, 0, fmt.Errorf("%w: page %q outside 1..%d", ErrInvalidRange, part, pageCount)
			}
			out[p-1] = true
		}
	}
	if len(out) == 0 {
		return nil, 0, 0, fmt.Errorf("%w: no pages selected", ErrInvalidRange)
	}
	pages := make([]int, 0, len(out))
	for p := range out {
		pages = append(pages, p)
	}
	sort.Ints(pages)
	return out, pages[0], pages[len(pages)-1], nil
}

func markdownTableToCSV(md string) string {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	for _, line := range strings.Split(md, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		// Skip markdown alignment separator row ("| --- | :---: |").
		if strings.Trim(t, "| :-") == "" {
			continue
		}
		if strings.HasPrefix(t, "|") {
			t = t[1:]
		}
		if strings.HasSuffix(t, "|") {
			t = t[:len(t)-1]
		}
		cells := splitMarkdownPipeCells(t)
		_ = w.Write(cells)
	}
	w.Flush()
	return strings.TrimRight(buf.String(), "\n")
}

func splitMarkdownPipeCells(row string) []string {
	var cells []string
	var cur strings.Builder
	escaped := false
	for i := 0; i < len(row); i++ {
		ch := row[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '|' {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	cells = append(cells, strings.TrimSpace(cur.String()))
	return cells
}
