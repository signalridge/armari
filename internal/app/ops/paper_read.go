package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/errs"
)

// PaperOutlineIn is the input for paper.outline (MCP get_paper_outline).
type PaperOutlineIn struct {
	Paper        op.Selector `json:"paper" jsonschema:"Paper selector (id, citationKey, doi, or arxiv)"`
	AttachmentID string      `json:"attachmentId,omitzero" jsonschema:"Optional attachment ID filter"`
	MaxDepth     int         `json:"maxDepth,omitzero" jsonschema:"Optional maximum outline heading depth (0 = all)"`
	Budget       op.Budget   `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// OutlinePageView exposes printed page labels and garbled-page warnings.
type OutlinePageView struct {
	Page    int    `json:"page"` // 1-based physical page
	Label   string `json:"label"`
	Garbled bool   `json:"garbled,omitzero"`
}

// OutlineTableView exposes one structured table entry in paper.outline.
type OutlineTableView struct {
	ID      string `json:"id"`
	Page    int    `json:"page"` // 1-based physical page
	Caption string `json:"caption,omitzero"`
	Rows    int    `json:"rows"`
	Tokens  int    `json:"tokens"`
	Hash    string `json:"hash"`
}

// OutlineNodeView exposes one hierarchical outline node in paper.outline.
type OutlineNodeView struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Level  int    `json:"level"`
	Parent string `json:"parent,omitzero"`
	Kind   string `json:"kind"`
	Pages  [2]int `json:"pages"` // 1-based inclusive
	Tokens int    `json:"tokens"`
	Hash   string `json:"hash"`
}

// AttachmentOutlineView holds the outline tree, table list, and page labels for one attachment.
type AttachmentOutlineView struct {
	AttachmentID    string             `json:"attachmentId"`
	Role            string             `json:"role"`
	SHA256          string             `json:"sha256,omitzero"`
	Parser          string             `json:"parser,omitzero"`
	ParserVersion   string             `json:"parserVersion,omitzero"`
	Status          string             `json:"status"`
	HasGarbledPages bool               `json:"hasGarbledPages,omitzero"`
	PageCount       int                `json:"pageCount"`
	PageLabels      []OutlinePageView  `json:"pageLabels,omitzero"`
	Tables          []OutlineTableView `json:"tables,omitzero"`
	Nodes           []OutlineNodeView  `json:"nodes,omitzero"`
}

// PaperOutlineOut is the output for paper.outline.
type PaperOutlineOut struct {
	PaperID     string                  `json:"paperId"`
	Title       string                  `json:"title"`
	CitationKey string                  `json:"citationKey,omitzero"`
	Attachments []AttachmentOutlineView `json:"attachments"`
	Truncated   bool                    `json:"truncated,omitzero"`
	Warnings    []errs.Warning          `json:"warnings,omitzero"`
}

// PaperGetContentIn is the input for paper.get-content (MCP read_paper).
type PaperGetContentIn struct {
	Paper        op.Selector `json:"paper" jsonschema:"Paper selector"`
	AttachmentID string      `json:"attachmentId,omitzero" jsonschema:"Optional attachment ID; defaults to main PDF"`
	Node         string      `json:"node,omitzero" jsonschema:"Outline node ID (e.g. s0001); mutually exclusive with pages and table"`
	Pages        string      `json:"pages,omitzero" jsonschema:"1-based page range spec (e.g. '3-5,8'); mutually exclusive with node and table"`
	Table        string      `json:"table,omitzero" jsonschema:"Outline table ID (e.g. t01); mutually exclusive with node and pages"`
	Format       string      `json:"format,omitzero" jsonschema:"Output format for tables: markdown (default) or csv"`
	MaxTokens    int         `json:"maxTokens,omitzero" jsonschema:"Token budget per page (default 4000, max 32000)"`
	Page         op.Page     `json:"page,omitzero" jsonschema:"Pagination cursor for long sections"`
	Known        []string    `json:"known,omitzero" jsonschema:"Node/table/page 8-hex hashes already completely read by the caller (pass only hashes from non-truncated reads for stateless dedupe)"`
	Budget       op.Budget   `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// PaperGetContentOut is the output for paper.get-content.
type PaperGetContentOut struct {
	PaperID         string         `json:"paperId"`
	AttachmentID    string         `json:"attachmentId"`
	SHA256          string         `json:"sha256,omitzero"`
	NodeID          string         `json:"nodeId,omitzero"`
	TableID         string         `json:"tableId,omitzero"`
	Title           string         `json:"title,omitzero"`
	Hash            string         `json:"hash"`
	Unchanged       bool           `json:"unchanged,omitzero"`
	Text            string         `json:"text,omitzero"`
	Format          string         `json:"format,omitzero"`
	Tokens          int            `json:"tokens"`
	Pages           [2]int         `json:"pages"` // 1-based inclusive
	PageLabels      [2]string      `json:"pageLabels,omitzero"`
	Locator         *LocatorView   `json:"locator,omitzero"`
	OpenURL         string         `json:"openUrl,omitzero"`
	HasGarbledPages bool           `json:"hasGarbledPages,omitzero"`
	NextCursor      string         `json:"nextCursor,omitzero"`
	Truncated       bool           `json:"truncated,omitzero"`
	Warnings        []errs.Warning `json:"warnings,omitzero"`
}

// PaperGrepIn is the input for paper.grep (MCP search_in_paper).
type PaperGrepIn struct {
	Papers            []op.Selector `json:"papers" jsonschema:"1 to 20 paper selectors to search within"`
	Pattern           string        `json:"pattern,omitzero" jsonschema:"Linear-time Go RE2 regular expression"`
	Query             string        `json:"query,omitzero" jsonschema:"Literal substring to match when pattern is omitted"`
	CaseSensitive     bool          `json:"caseSensitive,omitzero" jsonschema:"Enable case-sensitive matching"`
	IncludeReferences bool          `json:"includeReferences,omitzero" jsonschema:"Also search inside References sections"`
	Limit             int           `json:"limit,omitzero" jsonschema:"Maximum matching lines (default 50, max 200)"`
	Budget            op.Budget     `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// PaperGrepMatchView represents one matching line inside a paper.
type PaperGrepMatchView struct {
	PaperID       string       `json:"paperId"`
	CitationKey   string       `json:"citationKey,omitzero"`
	Title         string       `json:"title"`
	AttachmentID  string       `json:"attachmentId"`
	SectionID     string       `json:"sectionId,omitzero"`
	Section       string       `json:"section,omitzero"`
	Line          int          `json:"line"`
	Text          string       `json:"text"`
	ContextBefore string       `json:"contextBefore,omitzero"`
	ContextAfter  string       `json:"contextAfter,omitzero"`
	Highlights    [][2]int     `json:"highlights,omitzero"`
	Locator       *LocatorView `json:"locator,omitzero"`
	OpenURL       string       `json:"openUrl,omitzero"`
}

// PaperGrepOut is the output for paper.grep.
type PaperGrepOut struct {
	Matches       []PaperGrepMatchView `json:"matches"`
	Truncated     bool                 `json:"truncated,omitzero"`
	ScannedPapers int                  `json:"scannedPapers"`
	Warnings      []errs.Warning       `json:"warnings,omitzero"`
}

func registerPaperReadOps(r *op.Registry, deps SearchDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "paper.outline",
		Description:    "Read a paper's uncompressed outline tree, table inventory, and printed page labels without decompressing full text.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_paper_outline",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in PaperOutlineIn) (PaperOutlineOut, error) {
		return handlePaperOutline(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "paper.get-content",
		Description:    "Read lossless text for a section node, 1-based page range, or Markdown/CSV table with stateless known:[hash] deduplication.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "read_paper",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in PaperGetContentIn) (PaperGetContentOut, error) {
		return handlePaperGetContent(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "paper.grep",
		Description:    "Run linear-time Go RE2 regex or literal search inside 1 to 20 papers, returning matching lines with PDF locators.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "search_in_paper",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in PaperGrepIn) (PaperGrepOut, error) {
		return handlePaperGrep(ctx, deps, caller, in)
	})
}

func mapSearchReadError(err error) error {
	switch {
	case errors.Is(err, search.ErrPaperNotFound),
		errors.Is(err, search.ErrAttachmentNotFound),
		errors.Is(err, search.ErrNodeNotFound),
		errors.Is(err, search.ErrTableNotFound),
		errors.Is(err, search.ErrNotIndexed):
		return errs.New(errs.CodeNotFound, err.Error())
	case errors.Is(err, search.ErrInvalidQuery),
		errors.Is(err, search.ErrInvalidRange),
		errors.Is(err, search.ErrInvalidFilter),
		errors.Is(err, search.ErrInvalidMode):
		return errs.New(errs.CodeInvalidArgument, err.Error())
	default:
		return errs.Wrap(errs.CodeInternal, "search read", err)
	}
}

func handlePaperOutline(ctx context.Context, deps SearchDeps, caller op.Caller, in PaperOutlineIn) (PaperOutlineOut, error) {
	if deps.Searcher == nil {
		return PaperOutlineOut{}, errs.New(errs.CodeUnavailable, "search backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return PaperOutlineOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return PaperOutlineOut{}, err
	}

	res, err := deps.Searcher.Outline(ctx, search.OutlineRequest{
		PaperID:        paperID,
		AttachmentID:   strings.TrimSpace(in.AttachmentID),
		MaxDepth:       in.MaxDepth,
		ExcludePrivate: !caller.CanSeePrivate(),
	})
	if err != nil {
		return PaperOutlineOut{}, mapSearchReadError(err)
	}

	atts := make([]AttachmentOutlineView, 0, len(res.Attachments))
	for _, a := range res.Attachments {
		pages := make([]OutlinePageView, len(a.Pages))
		for i, p := range a.Pages {
			pages[i] = OutlinePageView{
				Page:    i + 1,
				Label:   p.Label,
				Garbled: p.Garbled,
			}
		}
		tables := make([]OutlineTableView, len(a.Tables))
		for i, t := range a.Tables {
			tables[i] = OutlineTableView{
				ID:      t.ID,
				Page:    t.Page + 1,
				Caption: t.Caption,
				Rows:    t.Rows,
				Tokens:  t.Tokens,
				Hash:    t.Hash,
			}
		}
		nodes := make([]OutlineNodeView, len(a.Nodes))
		for i, n := range a.Nodes {
			nodes[i] = OutlineNodeView{
				ID:     n.ID,
				Title:  n.Title,
				Level:  n.Level,
				Parent: n.Parent,
				Kind:   n.Kind,
				Pages:  [2]int{n.Pages[0] + 1, n.Pages[1] + 1},
				Tokens: n.Tokens,
				Hash:   n.Hash,
			}
		}
		atts = append(atts, AttachmentOutlineView{
			AttachmentID:    a.AttachmentID,
			Role:            a.Role,
			SHA256:          a.SHA256,
			Parser:          a.Parser,
			ParserVersion:   a.ParserVersion,
			Status:          a.Status,
			HasGarbledPages: a.HasGarbledPages,
			PageCount:       a.PageCount,
			PageLabels:      pages,
			Tables:          tables,
			Nodes:           nodes,
		})
	}

	packed := atts
	truncated := false
	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err = op.PackWithinBudget(atts, in.Budget.MaxBytes, func(prefix []AttachmentOutlineView, trunc bool) (any, error) {
			return PaperOutlineOut{
				PaperID:     res.PaperID,
				Title:       res.Title,
				CitationKey: res.CitationKey,
				Attachments: prefix,
				Truncated:   trunc,
				Warnings:    appendTruncated(nil, trunc),
			}, nil
		})
		if err != nil {
			return PaperOutlineOut{}, err
		}
	}

	return PaperOutlineOut{
		PaperID:     res.PaperID,
		Title:       res.Title,
		CitationKey: res.CitationKey,
		Attachments: packed,
		Truncated:   truncated,
		Warnings:    appendTruncated(nil, truncated),
	}, nil
}

func handlePaperGetContent(ctx context.Context, deps SearchDeps, caller op.Caller, in PaperGetContentIn) (PaperGetContentOut, error) {
	if deps.Searcher == nil {
		return PaperGetContentOut{}, errs.New(errs.CodeUnavailable, "search backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return PaperGetContentOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return PaperGetContentOut{}, err
	}

	fp, err := hashOpInput(struct {
		LibraryID      string
		PaperID        string
		AttachmentID   string
		Node           string
		Pages          string
		Table          string
		Format         string
		MaxTokens      int
		ExcludePrivate bool
		PolicyRevision uint64
	}{
		caller.LibraryID,
		paperID,
		strings.TrimSpace(in.AttachmentID),
		strings.TrimSpace(in.Node),
		strings.TrimSpace(in.Pages),
		strings.TrimSpace(in.Table),
		strings.ToLower(strings.TrimSpace(in.Format)),
		in.MaxTokens,
		!caller.CanSeePrivate(),
		caller.PolicyRevision,
	})
	if err != nil {
		return PaperGetContentOut{}, err
	}

	cursor, err := decodeOffsetCursor(in.Page.Cursor, "paper.get-content", fp, "line")
	if err != nil {
		return PaperGetContentOut{}, err
	}

	res, err := deps.Searcher.GetContent(ctx, search.ContentRequest{
		PaperID:        paperID,
		AttachmentID:   strings.TrimSpace(in.AttachmentID),
		NodeID:         strings.TrimSpace(in.Node),
		Pages:          strings.TrimSpace(in.Pages),
		TableID:        strings.TrimSpace(in.Table),
		Format:         strings.TrimSpace(in.Format),
		MaxTokens:      in.MaxTokens,
		Cursor:         cursor,
		Known:          in.Known,
		ExcludePrivate: !caller.CanSeePrivate(),
	})
	if err != nil {
		return PaperGetContentOut{}, mapSearchReadError(err)
	}

	out := PaperGetContentOut{
		PaperID:         res.PaperID,
		AttachmentID:    res.AttachmentID,
		SHA256:          res.SHA256,
		NodeID:          res.NodeID,
		TableID:         res.TableID,
		Title:           res.Title,
		Hash:            res.Hash,
		Unchanged:       res.Unchanged,
		Text:            res.Text,
		Format:          res.Format,
		Tokens:          res.Tokens,
		Pages:           [2]int{res.Pages[0] + 1, res.Pages[1] + 1},
		PageLabels:      res.PageLabels,
		Locator:         toLocatorView(res.Locator),
		OpenURL:         buildOpenURL(caller, res.Locator),
		HasGarbledPages: res.HasGarbledPages,
		Truncated:       res.Truncated,
	}

	// Optional byte-budget packing by line prefix when Budget.MaxBytes is set.
	if in.Budget.MaxBytes > 0 && !out.Unchanged && out.Text != "" {
		lines := strings.Split(out.Text, "\n")
		packedLines, _, budgetTrunc, err := op.PackWithinBudget(lines, in.Budget.MaxBytes, func(prefix []string, trunc bool) (any, error) {
			cp := out
			cp.Text = strings.Join(prefix, "\n")
			cp.Tokens = docjson.EstimateTokens(cp.Text)
			cp.Truncated = out.Truncated || trunc
			cp.Warnings = appendTruncated(nil, cp.Truncated)
			if cp.Truncated {
				nextLine := cursor + len(prefix)
				if !trunc && res.NextCursor > nextLine {
					nextLine = res.NextCursor
				}
				cur, cErr := encodeOffsetCursor("paper.get-content", fp, "line", nextLine)
				if cErr != nil {
					return nil, cErr
				}
				cp.NextCursor = cur
			}
			return cp, nil
		})
		if err != nil {
			return PaperGetContentOut{}, err
		}
		out.Text = strings.Join(packedLines, "\n")
		out.Tokens = docjson.EstimateTokens(out.Text)
		if budgetTrunc {
			out.Truncated = true
			res.NextCursor = cursor + len(packedLines)
		}
	}

	if out.Truncated && res.NextCursor > 0 {
		nextCur, err := encodeOffsetCursor("paper.get-content", fp, "line", res.NextCursor)
		if err != nil {
			return PaperGetContentOut{}, err
		}
		out.NextCursor = nextCur
		out.Warnings = appendTruncated(nil, true)
	}
	return out, nil
}

func handlePaperGrep(ctx context.Context, deps SearchDeps, caller op.Caller, in PaperGrepIn) (PaperGrepOut, error) {
	if deps.Searcher == nil {
		return PaperGrepOut{}, errs.New(errs.CodeUnavailable, "search backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return PaperGrepOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	if len(in.Papers) == 0 || len(in.Papers) > search.MaxGrepPapers {
		return PaperGrepOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("papers must contain 1..%d paper selectors", search.MaxGrepPapers))
	}
	if strings.TrimSpace(in.Pattern) == "" && strings.TrimSpace(in.Query) == "" {
		return PaperGrepOut{}, errs.New(errs.CodeInvalidArgument, "pattern or query is required")
	}

	paperIDs := make([]string, 0, len(in.Papers))
	seen := make(map[string]struct{}, len(in.Papers))
	for _, sel := range in.Papers {
		pid, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, sel, false)
		if err != nil {
			return PaperGrepOut{}, err
		}
		if _, dup := seen[pid]; !dup {
			seen[pid] = struct{}{}
			paperIDs = append(paperIDs, pid)
		}
	}

	res, err := deps.Searcher.Grep(ctx, search.GrepRequest{
		PaperIDs:          paperIDs,
		Pattern:           in.Pattern,
		Query:             in.Query,
		CaseSensitive:     in.CaseSensitive,
		IncludeReferences: in.IncludeReferences,
		Limit:             in.Limit,
		ExcludePrivate:    !caller.CanSeePrivate(),
	})
	if err != nil {
		return PaperGrepOut{}, mapSearchReadError(err)
	}

	matches := make([]PaperGrepMatchView, 0, len(res.Matches))
	for _, m := range res.Matches {
		matches = append(matches, PaperGrepMatchView{
			PaperID:       m.PaperID,
			CitationKey:   m.CitationKey,
			Title:         m.Title,
			AttachmentID:  m.AttachmentID,
			SectionID:     m.SectionID,
			Section:       m.Section,
			Line:          m.Line,
			Text:          m.Text,
			ContextBefore: m.ContextBefore,
			ContextAfter:  m.ContextAfter,
			Highlights:    m.Highlights,
			Locator:       toLocatorView(m.Locator),
			OpenURL:       buildOpenURL(caller, m.Locator),
		})
	}

	packed := matches
	truncated := res.Truncated
	if in.Budget.MaxBytes > 0 {
		var budgetTrunc bool
		packed, _, budgetTrunc, err = op.PackWithinBudget(matches, in.Budget.MaxBytes, func(prefix []PaperGrepMatchView, trunc bool) (any, error) {
			return PaperGrepOut{
				Matches:       prefix,
				Truncated:     res.Truncated || trunc,
				ScannedPapers: res.ScannedPapers,
				Warnings:      appendTruncated(nil, res.Truncated || trunc),
			}, nil
		})
		if err != nil {
			return PaperGrepOut{}, err
		}
		truncated = truncated || budgetTrunc
	}

	return PaperGrepOut{
		Matches:       packed,
		Truncated:     truncated,
		ScannedPapers: res.ScannedPapers,
		Warnings:      appendTruncated(nil, truncated),
	}, nil
}
