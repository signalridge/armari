package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/vindex"
)

type chunkSortMeta struct {
	addedAt int64
	ordinal int
}

func (s *Searcher) loadChunkSortMeta(ctx context.Context, chunkIDs []int64) (map[int64]chunkSortMeta, error) {
	out := make(map[int64]chunkSortMeta, len(chunkIDs))
	if len(chunkIDs) == 0 {
		return out, nil
	}
	const batchSize = 500
	for start := 0; start < len(chunkIDs); start += batchSize {
		end := min(start+batchSize, len(chunkIDs))
		part := chunkIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT c.id, p.added_at, c.ordinal
			FROM chunks c
			JOIN papers p ON p.id = c.paper_id
			WHERE c.id IN (%s)`, placeholders), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query chunk sort metadata: %w", err)
		}
		for rows.Next() {
			var id int64
			var m chunkSortMeta
			if err := rows.Scan(&id, &m.addedAt, &m.ordinal); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan chunk sort metadata: %w", err)
			}
			out[id] = m
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate chunk sort metadata: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

func (s *Searcher) syncVectorIndex(ctx context.Context, modelID string) error {
	loadable, ok := s.vindex.(LoadableVectorIndex)
	if !ok {
		return nil
	}
	return loadable.EnsureLoaded(ctx, s.vsource, modelID)
}

func readChunkCacheSigTx(ctx context.Context, tx *sql.Tx) (chunkPaperCacheSig, error) {
	var sig chunkPaperCacheSig
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(id), 0) FROM chunks`).
		Scan(&sig.chunkCount, &sig.maxChunkID); err != nil {
		return chunkPaperCacheSig{}, fmt.Errorf("search: read chunk cache stats: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN deleted_at IS NULL THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN deleted_at IS NULL THEN seq ELSE 0 END), 0),
			COALESCE(SUM(revision), 0)
		FROM papers`).
		Scan(&sig.activePaperCount, &sig.activePaperSeqSum, &sig.paperRevisionSum); err != nil {
		return chunkPaperCacheSig{}, fmt.Errorf("search: read paper cache stats: %w", err)
	}
	return sig, nil
}

func (s *Searcher) ensureChunkCache(ctx context.Context) (map[int64][]int64, error) {
	probeTx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("search: begin chunk cache probe tx: %w", err)
	}
	sig, err := readChunkCacheSigTx(ctx, probeTx)
	_ = probeTx.Rollback()
	if err != nil {
		return nil, err
	}

	s.cacheMu.RLock()
	if s.chunkCache.loaded && s.chunkCache.sig == sig {
		bySeq := s.chunkCache.byPaperSeq
		s.cacheMu.RUnlock()
		return bySeq, nil
	}
	s.cacheMu.RUnlock()

	s.loadCacheMu.Lock()
	defer s.loadCacheMu.Unlock()

	// Snapshot the signature and chunk-paper mapping inside a single read
	// transaction so the cached signature always matches the loaded rows and
	// never relies on connection-local PRAGMA data_version across pooled conns.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("search: begin chunk cache load tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	sig, err = readChunkCacheSigTx(ctx, tx)
	if err != nil {
		return nil, err
	}

	s.cacheMu.RLock()
	if s.chunkCache.loaded && s.chunkCache.sig == sig {
		bySeq := s.chunkCache.byPaperSeq
		s.cacheMu.RUnlock()
		return bySeq, nil
	}
	s.cacheMu.RUnlock()

	rows, err := tx.QueryContext(ctx, `
		SELECT c.id, p.seq
		FROM chunks c
		JOIN papers p ON p.id = c.paper_id
		WHERE p.deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("search: load chunk-paper index: %w", err)
	}
	defer rows.Close()

	bySeq := make(map[int64][]int64)
	for rows.Next() {
		var chunkID, seq int64
		if err := rows.Scan(&chunkID, &seq); err != nil {
			return nil, fmt.Errorf("search: scan chunk-paper index: %w", err)
		}
		bySeq[seq] = append(bySeq[seq], chunkID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate chunk-paper index: %w", err)
	}

	s.cacheMu.Lock()
	s.chunkCache = chunkPaperCache{
		loaded:     true,
		sig:        sig,
		byPaperSeq: bySeq,
	}
	s.cacheMu.Unlock()
	return bySeq, nil
}

func (s *Searcher) buildAllowBitmap(ctx context.Context, candidates candidateSet) (*vindex.Bitmap, error) {
	bySeq, err := s.ensureChunkCache(ctx)
	if err != nil {
		return nil, err
	}
	bm := vindex.NewBitmap()
	for _, p := range candidates.Papers {
		if ids, ok := bySeq[p.Seq]; ok {
			bm.Add(ids...)
		}
	}
	return bm, nil
}

func (s *Searcher) buildRelatedAllowBitmap(ctx context.Context, excludePaperID string, excludePrivate bool) (*vindex.Bitmap, error) {
	excluded, err := hasExcludedPapers(ctx, s.db, excludePrivate)
	if err != nil {
		return nil, err
	}
	// If no papers are deleted or private, pass nil so vindex scans without bitmap overhead;
	// source paper's own chunks are excluded after search via over-fetching.
	if !excluded {
		return nil, nil
	}

	bySeq, err := s.ensureChunkCache(ctx)
	if err != nil {
		return nil, err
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
		if ids, ok := bySeq[seq]; ok {
			bm.Add(ids...)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: iterate related candidate seqs: %w", err)
	}
	return bm, nil
}

func (s *Searcher) loadChunks(ctx context.Context, chunkIDs []int64, candidates candidateSet, excludePrivate bool) ([]fusedPassage, error) {
	if len(chunkIDs) == 0 {
		return nil, nil
	}
	out := make([]fusedPassage, 0, len(chunkIDs))
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	const batchSize = 500
	for start := 0; start < len(chunkIDs); start += batchSize {
		end := min(start+batchSize, len(chunkIDs))
		part := chunkIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}

		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT
				c.id, c.paper_id, p.title, p.added_at, p.private, c.ordinal, c.kind, c.section_path,
				c.text, c.token_count, c.page_start, c.rects, c.attachment_id,
				COALESCE(pd.attachment_sha256, a.sha256, '') AS locator_sha256
			FROM chunks c
			JOIN papers p ON p.id = c.paper_id
			LEFT JOIN attachments a ON a.id = c.attachment_id
			LEFT JOIN parsed_docs pd ON pd.id = c.doc_id
			WHERE c.id IN (%s) AND p.deleted_at IS NULL%s`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query chunk details: %w", err)
		}
		for rows.Next() {
			var fp fusedPassage
			var privInt int
			if err := rows.Scan(
				&fp.chunkID, &fp.paperID, &fp.paperTitle, &fp.addedAt, &privInt, &fp.ordinal, &fp.kind, &fp.sectionPath,
				&fp.text, &fp.tokenCount, &fp.pageStart, &fp.rects, &fp.attachmentID,
				&fp.locatorSHA256,
			); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan chunk details: %w", err)
			}
			fp.paperPrivate = privInt != 0
			if excludePrivate && fp.paperPrivate {
				continue
			}
			if !candidates.AllPapers {
				if _, ok := candidates.ByID[fp.paperID]; !ok {
					continue
				}
			}
			out = append(out, fp)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate chunk details: %w", err)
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

type paperDetails struct {
	id          string
	citationKey string
	title       string
	authors     []string
	year        *int
	venue       string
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
			SELECT id, COALESCE(citation_key, ''), title, year,
				CASE WHEN venue_short <> '' THEN venue_short ELSE venue END AS venue_display
			FROM papers
			WHERE id IN (%s) AND deleted_at IS NULL%s`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query paper details: %w", err)
		}
		for rows.Next() {
			var pd paperDetails
			var year sql.NullInt64
			if err := rows.Scan(&pd.id, &pd.citationKey, &pd.title, &year, &pd.venue); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan paper details: %w", err)
			}
			if year.Valid {
				y := int(year.Int64)
				pd.year = &y
			}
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
			name := formatAuthorName(family, given, literal)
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

func formatAuthorName(family, given, literal string) string {
	return model.FormatCreatorName(family, given, literal)
}

func (s *Searcher) loadMainPDFs(ctx context.Context, paperIDs []string, excludePrivate bool) (map[string]model.Attachment, error) {
	out := make(map[string]model.Attachment, len(paperIDs))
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
			WHERE a.paper_id IN (%s) AND a.role = 'main' AND a.content_type = 'application/pdf' AND p.deleted_at IS NULL%s`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query main attachments: %w", err)
		}
		for rows.Next() {
			att, err := scanAttachment(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[att.PaperID] = att
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate main attachments: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

func (s *Searcher) loadAttachmentsByID(ctx context.Context, attIDs []string, excludePrivate bool) (map[string]model.Attachment, error) {
	out := make(map[string]model.Attachment, len(attIDs))
	if len(attIDs) == 0 {
		return out, nil
	}
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	const batchSize = 500
	for start := 0; start < len(attIDs); start += batchSize {
		end := min(start+batchSize, len(attIDs))
		part := attIDs[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}

		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT a.id, a.paper_id, a.role, a.link_mode, a.path, a.content_type, a.sha256, a.size, a.mtime, a.page_count, a.has_text_layer, a.state, a.added_at
			FROM attachments a
			JOIN papers p ON p.id = a.paper_id
			WHERE a.id IN (%s) AND p.deleted_at IS NULL%s`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: query attachments by id: %w", err)
		}
		for rows.Next() {
			att, err := scanAttachment(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[att.ID] = att
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate attachments by id: %w", err)
		}
		rows.Close()
	}
	return out, nil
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

func (s *Searcher) paperCentroid(ctx context.Context, paperID, modelID string) ([]int8, int, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.vec
		FROM embeddings e
		JOIN chunks c ON c.id = e.chunk_id
		WHERE e.model_id = ? AND c.paper_id = ?`, modelID, paperID)
	if err != nil {
		return nil, 0, fmt.Errorf("search: query paper embeddings: %w", err)
	}
	defer rows.Close()

	var sum []float64
	count := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, 0, fmt.Errorf("search: scan paper embedding: %w", err)
		}
		if len(raw) == 0 {
			continue
		}
		if sum == nil {
			sum = make([]float64, len(raw))
		} else if len(raw) != len(sum) {
			return nil, 0, fmt.Errorf("search: embedding dim mismatch %d != %d", len(raw), len(sum))
		}
		for i, b := range raw {
			sum[i] += float64(int8(b))
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("search: iterate paper embeddings: %w", err)
	}
	if count == 0 || len(sum) == 0 {
		return nil, 0, nil
	}

	var normSq float64
	for _, v := range sum {
		normSq += v * v
	}
	if normSq == 0 {
		return nil, count, nil
	}
	inv := 1.0 / math.Sqrt(normSq)
	f32 := make([]float32, len(sum))
	for i, v := range sum {
		f32[i] = float32(v * inv)
	}
	return embed.QuantizeInt8(f32), count, nil
}

type chunkPaperInfo struct {
	paperID string
	addedAt int64
}

func (s *Searcher) lookupChunkPapers(ctx context.Context, hits []vindex.Hit, excludePrivate bool) (map[int64]chunkPaperInfo, error) {
	out := make(map[int64]chunkPaperInfo, len(hits))
	if len(hits) == 0 {
		return out, nil
	}

	const batchSize = 500
	privClause := ""
	if excludePrivate {
		privClause = " AND p.private = 0"
	}
	for start := 0; start < len(hits); start += batchSize {
		end := min(start+batchSize, len(hits))
		part := hits[start:end]
		placeholders := strings.Repeat("?,", len(part)-1) + "?"
		args := make([]any, len(part))
		for i, h := range part {
			args[i] = h.ID
		}
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT c.id, p.id, p.added_at
			FROM chunks c
			JOIN papers p ON p.id = c.paper_id
			WHERE c.id IN (%s) AND p.deleted_at IS NULL%s`, placeholders, privClause), args...)
		if err != nil {
			return nil, fmt.Errorf("search: lookup chunk papers: %w", err)
		}
		for rows.Next() {
			var cid int64
			var info chunkPaperInfo
			if err := rows.Scan(&cid, &info.paperID, &info.addedAt); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search: scan chunk paper: %w", err)
			}
			out[cid] = info
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search: iterate chunk papers: %w", err)
		}
		rows.Close()
	}
	return out, nil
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

	// Outgoing citations (paperID cites matched_paper_id).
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

	// Incoming citations (p cites paperID).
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

func estimateTokenCount(s string) int {
	n := len([]rune(strings.TrimSpace(s)))
	if n == 0 {
		return 0
	}
	return max(1, (n+3)/4)
}
