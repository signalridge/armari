package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/platform/errs"
)

func handleComparisonGet(ctx context.Context, deps ExtractDeps, caller op.Caller, in ComparisonGetIn) (ComparisonGetOut, error) {
	if deps.Extract == nil {
		return ComparisonGetOut{}, errs.New(errs.CodeUnavailable, "extraction service is not configured")
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return ComparisonGetOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return ComparisonGetOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	limit, err := in.Page.Normalize()
	if err != nil {
		return ComparisonGetOut{}, err
	}

	schemaID := resolveExtractSchemaID(in.SchemaID)
	sch, err := extract.GetSchema(ctx, deps.DB.Reader(), schemaID)
	if err != nil {
		return ComparisonGetOut{}, mapExtractErr(err)
	}
	schemaName := sch.Name

	fp, err := hashOpInput(struct {
		Scope         op.Scope
		SchemaID      string
		Fields        []string
		CanSeePrivate bool
	}{in.Scope, schemaID, in.Fields, caller.CanSeePrivate()})
	if err != nil {
		return ComparisonGetOut{}, err
	}
	offset, err := decodeOffsetCursor(in.Page.Cursor, "comparison.get", fp, "addedDesc")
	if err != nil {
		return ComparisonGetOut{}, err
	}

	packEmptyComparison := func(out ComparisonGetOut) (ComparisonGetOut, error) {
		if in.Budget.MaxBytes <= 0 {
			return out, nil
		}
		_, _, _, bErr := op.PackWithinBudget([]ComparisonRowView{}, in.Budget.MaxBytes, func(_ []ComparisonRowView, _ bool) (any, error) {
			return out, nil
		})
		if bErr != nil {
			return ComparisonGetOut{}, bErr
		}
		return out, nil
	}

	scopedIDs, empty, err := resolveVisibleScopePaperIDs(ctx, deps.DB, caller, in.Scope, false, false, 0)
	if err != nil {
		return ComparisonGetOut{}, err
	}
	if empty || len(scopedIDs) == 0 {
		return packEmptyComparison(ComparisonGetOut{
			SchemaID:   schemaID,
			SchemaName: schemaName,
			Data:       []ComparisonRowView{},
		})
	}

	type paperMetaRow struct {
		id          string
		title       string
		year        *int
		venue       string
		citationKey string
	}
	type metaQueryResult struct {
		rows           []paperMetaRow
		extractedCount int
	}
	metaRes, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (metaQueryResult, error) {
		ph, args := library.InPlaceholders(scopedIDs)
		q := `SELECT id, title, year, CASE WHEN venue_short <> '' THEN venue_short ELSE venue END, COALESCE(citation_key, '')
			FROM papers
			WHERE id IN (` + ph + `) AND deleted_at IS NULL`
		if !caller.CanSeePrivate() {
			q += ` AND private = 0`
		}
		q += ` ORDER BY added_at DESC, id ASC`
		r, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return metaQueryResult{}, fmt.Errorf("query comparison papers: %w", err)
		}
		defer r.Close()
		var out []paperMetaRow
		var visibleIDs []string
		for r.Next() {
			var row paperMetaRow
			var yr sql.NullInt64
			if err := r.Scan(&row.id, &row.title, &yr, &row.venue, &row.citationKey); err != nil {
				return metaQueryResult{}, fmt.Errorf("scan comparison paper: %w", err)
			}
			if yr.Valid {
				v := int(yr.Int64)
				row.year = &v
			}
			out = append(out, row)
			visibleIDs = append(visibleIDs, row.id)
		}
		if err := r.Err(); err != nil {
			return metaQueryResult{}, err
		}
		var extCount int
		if len(visibleIDs) > 0 {
			extPH, extArgs := library.InPlaceholders(visibleIDs)
			extQ := `SELECT COUNT(DISTINCT paper_id) FROM extractions WHERE schema_id = ? AND paper_id IN (` + extPH + `)`
			allArgs := append([]any{schemaID}, extArgs...)
			if err := tx.QueryRowContext(ctx, extQ, allArgs...).Scan(&extCount); err != nil {
				return metaQueryResult{}, fmt.Errorf("count comparison extractions: %w", err)
			}
		}
		return metaQueryResult{rows: out, extractedCount: extCount}, nil
	})
	if err != nil {
		return ComparisonGetOut{}, errs.Wrap(errs.CodeInternal, "load comparison papers", err)
	}
	metaRows, totalExtracted := metaRes.rows, metaRes.extractedCount

	total := len(metaRows)
	if offset >= total {
		return packEmptyComparison(ComparisonGetOut{
			SchemaID:       schemaID,
			SchemaName:     schemaName,
			Total:          total,
			ExtractedCount: totalExtracted,
			Data:           []ComparisonRowView{},
		})
	}
	end := min(offset+limit, total)
	hasMore := end < total
	pageRows := metaRows[offset:end]

	var fieldSet map[string]bool
	if len(in.Fields) > 0 {
		fieldSet = make(map[string]bool, len(in.Fields))
		for _, f := range in.Fields {
			if norm := normalizeCompareFieldKey(f); norm != "" {
				fieldSet[norm] = true
			}
		}
	}

	items := make([]ComparisonRowView, 0, len(pageRows))
	for _, meta := range pageRows {
		view, err := deps.Extract.GetExtraction(ctx, meta.id, schemaID)
		if err != nil {
			return ComparisonGetOut{}, mapExtractErr(err)
		}
		projected := projectExtractionView(view, caller)
		if schemaName == "" && projected.SchemaName != "" {
			schemaName = projected.SchemaName
		}
		data := projected.Data
		if len(fieldSet) > 0 && len(data) > 0 {
			filteredData := make(map[string]any, len(fieldSet))
			for k, v := range data {
				if fieldSet[normalizeCompareFieldKey(k)] {
					filteredData[k] = v
				}
			}
			data = filteredData
		}
		var evList []ExtractionEvidenceView
		if len(fieldSet) == 0 {
			evList = projected.Evidence
		} else {
			for _, ev := range projected.Evidence {
				root := strings.Split(strings.Split(ev.Path, ".")[0], "[")[0]
				if fieldSet[normalizeCompareFieldKey(ev.Path)] || fieldSet[normalizeCompareFieldKey(root)] {
					evList = append(evList, ev)
				}
			}
		}
		items = append(items, ComparisonRowView{
			PaperID:       meta.id,
			Title:         meta.title,
			Year:          meta.year,
			Venue:         meta.venue,
			CitationKey:   meta.citationKey,
			Extracted:     projected.Extracted,
			SchemaVersion: projected.SchemaVersion,
			Model:         projected.Model,
			Data:          data,
			Evidence:      evList,
		})
	}

	packed := items
	truncated := false
	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err = op.PackWithinBudget(items, in.Budget.MaxBytes, func(prefix []ComparisonRowView, trunc bool) (any, error) {
			hm := hasMore || trunc
			var cur string
			if hm {
				var cErr error
				cur, cErr = encodeOffsetCursor("comparison.get", fp, "addedDesc", offset+len(prefix))
				if cErr != nil {
					return nil, cErr
				}
			}
			return ComparisonGetOut{
				SchemaID:       schemaID,
				SchemaName:     schemaName,
				Total:          total,
				ExtractedCount: totalExtracted,
				Data:           prefix,
				NextCursor:     cur,
				Warnings:       comparisonWarnings(total, totalExtracted, trunc),
			}, nil
		})
		if err != nil {
			return ComparisonGetOut{}, err
		}
		if truncated && len(packed) < len(items) {
			hasMore = true
		}
	}

	var nextCursor string
	if hasMore {
		nextCursor, err = encodeOffsetCursor("comparison.get", fp, "addedDesc", offset+len(packed))
		if err != nil {
			return ComparisonGetOut{}, err
		}
	}

	return ComparisonGetOut{
		SchemaID:       schemaID,
		SchemaName:     schemaName,
		Total:          total,
		ExtractedCount: totalExtracted,
		Data:           packed,
		NextCursor:     nextCursor,
		Warnings:       comparisonWarnings(total, totalExtracted, truncated),
	}, nil
}

// comparisonWarnings reports papers in scope that have no extraction for the schema (notProcessed) and
// a budget-truncated page (truncatedByBudget).
func comparisonWarnings(total, extracted int, truncated bool) []errs.Warning {
	var out []errs.Warning
	if missing := total - extracted; missing > 0 {
		out = append(out, errs.Warning{Code: errs.CodeNotProcessed, Details: map[string]any{"papers": missing}})
	}
	return appendTruncated(out, truncated)
}

func normalizeCompareFieldKey(raw string) string {
	k := strings.TrimSpace(raw)
	switch k {
	case "paper_type", "paperType":
		return "paperType"
	case "research_problem", "researchProblem":
		return "researchProblem"
	case "future_work", "futureWork":
		return "futureWork"
	case "code_url", "codeUrl":
		return "codeUrl"
	case "is_proposed", "isProposed":
		return "isProposed"
	default:
		return k
	}
}

func projectExtractionView(v *extract.ExtractionView, caller op.Caller) ExtractionViewOut {
	if v == nil {
		return ExtractionViewOut{}
	}
	var dataMap map[string]any
	if len(v.Data) > 0 {
		_ = json.Unmarshal(v.Data, &dataMap)
		if v.SchemaID == extract.BuiltinPaperCardSchemaID && dataMap != nil {
			dataMap = camelCaseBuiltinPaperCard(dataMap)
		}
	}
	evidence := make([]ExtractionEvidenceView, 0, len(v.Evidence))
	for _, ev := range v.Evidence {
		evidence = append(evidence, ExtractionEvidenceView{
			Path:      ev.Path,
			Quote:     ev.Quote,
			Check:     ev.Check,
			Locator:   toLocatorView(ev.Locator),
			OpenURL:   buildOpenURL(caller, ev.Locator),
			Confirmed: ev.Check == extract.CheckConfirmed,
		})
	}
	anns := make([]ExtractionAnnotationView, 0, len(v.ItemAnnotations))
	for _, a := range v.ItemAnnotations {
		anns = append(anns, ExtractionAnnotationView{
			Path:                  a.Path,
			Edited:                a.Edited,
			Confirmed:             a.Confirmed,
			FromPreviousVersion:   a.FromPreviousVersion,
			SchemaVersionMismatch: a.SchemaVersionMismatch,
			EditSchemaVersion:     a.EditSchemaVersion,
		})
	}
	edits := make([]ExtractionEditView, 0, len(v.Edits))
	for _, ed := range v.Edits {
		var val any
		if len(ed.Value) > 0 {
			_ = json.Unmarshal(ed.Value, &val)
		}
		edits = append(edits, ExtractionEditView{
			Path:          ed.Path,
			Op:            ed.Op,
			Value:         val,
			SchemaVersion: ed.SchemaVersion,
			Locator:       toLocatorView(ed.Locator),
			UpdatedAt:     ed.UpdatedAt,
		})
	}
	return ExtractionViewOut{
		Extracted:       v.Extracted,
		Message:         v.Message,
		PaperID:         v.PaperID,
		SchemaID:        v.SchemaID,
		SchemaName:      v.SchemaName,
		SchemaVersion:   v.SchemaVersion,
		Model:           v.Model,
		InputHash:       v.InputHash,
		CreatedAt:       v.CreatedAt,
		Data:            dataMap,
		Evidence:        evidence,
		ItemAnnotations: anns,
		Edits:           edits,
	}
}

func camelCaseBuiltinPaperCard(in map[string]any) map[string]any {
	keyMap := map[string]string{
		"paper_type":       "paperType",
		"research_problem": "researchProblem",
		"future_work":      "futureWork",
		"code_url":         "codeUrl",
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		mapped := k
		if c, ok := keyMap[k]; ok {
			mapped = c
		}
		if k == "results" {
			if rows, ok := v.([]any); ok {
				converted := make([]any, 0, len(rows))
				for _, row := range rows {
					if rmap, ok := row.(map[string]any); ok {
						cp := make(map[string]any, len(rmap))
						for rk, rv := range rmap {
							if rk == "is_proposed" {
								cp["isProposed"] = rv
							} else {
								cp[rk] = rv
							}
						}
						converted = append(converted, cp)
					} else {
						converted = append(converted, row)
					}
				}
				out[mapped] = converted
				continue
			}
		}
		out[mapped] = v
	}
	return out
}

func resolveExtractionSchemaVersionTx(ctx context.Context, q rowQueryer, schemaID string) (int, error) {
	var ver int
	err := q.QueryRowContext(ctx, `SELECT version FROM extraction_schemas WHERE id = ?`, schemaID).Scan(&ver)
	if errors.Is(err, sql.ErrNoRows) {
		if schemaID == extract.BuiltinPaperCardSchemaID {
			return extract.BuiltinPaperCardSchemaVersion, nil
		}
		return 0, errs.New(errs.CodeNotFound, fmt.Sprintf("extraction schema %q not found", schemaID))
	}
	if err != nil {
		return 0, errs.Wrap(errs.CodeInternal, "load extraction schema version", err)
	}
	if ver <= 0 {
		ver = 1
	}
	return ver, nil
}

func loadPaperChunksForEstimateTx(ctx context.Context, q rowQueryer, paperID string) ([]extract.ChunkInput, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT c.kind, c.section_path, c.text, COALESCE(c.attachment_id, ''), COALESCE(a.sha256, ''),
		       c.page_start, c.page_end, c.token_count
		FROM chunks c
		LEFT JOIN attachments a ON a.id = c.attachment_id
		LEFT JOIN parsed_docs d ON d.id = c.doc_id
		WHERE c.paper_id = ? AND c.kind <> 'note'
		  AND (c.doc_id IS NULL OR d.is_current = 1)
		ORDER BY c.ordinal ASC, c.id ASC
	`, paperID)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "query paper chunks", err)
	}
	defer rows.Close()

	var chunks []extract.ChunkInput
	for rows.Next() {
		var ch extract.ChunkInput
		var pStart, pEnd sql.NullInt64
		if err := rows.Scan(
			&ch.Kind, &ch.SectionPath, &ch.Text, &ch.AttachmentID, &ch.AttachmentSHA256,
			&pStart, &pEnd, &ch.TokenCount,
		); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "scan paper chunk", err)
		}
		if pStart.Valid {
			v := int(pStart.Int64)
			ch.PageStart = &v
		}
		if pEnd.Valid {
			v := int(pEnd.Int64)
			ch.PageEnd = &v
		}
		chunks = append(chunks, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "iterate paper chunks", err)
	}
	return chunks, nil
}

func hasCachedExtractionTx(ctx context.Context, q rowQueryer, paperID, schemaID string, schemaVersion int, modelID, inputHash string) (bool, error) {
	var hit int
	var err error
	if modelID != "" {
		err = q.QueryRowContext(ctx, `
			SELECT 1 FROM extractions
			WHERE paper_id = ? AND schema_id = ? AND schema_version = ? AND model = ? AND input_hash = ?
			LIMIT 1
		`, paperID, schemaID, schemaVersion, modelID, inputHash).Scan(&hit)
	} else {
		err = q.QueryRowContext(ctx, `
			SELECT 1 FROM extractions
			WHERE paper_id = ? AND schema_id = ? AND schema_version = ? AND input_hash = ?
			LIMIT 1
		`, paperID, schemaID, schemaVersion, inputHash).Scan(&hit)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errs.Wrap(errs.CodeInternal, "check cached extraction", err)
	}
	return hit == 1, nil
}

func isResultGrounded(evidence []extract.Evidence, res extract.ResultItem) bool {
	k := strings.TrimSpace(res.K)
	if k == "" || len(evidence) == 0 {
		return false
	}
	itemPath := extract.FormatKeyPath("results", k, "")
	prefix := itemPath + "."
	for _, ev := range evidence {
		if (ev.Path == itemPath || strings.HasPrefix(ev.Path, prefix)) && ev.Check != extract.CheckNoQuote {
			return true
		}
	}
	return false
}

func summarizeExtractionView(v *extract.ExtractionView) ExtractionSummaryView {
	out := ExtractionSummaryView{
		PaperID:       v.PaperID,
		Extracted:     v.Extracted,
		SchemaID:      v.SchemaID,
		SchemaVersion: v.SchemaVersion,
	}
	if !v.Extracted || v.Card == nil {
		return out
	}
	out.TLDR = strings.TrimSpace(v.Card.TLDR)
	out.PaperType = strings.TrimSpace(v.Card.PaperType)
	if len(v.Card.Methods) > 0 {
		names := make([]string, 0, 2)
		for _, m := range v.Card.Methods {
			if n := strings.TrimSpace(m.Name); n != "" {
				names = append(names, n)
				if len(names) >= 2 {
					break
				}
			}
		}
		out.Method = strings.Join(names, ", ")
	}
	if len(v.Card.Results) > 0 {
		chosen := v.Card.Results[0]
		bestTier := -1
		for _, r := range v.Card.Results {
			grounded := isResultGrounded(v.Evidence, r)
			tier := 0
			switch {
			case r.IsProposed && grounded:
				tier = 3
			case grounded:
				tier = 2
			case r.IsProposed:
				tier = 1
			}
			if tier > bestTier {
				bestTier = tier
				chosen = r
				if tier == 3 {
					break
				}
			}
		}
		val := strings.TrimSpace(chosen.Value)
		if unit := strings.TrimSpace(chosen.Unit); unit != "" && !strings.HasSuffix(val, unit) {
			val = strings.TrimSpace(val + " " + unit)
		}
		metric := strings.TrimSpace(chosen.Metric)
		dataset := strings.TrimSpace(chosen.Dataset)
		var b strings.Builder
		if metric != "" {
			b.WriteString(metric)
			if val != "" {
				b.WriteString(": ")
			}
		}
		b.WriteString(val)
		if dataset != "" {
			if b.Len() > 0 {
				b.WriteString(" · ")
			}
			b.WriteString(dataset)
		}
		out.BestResult = b.String()
	}
	return out
}
