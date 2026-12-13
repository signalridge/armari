package library

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library/query"
	"github.com/signalridge/armari/internal/domain/model"
)

// Sort specifies the ordering of papers returned by List.
type Sort string

const (
	// SortDefault orders by BM25 relevance when a full-text query is present,
	// and by added_at descending otherwise.
	SortDefault Sort = ""
	// SortAddedDesc orders by added_at descending, then seq descending.
	SortAddedDesc Sort = "added_desc"
	// SortAddedAsc orders by added_at ascending, then seq ascending.
	SortAddedAsc Sort = "added_asc"
	// SortUpdatedDesc orders by updated_at descending, then seq descending.
	SortUpdatedDesc Sort = "updated_desc"
	// SortYearDesc orders by year descending (NULLs last), then added_at descending.
	SortYearDesc Sort = "year_desc"
	// SortYearAsc orders by year ascending (NULLs last), then added_at descending.
	SortYearAsc Sort = "year_asc"
	// SortTitleAsc orders by title case-insensitively ascending.
	SortTitleAsc Sort = "title_asc"
	// SortTitleDesc orders by title case-insensitively descending.
	SortTitleDesc Sort = "title_desc"
	// SortRatingDesc orders by rating descending, then added_at descending.
	SortRatingDesc Sort = "rating_desc"
	// SortRelevance orders by FTS BM25 score when full-text terms are present.
	SortRelevance Sort = "relevance"
)

// ListOptions controls paper listing queries.
type ListOptions struct {
	Query          string
	ExtraQueries   []string // additional filter queries (e.g. smart-filter ancestor chain) ANDed with Query
	Sort           Sort
	Offset         int
	Limit          int
	OnlyDeleted    bool  // list trash (deleted_at IS NOT NULL)
	ExcludePrivate bool  // exclude private papers (e.g., for MCP)
	AddedSince     int64 // optional Unix ms lower bound on papers.added_at
}

// List queries active (non-deleted) papers matching queryStr using query.Parse,
// query.Split, query.CompileFilter, and paper_fts. It returns lightweight
// model.Paper projections suitable for list views and the total matching count.
func (s *Store) List(ctx context.Context, queryStr string, sort Sort, offset, limit int) ([]model.Paper, int, error) {
	return s.ListWithOptions(ctx, ListOptions{
		Query:  queryStr,
		Sort:   sort,
		Offset: offset,
		Limit:  limit,
	})
}

// ListTrash queries soft-deleted papers in the trash (deleted_at IS NOT NULL).
func (s *Store) ListTrash(ctx context.Context, queryStr string, sort Sort, offset, limit int) ([]model.Paper, int, error) {
	return s.ListWithOptions(ctx, ListOptions{
		Query:       queryStr,
		Sort:        sort,
		Offset:      offset,
		Limit:       limit,
		OnlyDeleted: true,
	})
}

// ListWithOptions queries papers according to opts and returns list-projected
// model.Paper records plus the total count before offset/limit.
func (s *Store) ListWithOptions(ctx context.Context, opts ListOptions) ([]model.Paper, int, error) {
	if opts.Offset < 0 {
		opts.Offset = 0
	}

	ast, err := query.Parse(opts.Query)
	if err != nil {
		return nil, 0, err
	}
	for _, eq := range opts.ExtraQueries {
		if strings.TrimSpace(eq) == "" {
			continue
		}
		extraAST, err := query.Parse(eq)
		if err != nil {
			return nil, 0, err
		}
		if extraAST == nil {
			continue
		}
		if ast == nil {
			ast = extraAST
		} else {
			ast = query.AndExpr{Pos: extraAST.SpanPos(), Left: ast, Right: extraAST}
		}
	}
	filter, text, err := query.Split(ast)
	if err != nil {
		return nil, 0, err
	}

	var whereParts []string
	var args []any

	if opts.OnlyDeleted {
		whereParts = append(whereParts, `papers.deleted_at IS NOT NULL`)
	} else {
		whereParts = append(whereParts, `papers.deleted_at IS NULL`)
	}
	if opts.ExcludePrivate {
		whereParts = append(whereParts, `papers.private = 0`)
	}
	if opts.AddedSince > 0 {
		whereParts = append(whereParts, `papers.added_at >= ?`)
		args = append(args, opts.AddedSince)
	}

	if !filter.Empty() {
		filterSQL, filterArgs, err := query.CompileFilter(filter)
		if err != nil {
			return nil, 0, err
		}
		if filterSQL != "" {
			whereParts = append(whereParts, "("+filterSQL+")")
			args = append(args, filterArgs...)
		}
	}

	var joinSQL string
	ftsActive := false
	if !text.Empty() {
		ftsExpr := query.ToFTSExpr(text.Expr)
		matchStr, matchErr := ftsindex.TryMatchExpr(ftsExpr)
		if matchErr == nil {
			if matchStr != "" {
				ftsActive = true
				joinSQL = `JOIN paper_fts ON paper_fts.rowid = papers.seq`
				whereParts = append(whereParts, `paper_fts MATCH ?`)
				args = append(args, matchStr)
			} else {
				// Non-empty text containing only non-indexable punctuation matches nothing.
				return []model.Paper{}, 0, nil
			}
		} else {
			ftsSQL, ftsArgs, err := ftsindex.CompileSQL(ftsExpr, "paper_fts", "papers.seq")
			if err != nil {
				return nil, 0, err
			}
			if ftsSQL == "" {
				return []model.Paper{}, 0, nil
			}
			whereParts = append(whereParts, "("+ftsSQL+")")
			args = append(args, ftsArgs...)
		}
	}

	orderSQL, err := buildOrderClause(opts.Sort, ftsActive, opts.OnlyDeleted)
	if err != nil {
		return nil, 0, err
	}

	whereSQL := strings.Join(whereParts, " AND ")

	var total int
	countQuery := `SELECT COUNT(*) FROM papers ` + joinSQL + ` WHERE ` + whereSQL
	if err := s.db.Reader().QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("library: count papers: %w", err)
	}
	if total == 0 {
		return []model.Paper{}, 0, nil
	}

	selectQuery := `
		SELECT
			papers.id, papers.seq, papers.status, papers.type, papers.title,
			papers.year, papers.date, papers.venue, papers.venue_short,
			papers.doi, papers.arxiv_id, papers.citation_key,
			papers.rating, papers.flagged, papers.private, papers.read_status,
			papers.added_at, papers.updated_at, papers.deleted_at
		FROM papers ` + joinSQL + `
		WHERE ` + whereSQL + `
		ORDER BY ` + orderSQL

	queryArgs := append([]any{}, args...)
	if opts.Limit > 0 {
		selectQuery += ` LIMIT ? OFFSET ?`
		queryArgs = append(queryArgs, opts.Limit, opts.Offset)
	} else if opts.Offset > 0 {
		selectQuery += ` LIMIT -1 OFFSET ?`
		queryArgs = append(queryArgs, opts.Offset)
	}

	rows, err := s.db.Reader().QueryContext(ctx, selectQuery, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("library: list papers: %w", err)
	}
	defer rows.Close()

	var papers []model.Paper
	var paperIDs []string
	for rows.Next() {
		var p model.Paper
		var year, deletedAt sql.NullInt64
		var date, doi, arxivID, citationKey sql.NullString
		var flagged, private int
		if err := rows.Scan(
			&p.ID, &p.Seq, &p.Status, &p.Type, &p.Title,
			&year, &date, &p.Venue, &p.VenueShort,
			&doi, &arxivID, &citationKey,
			&p.Rating, &flagged, &private, &p.ReadStatus,
			&p.AddedAt, &p.UpdatedAt, &deletedAt,
		); err != nil {
			return nil, 0, fmt.Errorf("library: scan paper list row: %w", err)
		}
		if year.Valid {
			y := int(year.Int64)
			p.Year = &y
		}
		p.Date = date.String
		p.DOI = doi.String
		p.ArXivID = arxivID.String
		p.CitationKey = citationKey.String
		p.Flagged = flagged != 0
		p.Private = private != 0
		if deletedAt.Valid {
			d := deletedAt.Int64
			p.DeletedAt = &d
		}
		papers = append(papers, p)
		paperIDs = append(paperIDs, p.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("library: iterate paper list rows: %w", err)
	}

	if len(papers) == 0 {
		return []model.Paper{}, total, nil
	}

	creatorsMap, err := loadCreatorsForPapers(ctx, s.db.Reader(), paperIDs)
	if err != nil {
		return nil, 0, err
	}
	tagsMap, err := loadTagsForPapers(ctx, s.db.Reader(), paperIDs)
	if err != nil {
		return nil, 0, err
	}
	colsMap, err := loadCollectionsForPapers(ctx, s.db.Reader(), paperIDs)
	if err != nil {
		return nil, 0, err
	}
	attsMap, err := loadAttachmentsForPapers(ctx, s.db.Reader(), paperIDs)
	if err != nil {
		return nil, 0, err
	}

	for i := range papers {
		pid := papers[i].ID
		papers[i].Creators = nonNilCreators(creatorsMap[pid])
		papers[i].Tags = nonNilTags(tagsMap[pid])
		papers[i].Collections = colsMap[pid]
		papers[i].Attachments = attsMap[pid]
	}

	return papers, total, nil
}

func buildOrderClause(sort Sort, ftsActive bool, onlyDeleted bool) (string, error) {
	switch sort {
	case SortDefault:
		if ftsActive {
			return `bm25(paper_fts) ASC, papers.added_at DESC, papers.seq DESC`, nil
		}
		if onlyDeleted {
			return `papers.deleted_at DESC, papers.seq DESC`, nil
		}
		return `papers.added_at DESC, papers.seq DESC`, nil
	case SortRelevance:
		if ftsActive {
			return `bm25(paper_fts) ASC, papers.added_at DESC, papers.seq DESC`, nil
		}
		return `papers.added_at DESC, papers.seq DESC`, nil
	case SortAddedDesc:
		return `papers.added_at DESC, papers.seq DESC`, nil
	case SortAddedAsc:
		return `papers.added_at ASC, papers.seq ASC`, nil
	case SortUpdatedDesc:
		return `papers.updated_at DESC, papers.seq DESC`, nil
	case SortYearDesc:
		return `(papers.year IS NULL) ASC, papers.year DESC, papers.added_at DESC, papers.seq DESC`, nil
	case SortYearAsc:
		return `(papers.year IS NULL) ASC, papers.year ASC, papers.added_at DESC, papers.seq DESC`, nil
	case SortTitleAsc:
		return `papers.title COLLATE NOCASE ASC, papers.seq ASC`, nil
	case SortTitleDesc:
		return `papers.title COLLATE NOCASE DESC, papers.seq DESC`, nil
	case SortRatingDesc:
		return `papers.rating DESC, papers.added_at DESC, papers.seq DESC`, nil
	default:
		return "", fmt.Errorf("%w: unsupported sort %q", ErrInvalidInput, sort)
	}
}
