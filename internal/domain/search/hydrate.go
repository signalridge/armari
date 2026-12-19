package search

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/vindex"
)

func (s *Searcher) syncVectorIndex(ctx context.Context, modelID string) error {
	loadable, ok := s.vindex.(LoadableVectorIndex)
	if !ok {
		return nil
	}
	return loadable.EnsureLoaded(ctx, s.vsource, modelID)
}

func (s *Searcher) buildRelatedAllowBitmap(ctx context.Context, excludePaperID string, excludePrivate bool) (*vindex.Bitmap, error) {
	excluded, err := hasExcludedPapers(ctx, s.db, excludePrivate)
	if err != nil {
		return nil, err
	}
	if !excluded {
		return nil, nil
	}

	q := `SELECT seq FROM papers WHERE deleted_at IS NULL AND id <> ?`
	if excludePrivate {
		q += ` AND private = 0`
	}
	rows, err := s.db.QueryContext(ctx, q, excludePaperID)
	if err != nil {
		return nil, fmt.Errorf("search: query related candidate seqs: %w", err)
	}
	defer rows.Close()

	bm := vindex.NewBitmap()
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return nil, fmt.Errorf("search: scan related candidate seq: %w", err)
		}
		bm.Add(seq)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate related candidate seqs: %w", err)
	}
	return bm, nil
}

// loadPaperDocsForL2 batch-loads ok paper_docs rows for L2 scoring.
// Deliberately omits layout_z so L2 only transfers outline_json and text_z.
func (s *Searcher) loadPaperDocsForL2(ctx context.Context, paperIDs []string, excludePrivate bool) ([]rawPaperDoc, error) {
	if len(paperIDs) == 0 {
		return nil, nil
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	out := make([]rawPaperDoc, 0, len(paperIDs))
	const batchSize = 400
	for start := 0; start < len(paperIDs); start += batchSize {
		end := min(start+batchSize, len(paperIDs))
		part := paperIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}

		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT d.seq, d.attachment_id, d.paper_id, d.attachment_sha256, d.outline_json, d.text_z
			FROM paper_docs d
			JOIN papers p ON p.id = d.paper_id
			WHERE d.paper_id IN (%s) AND d.status = 'ok' AND d.text_z IS NOT NULL AND p.deleted_at IS NULL%s`,
			placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query paper_docs for L2: %w", err)
		}
		for rows.Next() {
			var d rawPaperDoc
			if err := rows.Scan(&d.seq, &d.attachmentID, &d.paperID, &d.sha256, &d.outlineJSON, &d.textZ); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan paper_docs for L2: %w", err)
			}
			out = append(out, d)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate paper_docs for L2: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

type paperTitleAbstract struct {
	paperID  string
	title    string
	abstract string
}

// loadPaperTitleAbstractForL2 batch-loads title and abstract for all L1
// candidates so unparsed papers (no paper_docs row) participate fairly in L2
// BM25 scoring alongside parsed papers (P1-3).
func (s *Searcher) loadPaperTitleAbstractForL2(ctx context.Context, paperIDs []string, excludePrivate bool) ([]paperTitleAbstract, error) {
	if len(paperIDs) == 0 {
		return nil, nil
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND private = 0"
	}
	out := make([]paperTitleAbstract, 0, len(paperIDs))
	const batchSize = 400
	for start := 0; start < len(paperIDs); start += batchSize {
		end := min(start+batchSize, len(paperIDs))
		part := paperIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT id, COALESCE(title, ''), COALESCE(abstract, '')
			FROM papers
			WHERE id IN (%s) AND deleted_at IS NULL%s`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query title/abstract for L2: %w", err)
		}
		for rows.Next() {
			var mt paperTitleAbstract
			if err := rows.Scan(&mt.paperID, &mt.title, &mt.abstract); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan title/abstract for L2: %w", err)
			}
			mt.title = strings.TrimSpace(mt.title)
			mt.abstract = strings.TrimSpace(mt.abstract)
			if mt.title != "" || mt.abstract != "" {
				out = append(out, mt)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate title/abstract for L2: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

// loadDecodedLayoutsBySeq lazily fetches and decompresses layout_z ONLY for
// the attachments actually displayed on the current page (or top-10 forest / grep hits).
func (s *Searcher) loadDecodedLayoutsBySeq(ctx context.Context, seqs []int64) (map[int64][]docjson.LayoutBlock, error) {
	out := make(map[int64][]docjson.LayoutBlock, len(seqs))
	if len(seqs) == 0 {
		return out, nil
	}
	// Deduplicate seqs.
	unique := make([]int64, 0, len(seqs))
	seen := make(map[int64]struct{}, len(seqs))
	for _, seq := range seqs {
		if _, dup := seen[seq]; !dup {
			seen[seq] = struct{}{}
			unique = append(unique, seq)
		}
	}

	const batchSize = 400
	for start := 0; start < len(unique); start += batchSize {
		end := min(start+batchSize, len(unique))
		part := unique[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, seq := range part {
			args[i] = seq
		}
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT seq, layout_z
			FROM paper_docs
			WHERE seq IN (%s) AND layout_z IS NOT NULL`, placeholders), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query layout_z: %w", err)
		}
		for rows.Next() {
			var seq int64
			var raw []byte
			if err := rows.Scan(&seq, &raw); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan layout_z: %w", err)
			}
			if len(raw) == 0 {
				continue
			}
			layout, err := paperdoc.DecodeLayout(raw)
			if err != nil {
				// P2-11: skip corrupt layout_z row with log instead of failing search.
				slog.Warn("search: skipping corrupt paper_docs layout_z", "seq", seq, "err", err)
				continue
			}
			out[seq] = layout
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate layout_z: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

func (s *Searcher) filterVisiblePaperIDs(ctx context.Context, paperIDs []string, excludePrivate bool) (map[string]bool, error) {
	visible := make(map[string]bool, len(paperIDs))
	if len(paperIDs) == 0 {
		return visible, nil
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND private = 0"
	}
	const batchSize = 500
	for start := 0; start < len(paperIDs); start += batchSize {
		end := min(start+batchSize, len(paperIDs))
		part := paperIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT id
			FROM papers
			WHERE id IN (%s) AND deleted_at IS NULL%s`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: check visible paper ids: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan visible paper id: %w", err)
			}
			visible[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate visible paper ids: %w", err)
		}
		rows.Close()
	}
	return visible, nil
}

func (s *Searcher) lookupPapersBySeq(ctx context.Context, seqs []int64, excludePrivate bool) (map[int64]paperCandidate, error) {
	out := make(map[int64]paperCandidate, len(seqs))
	if len(seqs) == 0 {
		return out, nil
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND private = 0"
	}
	const batchSize = 500
	for start := 0; start < len(seqs); start += batchSize {
		end := min(start+batchSize, len(seqs))
		part := seqs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, seq := range part {
			args[i] = seq
		}
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT seq, id, added_at
			FROM papers
			WHERE seq IN (%s) AND deleted_at IS NULL%s`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: lookup papers by seq: %w", err)
		}
		for rows.Next() {
			var c paperCandidate
			if err := rows.Scan(&c.Seq, &c.ID, &c.AddedAt); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan paper by seq: %w", err)
			}
			out[c.Seq] = c
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate papers by seq: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

type paperDetails struct {
	id            string
	citationKey   string
	title         string
	abstract      string
	authors       []string
	year          *int
	venue         string
	private       bool
	retracted     bool
	citationCount *int
}

func parsePaperExtraSignals(raw string) (retracted bool, citationCount *int) {
	if strings.TrimSpace(raw) == "" || raw == "{}" {
		return false, nil
	}
	var payload struct {
		CitationCount *int `json:"citation_count"`
		Retraction    *struct {
			Status string `json:"status"`
		} `json:"retraction"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return false, nil
	}
	if payload.Retraction != nil && strings.EqualFold(payload.Retraction.Status, "retracted") {
		retracted = true
	}
	return retracted, payload.CitationCount
}

func (s *Searcher) loadPaperDetails(ctx context.Context, paperIDs []string, excludePrivate bool) (map[string]paperDetails, error) {
	out := make(map[string]paperDetails, len(paperIDs))
	if len(paperIDs) == 0 {
		return out, nil
	}

	privClause := ""
	if excludePrivate {
		privClause = " AND private = 0"
	}
	const batchSize = 500
	for start := 0; start < len(paperIDs); start += batchSize {
		end := min(start+batchSize, len(paperIDs))
		part := paperIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}

		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT id, COALESCE(citation_key, ''), title, COALESCE(abstract, ''), year,
				CASE WHEN venue_short <> '' THEN venue_short ELSE venue END AS venue_display,
				private, COALESCE(extra, '{}')
			FROM papers
			WHERE id IN (%s) AND deleted_at IS NULL%s`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query paper details: %w", err)
		}
		for rows.Next() {
			var pd paperDetails
			var year sql.NullInt64
			var privInt int
			var extraRaw string
			if err := rows.Scan(&pd.id, &pd.citationKey, &pd.title, &pd.abstract, &year, &pd.venue, &privInt, &extraRaw); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan paper details: %w", err)
			}
			if year.Valid {
				y := int(year.Int64)
				pd.year = &y
			}
			pd.private = privInt != 0
			pd.retracted, pd.citationCount = parsePaperExtraSignals(extraRaw)
			pd.authors = []string{}
			out[pd.id] = pd
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate paper details: %w", err)
		}
		rows.Close()

		arows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT pc.paper_id, cr.family, cr.given, COALESCE(cr.literal, '')
			FROM paper_creators pc
			JOIN creators cr ON cr.id = pc.creator_id
			WHERE pc.paper_id IN (%s) AND pc.role = 'author'
			ORDER BY pc.paper_id ASC, pc.position ASC`, placeholders), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query paper authors: %w", err)
		}
		for arows.Next() {
			var pid, family, given, literal string
			if err := arows.Scan(&pid, &family, &given, &literal); err != nil {
				arows.Close()
				return nil, fmt.Errorf("search: scan paper author: %w", err)
			}
			name := model.FormatCreatorName(family, given, literal)
			if name == "" {
				continue
			}
			if pd, ok := out[pid]; ok {
				pd.authors = append(pd.authors, name)
				out[pid] = pd
			}
		}
		if err := arows.Err(); err != nil {
			arows.Close()
			return nil, fmt.Errorf("search: iterate paper authors: %w", err)
		}
		arows.Close()
	}

	return out, nil
}

// loadAllPaperAttachments returns all visible attachments grouped by paper_id,
// ordered main -> supplement -> other, then added_at ASC.
func (s *Searcher) loadAllPaperAttachments(ctx context.Context, paperIDs []string, excludePrivate bool) (map[string][]model.Attachment, error) {
	out := make(map[string][]model.Attachment, len(paperIDs))
	if len(paperIDs) == 0 {
		return out, nil
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	const batchSize = 500
	for start := 0; start < len(paperIDs); start += batchSize {
		end := min(start+batchSize, len(paperIDs))
		part := paperIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}

		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT a.id, a.paper_id, a.role, a.link_mode, a.path, a.content_type, a.sha256, a.size, a.mtime, a.page_count, a.has_text_layer, a.state, a.added_at
			FROM attachments a
			JOIN papers p ON p.id = a.paper_id
			WHERE a.paper_id IN (%s) AND p.deleted_at IS NULL%s
			ORDER BY a.paper_id ASC,
				CASE a.role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END ASC,
				a.added_at ASC, a.id ASC`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query paper attachments: %w", err)
		}
		for rows.Next() {
			att, err := scanAttachment(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[att.PaperID] = append(out[att.PaperID], att)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate paper attachments: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

// findLeadContentOutlineNode returns the first Abstract or Introduction section
// node in outline_json (skipping Front Matter / References) so pure-semantic
// fallbacks start in meaningful body prose instead of page-0 author headers.
func findLeadContentOutlineNode(nodes []docjson.OutlineNode) *docjson.OutlineNode {
	var introNode *docjson.OutlineNode
	for i := range nodes {
		n := &nodes[i]
		if n.Kind == docjson.OutlineKindRefs || n.Len <= 0 {
			continue
		}
		low := strings.ToLower(strings.TrimSpace(n.Title))
		if strings.Contains(low, "abstract") || strings.Contains(low, "摘要") {
			return n
		}
		if introNode == nil && (strings.Contains(low, "introduction") || strings.Contains(low, "引言") || strings.Contains(low, "绪论")) {
			introNode = n
		}
	}
	return introNode
}

func findMainPDFAttachment(atts []model.Attachment) (model.Attachment, bool) {
	for _, a := range atts {
		if a.Role == "main" && a.ContentType == "application/pdf" {
			return a, true
		}
	}
	return model.Attachment{}, false
}

func scanAttachment(rows *sql.Rows) (model.Attachment, error) {
	var att model.Attachment
	var pageCount sql.NullInt64
	var hasTextLayer sql.NullInt64
	if err := rows.Scan(
		&att.ID, &att.PaperID, &att.Role, &att.LinkMode, &att.Path, &att.ContentType,
		&att.SHA256, &att.Size, &att.MTime, &pageCount, &hasTextLayer, &att.State, &att.AddedAt,
	); err != nil {
		return model.Attachment{}, fmt.Errorf("search: scan attachment: %w", err)
	}
	if pageCount.Valid {
		pc := int(pageCount.Int64)
		att.PageCount = &pc
	}
	if hasTextLayer.Valid {
		ht := hasTextLayer.Int64 != 0
		att.HasTextLayer = &ht
	}
	return att, nil
}

type paperNoteRow struct {
	id      string
	paperID string
	bodyMD  string
}

type paperAnnotationRow struct {
	id           string
	paperID      string
	attachmentID string
	sha256       string
	pageIndex    int
	pageLabel    string
	rectsJSON    string
	text         string
	comment      string
}

func (s *Searcher) loadNotesAndAnnotations(ctx context.Context, paperIDs []string, excludePrivate bool) (map[string][]paperNoteRow, map[string][]paperAnnotationRow, error) {
	notesByPaper := make(map[string][]paperNoteRow)
	annsByPaper := make(map[string][]paperAnnotationRow)
	if len(paperIDs) == 0 {
		return notesByPaper, annsByPaper, nil
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	const batchSize = 500
	for start := 0; start < len(paperIDs); start += batchSize {
		end := min(start+batchSize, len(paperIDs))
		part := paperIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}

		nrows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT n.id, n.paper_id, n.body_md
			FROM notes n
			JOIN papers p ON p.id = n.paper_id
			WHERE n.paper_id IN (%s) AND p.deleted_at IS NULL%s
			ORDER BY n.updated_at DESC, n.id ASC`, placeholders, privClause), args...)
		if err != nil {
			return nil, nil, fmt.Errorf("search: query notes for snippets: %w", err)
		}
		for nrows.Next() {
			var nr paperNoteRow
			if err := nrows.Scan(&nr.id, &nr.paperID, &nr.bodyMD); err != nil {
				nrows.Close()
				return nil, nil, fmt.Errorf("search: scan note for snippets: %w", err)
			}
			if strings.TrimSpace(nr.bodyMD) != "" {
				notesByPaper[nr.paperID] = append(notesByPaper[nr.paperID], nr)
			}
		}
		if err := nrows.Err(); err != nil {
			nrows.Close()
			return nil, nil, fmt.Errorf("search: iterate notes for snippets: %w", err)
		}
		nrows.Close()

		arows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT an.id, a.paper_id, an.attachment_id, a.sha256, an.page_index,
				COALESCE(an.page_label, ''), an.rects, COALESCE(an.text, ''), COALESCE(an.comment, '')
			FROM annotations an
			JOIN attachments a ON a.id = an.attachment_id
			JOIN papers p ON p.id = a.paper_id
			WHERE a.paper_id IN (%s) AND p.deleted_at IS NULL%s
			ORDER BY an.page_index ASC, an.sort_index ASC, an.id ASC`, placeholders, privClause), args...)
		if err != nil {
			return nil, nil, fmt.Errorf("search: query annotations for snippets: %w", err)
		}
		for arows.Next() {
			var ar paperAnnotationRow
			if err := arows.Scan(
				&ar.id, &ar.paperID, &ar.attachmentID, &ar.sha256,
				&ar.pageIndex, &ar.pageLabel, &ar.rectsJSON, &ar.text, &ar.comment,
			); err != nil {
				arows.Close()
				return nil, nil, fmt.Errorf("search: scan annotation for snippets: %w", err)
			}
			if strings.TrimSpace(ar.text) != "" || strings.TrimSpace(ar.comment) != "" {
				annsByPaper[ar.paperID] = append(annsByPaper[ar.paperID], ar)
			}
		}
		if err := arows.Err(); err != nil {
			arows.Close()
			return nil, nil, fmt.Errorf("search: iterate annotations for snippets: %w", err)
		}
		arows.Close()
	}
	return notesByPaper, annsByPaper, nil
}

type snippetCandidate struct {
	score   float64
	order   int
	pageKey string // non-empty for body blocks to enforce per-page cap 1
	snip    Snippet
	detail  SnippetDetail
}

// buildPageSnippetsForPaper selects up to maxPaperSnippets (3) excerpts for one
// displayed paper across body blocks (per-page cap 1, small tables <=900 tokens
// inlined), notes, and annotations (preserving exact jump-to-highlight locators).
func (s *Searcher) buildPageSnippetsForPaper(
	docs []*scoredDoc,
	layoutsBySeq map[int64][]docjson.LayoutBlock,
	notes []paperNoteRow,
	anns []paperAnnotationRow,
	attByID map[string]model.Attachment,
	mainAttID string,
	paperAbstract string,
	l2 *l2Result,
	terms []HighlightTerm,
	semanticFallback bool,
) ([]Snippet, []SnippetDetail, error) {
	var cands []snippetCandidate
	orderSeq := 0

	resolveSuppFile := func(attID string) (*model.FileRef, error) {
		if attID == "" || attID == mainAttID {
			return nil, nil
		}
		att, ok := attByID[attID]
		if !ok {
			return nil, nil
		}
		ref, err := s.fileResolver.ResolveFileRef(att)
		if err != nil {
			return nil, err
		}
		return &ref, nil
	}

	// 1. Body blocks across paper attachments (ranked, deduped per (attachment, page)).
	type bodyCand struct {
		doc *scoredDoc
		blk scoredBlock
	}
	var bodyCands []bodyCand
	for _, doc := range docs {
		for _, blk := range doc.blocks {
			if blk.score > 0 {
				bodyCands = append(bodyCands, bodyCand{doc: doc, blk: blk})
			}
		}
	}
	sort.Slice(bodyCands, func(i, j int) bool {
		if bodyCands[i].blk.score != bodyCands[j].blk.score {
			return bodyCands[i].blk.score > bodyCands[j].blk.score
		}
		if bodyCands[i].doc.attachmentID != bodyCands[j].doc.attachmentID {
			return bodyCands[i].doc.attachmentID < bodyCands[j].doc.attachmentID
		}
		return bodyCands[i].blk.lineIdx < bodyCands[j].blk.lineIdx
	})

	usedPage := make(map[string]bool)
	for _, bc := range bodyCands {
		layout := layoutsBySeq[bc.doc.seq]
		var lb *docjson.LayoutBlock
		if bc.blk.lineIdx >= 0 && bc.blk.lineIdx < len(layout) {
			lb = &layout[bc.blk.lineIdx]
		}
		pageKey := ""
		if lb != nil {
			pageKey = fmt.Sprintf("%s:%d", bc.doc.attachmentID, lb.Page)
			if usedPage[pageKey] {
				continue // per-page cap 1 (Spec §5.3)
			}
			usedPage[pageKey] = true
		}

		snip := s.buildBlockSnippet(bc.doc, bc.blk, layout, terms)
		kind := "text"
		if lb != nil && lb.Type != "" {
			kind = lb.Type
		}
		secID, secTitle := "", ""
		if nd := findInnermostNode(bc.doc.outline.Nodes, bc.blk.byteOff); nd != nil {
			secID = nd.ID
			secTitle = nd.Title
		}
		suppFile, err := resolveSuppFile(bc.doc.attachmentID)
		if err != nil {
			return nil, nil, err
		}

		orderSeq++
		cands = append(cands, snippetCandidate{
			score:   bc.blk.score,
			order:   orderSeq,
			pageKey: pageKey,
			snip:    snip,
			detail: SnippetDetail{
				AttachmentID: bc.doc.attachmentID,
				SectionID:    secID,
				Kind:         kind,
				Section:      secTitle,
				File:         suppFile,
			},
		})
		if len(cands) >= maxPaperSnippets*2 {
			break
		}
	}

	// 2. Notes scored with the same L2 BM25 scorer (Spec §5.3, Opus P1-1).
	for _, nr := range notes {
		sc := l2.scoreSingleText(nr.bodyMD)
		if sc <= 0 {
			continue
		}
		snip := BuildSnippet(nr.bodyMD, terms, s.snippetMaxRunes)
		orderSeq++
		cands = append(cands, snippetCandidate{
			score: sc,
			order: orderSeq,
			snip:  snip,
			detail: SnippetDetail{
				Kind: "note",
			},
		})
	}

	// 3. Annotations scored with the same L2 BM25 scorer, keeping exact jump rects.
	for _, ar := range anns {
		combined := combineAnnotationText(ar.text, ar.comment)
		sc := l2.scoreSingleText(combined)
		if sc <= 0 {
			continue
		}
		snip := BuildSnippet(combined, terms, s.snippetMaxRunes)
		var rects []model.Rect
		if strings.TrimSpace(ar.rectsJSON) != "" {
			_ = json.Unmarshal([]byte(ar.rectsJSON), &rects)
		}
		lbl := ar.pageLabel
		if lbl == "" {
			lbl = fmt.Sprintf("%d", ar.pageIndex+1)
		}
		snip.Locator = &model.Locator{
			AttachmentID: ar.attachmentID,
			SHA256:       ar.sha256,
			PageIndex:    ar.pageIndex,
			PageLabel:    lbl,
			Rects:        rects,
			Quote:        truncateRunes(snip.Text, 200),
		}
		suppFile, err := resolveSuppFile(ar.attachmentID)
		if err != nil {
			return nil, nil, err
		}
		orderSeq++
		cands = append(cands, snippetCandidate{
			score: sc,
			order: orderSeq,
			snip:  snip,
			detail: SnippetDetail{
				AttachmentID: ar.attachmentID,
				Kind:         "annotation",
				File:         suppFile,
			},
		})
	}

	if len(cands) == 0 && semanticFallback && (len(docs) > 0 || strings.TrimSpace(paperAbstract) != "") {
		// Pure semantic hit with no lexical overlap in body/notes/annotations (§3.5 / P2-14):
		//  1. Surface curated papers.abstract first (OpenViking L0 style) so callers
		//     never see page-0 author/affiliation headers as the lead excerpt.
		//  2. Also surface grounded non-heading body block(s) prioritizing the
		//     Abstract/Introduction section from outline_json, respecting refSpans
		//     and per-page-cap=1 so PDF jump locators remain available.
		absTrim := strings.TrimSpace(paperAbstract)
		if absTrim != "" {
			orderSeq++
			cands = append(cands, snippetCandidate{
				score: 2.0,
				order: orderSeq,
				snip:  BuildSnippet(absTrim, terms, s.snippetMaxRunes),
				detail: SnippetDetail{
					Kind:    "abstract",
					Section: "Abstract",
				},
			})
		}

		type fallbackPageKey struct {
			attID string
			page  int
		}
		seenFallbackPages := make(map[fallbackPageKey]bool, maxPaperSnippets)
		for _, doc := range docs {
			if len(doc.text) == 0 || len(cands) >= maxPaperSnippets {
				continue
			}
			layout := layoutsBySeq[doc.seq]
			refSpans := collectRefByteSpans(doc.outline.Nodes)
			lines := strings.Split(doc.text, "\n")

			// Compute byte offsets for each line once.
			lineOffs := make([]int, len(lines))
			off := 0
			for idx, line := range lines {
				lineOffs[idx] = off
				off += len(line) + 1
			}

			// Prefer scanning starting from an Abstract or Introduction section node
			// when present so author/affiliation lines in Front Matter are skipped.
			startOff := 0
			if leadNode := findLeadContentOutlineNode(doc.outline.Nodes); leadNode != nil {
				startOff = leadNode.Off
			}

			emitPass := func(minOff int) error {
				for idx, line := range lines {
					if len(cands) >= maxPaperSnippets {
						return nil
					}
					lineOff := lineOffs[idx]
					if lineOff < minOff {
						continue
					}
					trimmed := strings.TrimSpace(line)
					if trimmed == "" || byteOffsetInSpans(lineOff, refSpans) {
						continue
					}
					var lb *docjson.LayoutBlock
					pageIdx := 0
					if idx < len(layout) {
						lb = &layout[idx]
						pageIdx = lb.Page
						if lb.Type == docjson.BlockHeading || lb.Type == docjson.BlockTitle || lb.Type == docjson.BlockReference {
							continue
						}
					} else if nd := findInnermostNode(doc.outline.Nodes, lineOff); nd != nil {
						pageIdx = nd.Pages[0]
					}
					pk := fallbackPageKey{attID: doc.attachmentID, page: pageIdx}
					if seenFallbackPages[pk] {
						continue
					}
					blk := scoredBlock{
						lineIdx: idx,
						byteOff: lineOff,
						byteLen: len(line),
					}
					snip := s.buildBlockSnippet(doc, blk, layout, terms)
					kind := "text"
					if lb != nil && lb.Type != "" {
						kind = lb.Type
					}
					secID, secTitle := "", ""
					if nd := findInnermostNode(doc.outline.Nodes, lineOff); nd != nil {
						secID = nd.ID
						secTitle = nd.Title
					}
					suppFile, err := resolveSuppFile(doc.attachmentID)
					if err != nil {
						return err
					}
					seenFallbackPages[pk] = true
					orderSeq++
					cands = append(cands, snippetCandidate{
						score: 1.0 / float64(len(cands)+1),
						order: orderSeq,
						snip:  snip,
						detail: SnippetDetail{
							AttachmentID: doc.attachmentID,
							SectionID:    secID,
							Kind:         kind,
							Section:      secTitle,
							File:         suppFile,
						},
					})
				}
				return nil
			}
			if err := emitPass(startOff); err != nil {
				return nil, nil, err
			}
			if startOff > 0 && len(cands) < maxPaperSnippets {
				if err := emitPass(0); err != nil {
					return nil, nil, err
				}
			}
		}
	}

	if len(cands) == 0 {
		return nil, nil, nil
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].order < cands[j].order
	})
	if len(cands) > maxPaperSnippets {
		cands = cands[:maxPaperSnippets]
	}

	snippets := make([]Snippet, len(cands))
	details := make([]SnippetDetail, len(cands))
	for i, c := range cands {
		snippets[i] = c.snip
		details[i] = c.detail
	}
	return snippets, details, nil
}

func combineAnnotationText(quote, comment string) string {
	quote = strings.TrimSpace(quote)
	comment = strings.TrimSpace(comment)
	switch {
	case quote != "" && comment != "":
		return quote + "\n" + comment
	case quote != "":
		return quote
	default:
		return comment
	}
}

func (s *Searcher) resolveModelID(ctx context.Context) (string, error) {
	if s.embedder != nil && s.embedder.ModelID() != "" {
		return s.embedder.ModelID(), nil
	}
	if s.modelID != "" {
		return s.modelID, nil
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1 LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("search: query active embedding model: %w", err)
	}
	return id, nil
}

// paperEmbeddingVec loads the single stored int8 vector for paperID and modelID
// from paper_embeddings (migrations/0002_paper_index.sql).
func (s *Searcher) paperEmbeddingVec(ctx context.Context, paperID, modelID string) ([]int8, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT vec FROM paper_embeddings WHERE paper_id = ? AND model_id = ?`,
		paperID, modelID,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("search: query paper_embeddings: %w", err)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	vec := make([]int8, len(raw))
	for i, b := range raw {
		vec[i] = int8(b)
	}
	return vec, nil
}

func (s *Searcher) loadCitationRelations(
	ctx context.Context,
	paperID string,
	excludePrivate bool,
	fn func(paperID string, addedAt int64, cites, citedBy bool),
) error {
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}

	outRows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT p.id, p.added_at
		FROM refs r
		JOIN papers p ON p.id = r.matched_paper_id
		WHERE r.paper_id = ? AND r.matched_paper_id IS NOT NULL AND r.matched_paper_id <> ? AND p.deleted_at IS NULL`+privClause,
		paperID, paperID,
	)
	if err != nil {
		return fmt.Errorf("search: query outgoing citations: %w", err)
	}
	for outRows.Next() {
		var id string
		var addedAt int64
		if err := outRows.Scan(&id, &addedAt); err != nil {
			outRows.Close()
			return fmt.Errorf("search: scan outgoing citation: %w", err)
		}
		fn(id, addedAt, true, false)
	}
	if err := outRows.Err(); err != nil {
		outRows.Close()
		return fmt.Errorf("search: iterate outgoing citations: %w", err)
	}
	outRows.Close()

	inRows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT p.id, p.added_at
		FROM refs r
		JOIN papers p ON p.id = r.paper_id
		WHERE r.matched_paper_id = ? AND r.paper_id <> ? AND p.deleted_at IS NULL`+privClause,
		paperID, paperID,
	)
	if err != nil {
		return fmt.Errorf("search: query incoming citations: %w", err)
	}
	for inRows.Next() {
		var id string
		var addedAt int64
		if err := inRows.Scan(&id, &addedAt); err != nil {
			inRows.Close()
			return fmt.Errorf("search: scan incoming citation: %w", err)
		}
		fn(id, addedAt, false, true)
	}
	if err := inRows.Err(); err != nil {
		inRows.Close()
		return fmt.Errorf("search: iterate incoming citations: %w", err)
	}
	inRows.Close()
	return nil
}
