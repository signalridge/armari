package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	citeKeyTemplateSettingKey = "citekey_template"
	defaultCitekeyTemplate    = "{author}{year}{title}"
)

// CiteTemplateStore abstracts reading and writing the citation key template setting.
type CiteTemplateStore interface {
	CitekeyTemplate(ctx context.Context) (string, error)
	SetCitekeyTemplate(ctx context.Context, tmpl string) error
}

// CiteDeps holds dependencies for citation and citation-template operations.
type CiteDeps struct {
	CommonDeps
	Settings CiteTemplateStore
	CSL      cite.CSLEngine // optional swappable CSL engine; defaults to Styles
	// Styles holds the CSL styles the user added; nil means bundled styles only.
	Styles            *cite.UserStyles
	AllowedImportDirs []string
}

// CitationExportIn is the input for citation.export.
type CitationExportIn struct {
	Scope         op.Scope `json:"scope" jsonschema:"Paper scope to export"`
	Format        string   `json:"format,omitzero" jsonschema:"Export format: bibtex (default), biblatex, ris, or csl-json"`
	SmartFilterID string   `json:"smartFilterId,omitzero" jsonschema:"Optional saved smart filter ID whose ancestor hierarchy queries are intersected"`
	OnlyDeleted   bool     `json:"onlyDeleted,omitzero" jsonschema:"When true, resolve only soft-deleted (trash) papers matching scope"`
}

// CitationExportOut is the output for citation.export.
type CitationExportOut struct {
	Format   string   `json:"format"`
	Count    int      `json:"count"`
	Text     string   `json:"text"`
	PaperIDs []string `json:"paperIds"`
}

// CitationLocatorIn specifies an optional in-text locator and affixes for one paper.
type CitationLocatorIn struct {
	PaperID        string `json:"paperId" jsonschema:"Paper ID or citation key this locator applies to"`
	Locator        string `json:"locator,omitzero" jsonschema:"Locator value such as page range (e.g. 42-45)"`
	Label          string `json:"label,omitzero" jsonschema:"CSL locator label (e.g. page, chapter, section, figure); defaults to page"`
	Prefix         string `json:"prefix,omitzero" jsonschema:"Optional text placed before the citation item (e.g. 'see ')"`
	Suffix         string `json:"suffix,omitzero" jsonschema:"Optional text placed after the citation item"`
	SuppressAuthor bool   `json:"suppressAuthor,omitzero" jsonschema:"Omit author name in author-date in-text citations"`
	AuthorOnly     bool   `json:"authorOnly,omitzero" jsonschema:"Render only the author name when supported"`
}

// CitationFormatIn is the input for citation.format.
type CitationFormatIn struct {
	Scope         op.Scope            `json:"scope" jsonschema:"Paper scope to format"`
	Style         string              `json:"style,omitzero" jsonschema:"CSL style ID: apa (default), gb-t-7714-2015, ieee, chicago-author-date, or a user-added style"`
	Locale        string              `json:"locale,omitzero" jsonschema:"Optional BCP 47 locale override (e.g. en-US, zh-CN, zh-TW, de-DE, ar); defaults to the style's default locale"`
	Mode          string              `json:"mode,omitzero" jsonschema:"Formatting mode: bibliography (default) or citation (in-text)"`
	SmartFilterID string              `json:"smartFilterId,omitzero" jsonschema:"Optional saved smart filter ID whose ancestor hierarchy queries are intersected"`
	OnlyDeleted   bool                `json:"onlyDeleted,omitzero" jsonschema:"When true, resolve only soft-deleted (trash) papers matching scope"`
	Locators      []CitationLocatorIn `json:"locators,omitzero" jsonschema:"Optional per-paper locator and affix metadata for citation mode"`
}

// FormattedCitationItem represents a single formatted entry in plain text and HTML.
type FormattedCitationItem struct {
	PaperID     string `json:"paperId"`
	CitationKey string `json:"citationKey,omitzero"`
	Text        string `json:"text"`
	HTML        string `json:"html"`
}

// CitationFormatOut is the output for citation.format.
type CitationFormatOut struct {
	Style    string                  `json:"style"`
	Locale   string                  `json:"locale"`
	Mode     string                  `json:"mode"`
	Count    int                     `json:"count"`
	Text     string                  `json:"text"`
	HTML     string                  `json:"html"`
	PaperIDs []string                `json:"paperIds"`
	Items    []FormattedCitationItem `json:"items"`
}

// CitationStyleListIn is the input for citation-style.list.
type CitationStyleListIn struct{}

// CitationStyleAddIn is the input for citation-style.add.
type CitationStyleAddIn struct {
	IdempotentMeta
	Path string `json:"path" armari:"localPath" jsonschema:"Local .csl file, for example from https://www.zotero.org/styles"`
}

// CitationStyleRemoveIn is the input for citation-style.remove.
type CitationStyleRemoveIn struct {
	IdempotentMeta
	ID string `json:"id" jsonschema:"ID of a user-added style from citation-style.list"`
}

// CitationStyleRemoveOut is the output for citation-style.remove.
type CitationStyleRemoveOut struct {
	ID      string `json:"id"`
	Removed bool   `json:"removed"`
}

// CitationStyleView describes a bundled or user-added CSL citation style.
type CitationStyleView struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	ShortTitle    string `json:"shortTitle,omitzero"`
	Category      string `json:"category"`
	DefaultLocale string `json:"defaultLocale"`
	License       string `json:"license"`
	UserAdded     bool   `json:"userAdded,omitzero"`
}

// CitationStyleListOut is the output for citation-style.list.
type CitationStyleListOut struct {
	Styles  []CitationStyleView `json:"styles"`
	Locales []string            `json:"locales"`
}

// CitationCheckIn is the input for citation.check.
type CitationCheckIn struct {
	Text string   `json:"text,omitzero" jsonschema:"Draft LaTeX or Pandoc Markdown text to scan for citation keys"`
	Keys []string `json:"keys,omitzero" jsonschema:"Explicit citation keys to verify against visible library papers"`
}

// CitationCheckItemView reports the check status for a single citation key.
type CitationCheckItemView struct {
	Key     string   `json:"key"`
	Status  string   `json:"status"` // ok, incomplete, missing, duplicate
	PaperID string   `json:"paperId,omitzero"`
	Title   string   `json:"title,omitzero"`
	Issues  []string `json:"issues,omitzero"`
}

// CitationCheckOut is the output for citation.check.
type CitationCheckOut struct {
	TotalKeys     int                     `json:"totalKeys"`
	FoundCount    int                     `json:"foundCount"`
	MissingKeys   []string                `json:"missingKeys"`
	DuplicateKeys []string                `json:"duplicateKeys"`
	Items         []CitationCheckItemView `json:"items"`
}

// CitationRegenerateIn is the input for citation.regenerate.
type CitationRegenerateIn struct {
	op.WriteMeta
	Paper    op.Selector `json:"paper" jsonschema:"Target paper selector"`
	Template string      `json:"template,omitzero" jsonschema:"Optional citation key template override"`
}

// CitationRegenerateOut is the output for citation.regenerate.
type CitationRegenerateOut struct {
	PaperID     string            `json:"paperId"`
	OldKey      string            `json:"oldKey,omitzero"`
	CitationKey string            `json:"citationKey"`
	Revision    int64             `json:"revision"`
	DryRun      bool              `json:"dryRun,omitzero"`
	Changes     []op.DryRunChange `json:"changes,omitzero"`
}

// CitationTemplateGetIn is the input for citation-template.get.
type CitationTemplateGetIn struct{}

// CitationTemplateView is the output for citation-template.get and citation-template.set.
type CitationTemplateView struct {
	Template  string `json:"template"`
	IsDefault bool   `json:"isDefault"`
	DryRun    bool   `json:"dryRun,omitzero"`
}

// CitationTemplateSetIn is the input for citation-template.set.
type CitationTemplateSetIn struct {
	op.WriteMeta
	Template string `json:"template" jsonschema:"Citation key template pattern"`
}

// RegisterCite registers citation.* and citation-template.* operations on r.
func RegisterCite(r *op.Registry, deps CiteDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "citation.export",
		Description:    "Export citations for visible papers in bibtex, biblatex, ris, or csl-json format.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "export_citations",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in CitationExportIn) (CitationExportOut, error) {
		return handleCitationExport(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "citation.format",
		Description:    "Format bibliography entries or in-text citations for visible papers using a bundled or user-added CSL 1.0.2 style and locale.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "format_citations",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in CitationFormatIn) (CitationFormatOut, error) {
		return handleCitationFormat(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "citation-style.list",
		Description:    "List bundled and user-added CSL 1.0.2 citation styles and supported locales.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "list_citation_styles",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in CitationStyleListIn) (CitationStyleListOut, error) {
		return handleCitationStyleList(deps), nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "citation-style.add",
		Description:    "Add a CSL 1.0.2 citation style from a local .csl file, replacing an earlier copy of the same style.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonLocalOnly), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in CitationStyleAddIn) (CitationStyleView, error) {
		return handleCitationStyleAdd(deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "citation-style.remove",
		Description:    "Remove a user-added CSL citation style. Bundled styles cannot be removed.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonLocalOnly), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in CitationStyleRemoveIn) (CitationStyleRemoveOut, error) {
		return handleCitationStyleRemove(deps, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "citation.check",
		Description:    "Verify draft citation keys against visible papers in the library and flag missing, duplicate, or incomplete references.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "check_citations",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in CitationCheckIn) (CitationCheckOut, error) {
		return handleCitationCheck(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "citation.regenerate",
		Description:    "Regenerate and persist a unique citation key for a visible paper.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "regenerate_citation_key",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in CitationRegenerateIn) (CitationRegenerateOut, error) {
		return handleCitationRegenerate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "citation-template.get",
		Description:    "Get the configured citation key generation template.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in CitationTemplateGetIn) (CitationTemplateView, error) {
		return handleCitationTemplateGet(ctx, deps)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "citation-template.set",
		Description:    "Set the citation key generation template.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in CitationTemplateSetIn) (CitationTemplateView, error) {
		return handleCitationTemplateSet(ctx, deps, caller, in)
	})
}

const citeExportBatchSize = 500

func loadCiteEntriesForIDs(ctx context.Context, db *store.DB, paperIDs []string) ([]cite.Entry, error) {
	if len(paperIDs) == 0 {
		return nil, nil
	}
	return withReadTx(ctx, db.Reader(), func(tx *sql.Tx) ([]cite.Entry, error) {
		return loadCiteEntriesForIDsTx(ctx, tx, paperIDs)
	})
}

func loadCiteEntriesForIDsTx(ctx context.Context, q rowQueryer, paperIDs []string) ([]cite.Entry, error) {
	if len(paperIDs) == 0 {
		return nil, nil
	}
	entries := make([]cite.Entry, 0, len(paperIDs))
	for start := 0; start < len(paperIDs); start += citeExportBatchSize {
		end := min(start+citeExportBatchSize, len(paperIDs))
		chunk := paperIDs[start:end]

		inClause, args := library.IDInClause("id", chunk)
		rows, err := q.QueryContext(ctx, `
			SELECT
				id, type, title, abstract,
				year, date, venue, venue_short, volume, issue, pages, publisher,
				doi, arxiv_id, pmid, url, language, citation_key, extra
			FROM papers
			WHERE `+inClause, args...)
		if err != nil {
			return nil, fmt.Errorf("load citation papers: %w", err)
		}
		papersByID := make(map[string]model.Paper, len(chunk))
		for rows.Next() {
			var p model.Paper
			var year sql.NullInt64
			var date, volume, issue, pages, publisher, doi, arxivID, pmid, urlStr, lang, citationKey sql.NullString
			var extraRaw sql.NullString
			if err := rows.Scan(
				&p.ID, &p.Type, &p.Title, &p.Abstract,
				&year, &date, &p.Venue, &p.VenueShort, &volume, &issue, &pages, &publisher,
				&doi, &arxivID, &pmid, &urlStr, &lang, &citationKey, &extraRaw,
			); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan citation paper: %w", err)
			}
			if year.Valid {
				y := int(year.Int64)
				p.Year = &y
			}
			p.Date = date.String
			p.Volume = volume.String
			p.Issue = issue.String
			p.Pages = pages.String
			p.Publisher = publisher.String
			p.DOI = doi.String
			p.ArXivID = arxivID.String
			p.PMID = pmid.String
			p.URL = urlStr.String
			p.Language = lang.String
			p.CitationKey = citationKey.String
			if extraRaw.Valid && extraRaw.String != "" && extraRaw.String != "{}" {
				if err := json.Unmarshal([]byte(extraRaw.String), &p.Extra); err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("decode paper extra json: %w", err)
				}
			}
			papersByID[p.ID] = p
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate citation papers: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close citation papers: %w", err)
		}

		creatorsMap, err := loadCreatorsMap(ctx, q, chunk)
		if err != nil {
			return nil, err
		}
		tagsMap, err := loadTagsMap(ctx, q, chunk)
		if err != nil {
			return nil, err
		}

		for _, id := range chunk {
			p, ok := papersByID[id]
			if !ok {
				return nil, sql.ErrNoRows
			}
			p.Creators = creatorsMap[id]
			p.Tags = tagsMap[id]
			entries = append(entries, library.PaperToCiteEntry(p))
		}
	}
	return entries, nil
}

// resolveCiteScopePaperIDs resolves visible paper IDs for citation export/format.
// When the caller explicitly provides scope.IDs, their caller-supplied order is
// preserved (deduplicated first-seen) so numeric styles such as IEEE and
// GB/T 7714-2015 assign [1], [2], ... in the requested order.
func resolveCiteScopePaperIDs(ctx context.Context, db *store.DB, caller op.Caller, scope op.Scope, smartFilterID string, onlyDeleted bool) ([]string, bool, error) {
	if db == nil || db.Reader() == nil {
		return nil, false, errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	if onlyDeleted && !caller.CanSeeTrash() {
		return nil, false, errs.New(errs.CodePolicyDenied, "trash access is not permitted for this caller")
	}
	allowTrash := onlyDeleted && caller.CanSeeTrash()
	ids, err := withReadTx(ctx, db.Reader(), func(tx *sql.Tx) ([]string, error) {
		var extraQueries []string
		if strings.TrimSpace(smartFilterID) != "" {
			chain, err := library.ResolveSmartFilterChainQueriesTx(ctx, tx, smartFilterID)
			if err != nil {
				return nil, mapDomainError(err)
			}
			extraQueries = chain
		}
		compiled, err := compilePaperScopeWithExtraQueries(scope, extraQueries, true, caller.CanSeePrivate(), allowTrash, onlyDeleted)
		if err != nil {
			return nil, err
		}
		if compiled.forceEmpty {
			return nil, nil
		}

		q := compiled.cteSQL + `SELECT papers.id FROM papers ` + compiled.joinSQL
		if len(compiled.whereParts) > 0 {
			q += ` WHERE ` + strings.Join(compiled.whereParts, ` AND `)
		}
		q += ` ORDER BY papers.added_at DESC, papers.id DESC`
		rows, err := tx.QueryContext(ctx, q, compiled.args...)
		if err != nil {
			return nil, fmt.Errorf("resolve citation scope papers: %w", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, fmt.Errorf("scan citation scope paper id: %w", err)
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate citation scope paper ids: %w", err)
		}
		return out, nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(ids) == 0 {
		return nil, true, nil
	}

	// Preserve caller-supplied scope.IDs order (deduplicated first-seen,
	// intersected with the visible resolved IDs).
	if len(scope.IDs) > 0 {
		allowed := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			allowed[id] = struct{}{}
		}
		ordered := make([]string, 0, len(ids))
		seen := make(map[string]struct{}, len(ids))
		for _, rawID := range scope.IDs {
			id := strings.TrimSpace(rawID)
			if id == "" {
				continue
			}
			if _, ok := allowed[id]; !ok {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ordered = append(ordered, id)
		}
		return ordered, len(ordered) == 0, nil
	}

	return ids, false, nil
}

func handleCitationExport(ctx context.Context, deps CiteDeps, caller op.Caller, in CitationExportIn) (CitationExportOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return CitationExportOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	format := strings.ToLower(strings.TrimSpace(in.Format))
	if format == "" {
		format = "bibtex"
	}
	switch format {
	case "bibtex", "biblatex", "ris", "csl-json", "csljson", "csl":
	default:
		return CitationExportOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported citation export format %q", in.Format))
	}

	paperIDs, empty, err := resolveCiteScopePaperIDs(ctx, deps.DB, caller, in.Scope, in.SmartFilterID, in.OnlyDeleted)
	if err != nil {
		return CitationExportOut{}, err
	}
	if empty {
		return CitationExportOut{Format: normalizeCiteFormat(format), Count: 0, Text: "", PaperIDs: []string{}}, nil
	}

	entries, err := loadCiteEntriesForIDs(ctx, deps.DB, paperIDs)
	if err != nil {
		return CitationExportOut{}, err
	}

	var raw []byte
	normFmt := normalizeCiteFormat(format)
	switch normFmt {
	case "bibtex":
		raw, err = cite.ExportBibTeX(entries)
	case "biblatex":
		raw, err = cite.ExportBibLaTeX(entries)
	case "ris":
		raw, err = cite.ExportRIS(entries)
	case "csl-json":
		raw, err = cite.ExportCSLJSON(entries)
	}
	if err != nil {
		return CitationExportOut{}, errs.Wrap(errs.CodeInternal, "export citations", err)
	}
	return CitationExportOut{
		Format:   normFmt,
		Count:    len(entries),
		Text:     string(raw),
		PaperIDs: paperIDs,
	}, nil
}

func normalizeCiteFormat(f string) string {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "", "bibtex":
		return "bibtex"
	case "biblatex":
		return "biblatex"
	case "ris":
		return "ris"
	case "csl-json", "csljson", "csl":
		return "csl-json"
	default:
		return f
	}
}

func citationStyleView(st cite.CSLStyleInfo, userAdded bool) CitationStyleView {
	return CitationStyleView{
		ID:            st.ID,
		Title:         st.Title,
		ShortTitle:    st.ShortTitle,
		Category:      st.Category,
		DefaultLocale: st.DefaultLocale,
		License:       st.License,
		UserAdded:     userAdded,
	}
}

func handleCitationStyleAdd(deps CiteDeps, caller op.Caller, in CitationStyleAddIn) (CitationStyleView, error) {
	if deps.Styles == nil {
		return CitationStyleView{}, errs.New(errs.CodeUnavailable, "the style directory is not configured")
	}
	src, err := resolveLocalImportPath(caller, in.Path, deps.AllowedImportDirs)
	if err != nil {
		return CitationStyleView{}, err
	}
	info, err := deps.Styles.Add(src)
	if err != nil {
		return CitationStyleView{}, mapCitationStyleError(err)
	}
	return citationStyleView(info, true), nil
}

func handleCitationStyleRemove(deps CiteDeps, in CitationStyleRemoveIn) (CitationStyleRemoveOut, error) {
	if deps.Styles == nil {
		return CitationStyleRemoveOut{}, errs.New(errs.CodeUnavailable, "the style directory is not configured")
	}
	if err := deps.Styles.Remove(in.ID); err != nil {
		return CitationStyleRemoveOut{}, mapCitationStyleError(err)
	}
	return CitationStyleRemoveOut{ID: strings.ToLower(strings.TrimSpace(in.ID)), Removed: true}, nil
}

func mapCitationStyleError(err error) error {
	code := errs.CodeInternal
	switch {
	case errors.Is(err, cite.ErrCSLStyleNotFound):
		code = errs.CodeNotFound
	case errors.Is(err, cite.ErrInvalidCSLStyle), errors.Is(err, cite.ErrCSLStyleBundled):
		code = errs.CodeInvalidArgument
	}
	return errs.Wrap(code, err.Error(), err)
}

func handleCitationStyleList(deps CiteDeps) CitationStyleListOut {
	bundled, added := cite.ListBundledCSLStyles(), deps.Styles.List()
	styles := make([]CitationStyleView, 0, len(bundled)+len(added))
	for _, st := range bundled {
		styles = append(styles, citationStyleView(st, false))
	}
	for _, st := range added {
		styles = append(styles, citationStyleView(st, true))
	}
	return CitationStyleListOut{
		Styles:  styles,
		Locales: cite.ListBundledCSLLocales(),
	}
}

func handleCitationFormat(ctx context.Context, deps CiteDeps, caller op.Caller, in CitationFormatIn) (CitationFormatOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return CitationFormatOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
	}

	styleID := deps.Styles.Resolve(in.Style)
	if styleID == "" {
		return CitationFormatOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported citation style %q", in.Style))
	}

	localeTag, ok := cite.NormalizeCSLLocale(in.Locale)
	if !ok {
		return CitationFormatOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported citation locale %q", in.Locale))
	}

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = cite.CSLModeBibliography
	}
	if mode != cite.CSLModeBibliography && mode != cite.CSLModeCitation {
		return CitationFormatOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported citation format mode %q", in.Mode))
	}

	paperIDs, empty, err := resolveCiteScopePaperIDs(ctx, deps.DB, caller, in.Scope, in.SmartFilterID, in.OnlyDeleted)
	if err != nil {
		return CitationFormatOut{}, err
	}
	if empty {
		effLocale := localeTag
		if effLocale == "" {
			for _, st := range handleCitationStyleList(deps).Styles {
				if st.ID == styleID {
					effLocale = st.DefaultLocale
					break
				}
			}
			if effLocale == "" {
				effLocale = "en-US"
			}
		}
		return CitationFormatOut{
			Style:    styleID,
			Locale:   effLocale,
			Mode:     mode,
			Count:    0,
			Text:     "",
			HTML:     "",
			PaperIDs: []string{},
			Items:    []FormattedCitationItem{},
		}, nil
	}

	entries, err := loadCiteEntriesForIDs(ctx, deps.DB, paperIDs)
	if err != nil {
		return CitationFormatOut{}, err
	}

	var locators map[string]cite.CSLLocator
	if len(in.Locators) > 0 {
		locators = make(map[string]cite.CSLLocator, len(in.Locators))
		for _, loc := range in.Locators {
			pid := strings.TrimSpace(loc.PaperID)
			if pid == "" {
				continue
			}
			locators[pid] = cite.CSLLocator{
				Locator:        loc.Locator,
				Label:          loc.Label,
				Prefix:         loc.Prefix,
				Suffix:         loc.Suffix,
				SuppressAuthor: loc.SuppressAuthor,
				AuthorOnly:     loc.AuthorOnly,
			}
		}
	}

	engine := deps.CSL
	if engine == nil {
		engine = deps.Styles
	}
	formatted, err := engine.Format(styleID, localeTag, entries, cite.CSLFormatOptions{
		Style:    styleID,
		Locale:   localeTag,
		Mode:     mode,
		Locators: locators,
	})
	if err != nil {
		return CitationFormatOut{}, errs.Wrap(errs.CodeInternal, "format citations", err)
	}

	outItems := make([]FormattedCitationItem, 0, len(formatted.Items))
	orderedIDs := make([]string, 0, len(formatted.Items))
	for _, it := range formatted.Items {
		outItems = append(outItems, FormattedCitationItem{
			PaperID:     it.PaperID,
			CitationKey: it.CitationKey,
			Text:        it.Text,
			HTML:        it.HTML,
		})
		orderedIDs = append(orderedIDs, it.PaperID)
	}

	return CitationFormatOut{
		Style:    formatted.Style,
		Locale:   formatted.Locale,
		Mode:     formatted.Mode,
		Count:    len(outItems),
		Text:     formatted.Text,
		HTML:     formatted.HTML,
		PaperIDs: orderedIDs,
		Items:    outItems,
	}, nil
}

func handleCitationCheck(ctx context.Context, deps CiteDeps, caller op.Caller, in CitationCheckIn) (CitationCheckOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return CitationCheckOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
	}

	keys := search.ExtractCiteKeys(in.Text, in.Keys)
	if len(keys) == 0 {
		return CitationCheckOut{
			TotalKeys:     0,
			FoundCount:    0,
			MissingKeys:   []string{},
			DuplicateKeys: []string{},
			Items:         []CitationCheckItemView{},
		}, nil
	}

	type visiblePaperRow struct {
		ID      string
		Title   string
		Year    sql.NullInt64
		Venue   string
		DOI     sql.NullString
		Authors int
	}

	rowsByKey, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (map[string][]visiblePaperRow, error) {
		inClause, args := library.IDInClause("p.citation_key", keys)
		q := `
			SELECT p.id, p.citation_key, p.title, p.year, p.venue, p.doi,
			       (SELECT COUNT(*) FROM paper_creators pc WHERE pc.paper_id = p.id) AS author_count
			FROM papers p
			WHERE p.deleted_at IS NULL
			  AND ` + inClause
		if !caller.CanSeePrivate() {
			q += ` AND p.private = 0`
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("query citation keys: %w", err)
		}
		defer rows.Close()

		byKey := make(map[string][]visiblePaperRow)
		for rows.Next() {
			var r visiblePaperRow
			var ck string
			if err := rows.Scan(&r.ID, &ck, &r.Title, &r.Year, &r.Venue, &r.DOI, &r.Authors); err != nil {
				return nil, fmt.Errorf("scan citation key match: %w", err)
			}
			byKey[ck] = append(byKey[ck], r)
		}
		return byKey, rows.Err()
	})
	if err != nil {
		return CitationCheckOut{}, err
	}

	items := make([]CitationCheckItemView, 0, len(keys))
	missing := []string{}
	dups := []string{}
	found := 0

	for _, k := range keys {
		matches := rowsByKey[k]
		switch len(matches) {
		case 0:
			missing = append(missing, k)
			items = append(items, CitationCheckItemView{
				Key:    k,
				Status: "missing",
				Issues: []string{"citation key not found among visible papers"},
			})
		case 1:
			found++
			m := matches[0]
			var issues []string
			if strings.TrimSpace(m.Title) == "" {
				issues = append(issues, "missing title")
			}
			if m.Authors == 0 {
				issues = append(issues, "missing creators")
			}
			if !m.Year.Valid {
				issues = append(issues, "missing publication year")
			}
			status := "ok"
			if len(issues) > 0 {
				status = "incomplete"
			}
			items = append(items, CitationCheckItemView{
				Key:     k,
				Status:  status,
				PaperID: m.ID,
				Title:   m.Title,
				Issues:  issues,
			})
		default:
			dups = append(dups, k)
			items = append(items, CitationCheckItemView{
				Key:     k,
				Status:  "duplicate",
				PaperID: matches[0].ID,
				Title:   matches[0].Title,
				Issues:  []string{fmt.Sprintf("duplicate citation key matches %d visible papers", len(matches))},
			})
		}
	}

	return CitationCheckOut{
		TotalKeys:     len(keys),
		FoundCount:    found,
		MissingKeys:   missing,
		DuplicateKeys: dups,
		Items:         items,
	}, nil
}

func handleCitationRegenerate(ctx context.Context, deps CiteDeps, caller op.Caller, in CitationRegenerateIn) (CitationRegenerateOut, error) {
	if err := requireTxDB(deps.DB); err != nil {
		return CitationRegenerateOut{}, err
	}
	paperID, err := resolveSingleVisiblePaperID(ctx, deps.DB, caller, in.Paper, false)
	if err != nil {
		return CitationRegenerateOut{}, err
	}
	tmpl := strings.TrimSpace(in.Template)
	if tmpl == "" {
		tmpl, err = resolveCiteTemplate(ctx, deps)
		if err != nil {
			return CitationRegenerateOut{}, err
		}
	}

	inputHash, err := hashOpInput(struct {
		PaperID  string
		Template string
		ExpRev   *int64
	}{paperID, tmpl, in.ExpectedRevision})
	if err != nil {
		return CitationRegenerateOut{}, err
	}

	computeKeyInTx := func(tx *sql.Tx) (paperRecord, string, error) {
		rec, err := loadPaperRecordInTx(ctx, tx, paperID)
		if err != nil {
			return rec, "", err
		}
		if err := op.CheckRevision(in.ExpectedRevision, rec.revision); err != nil {
			return rec, "", err
		}
		base := cite.GenerateKeyWithTemplate(library.PaperToCiteEntry(rec.paper), tmpl)
		uniqueKey := cite.Unique(base, func(cand string) bool {
			var count int
			_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE citation_key = ? AND id != ?`, cand, paperID).Scan(&count)
			return count > 0
		})
		return rec, uniqueKey, nil
	}

	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (CitationRegenerateOut, error) {
			rec, uniqueKey, err := computeKeyInTx(tx)
			if err != nil {
				return CitationRegenerateOut{}, err
			}
			return CitationRegenerateOut{
				PaperID:     paperID,
				OldKey:      rec.paper.CitationKey,
				CitationKey: uniqueKey,
				Revision:    rec.revision,
				DryRun:      true,
				Changes: []op.DryRunChange{{
					Kind:   "update",
					Target: paperID,
					Detail: fmt.Sprintf("citationKey: %q -> %q", rec.paper.CitationKey, uniqueKey),
				}},
			}, nil
		})
	}

	type regenRef struct {
		PaperID  string `json:"paperId"`
		OldKey   string `json:"oldKey,omitzero"`
		NewKey   string `json:"newKey"`
		Revision int64  `json:"revision"`
	}

	out, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "citation.regenerate", in.WriteMeta),
		inputHash,
		func(tx *sql.Tx) (regenRef, error) {
			rec, uniqueKey, err := computeKeyInTx(tx)
			if err != nil {
				return regenRef{}, err
			}
			now := time.Now().UnixMilli()
			nextRev := rec.revision + 1
			if _, err := tx.ExecContext(ctx, `
				UPDATE papers SET citation_key = ?, revision = ?, updated_at = ? WHERE id = ?
			`, uniqueKey, nextRev, now, paperID); err != nil {
				return regenRef{}, fmt.Errorf("update citation_key: %w", err)
			}
			return regenRef{
				PaperID:  paperID,
				OldKey:   rec.paper.CitationKey,
				NewKey:   uniqueKey,
				Revision: nextRev,
			}, nil
		},
		func(_ context.Context, ref regenRef, replayed bool) (CitationRegenerateOut, error) {
			if !replayed {
				emitDomainEvent(deps.Events, event.DomainPaper, ref.PaperID)
			}
			return CitationRegenerateOut{
				PaperID:     ref.PaperID,
				OldKey:      ref.OldKey,
				CitationKey: ref.NewKey,
				Revision:    ref.Revision,
			}, nil
		},
	)
	if err != nil {
		return CitationRegenerateOut{}, err
	}
	return out, nil
}

func resolveCiteTemplate(ctx context.Context, deps CiteDeps) (string, error) {
	if deps.Settings != nil {
		t, err := deps.Settings.CitekeyTemplate(ctx)
		if err != nil {
			return "", errs.Wrap(errs.CodeInternal, "read citekey template", err)
		}
		if strings.TrimSpace(t) == "" {
			return defaultCitekeyTemplate, nil
		}
		return t, nil
	}
	if deps.DB != nil && deps.DB.Reader() != nil {
		var raw string
		err := deps.DB.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, citeKeyTemplateSettingKey).Scan(&raw)
		if err == sql.ErrNoRows {
			return defaultCitekeyTemplate, nil
		}
		if err != nil {
			return "", errs.Wrap(errs.CodeInternal, "read citekey template", err)
		}
		var tmpl string
		if err := json.Unmarshal([]byte(raw), &tmpl); err != nil {
			return "", errs.Wrap(errs.CodeInternal, "decode citekey template", err)
		}
		if strings.TrimSpace(tmpl) == "" {
			return defaultCitekeyTemplate, nil
		}
		return tmpl, nil
	}
	return defaultCitekeyTemplate, nil
}

func handleCitationTemplateGet(ctx context.Context, deps CiteDeps) (CitationTemplateView, error) {
	tmpl, err := resolveCiteTemplate(ctx, deps)
	if err != nil {
		return CitationTemplateView{}, err
	}
	return CitationTemplateView{
		Template:  tmpl,
		IsDefault: tmpl == defaultCitekeyTemplate,
	}, nil
}

func handleCitationTemplateSet(ctx context.Context, deps CiteDeps, caller op.Caller, in CitationTemplateSetIn) (CitationTemplateView, error) {
	tmpl := strings.TrimSpace(in.Template)
	if tmpl == "" {
		return CitationTemplateView{}, errs.New(errs.CodeInvalidArgument, "template cannot be empty")
	}
	if err := cite.ValidateKeyTemplate(tmpl); err != nil {
		return CitationTemplateView{}, errs.New(errs.CodeInvalidArgument, err.Error())
	}
	if in.DryRun {
		return CitationTemplateView{
			Template:  tmpl,
			IsDefault: tmpl == defaultCitekeyTemplate,
			DryRun:    true,
		}, nil
	}
	if deps.DB != nil && deps.DB.Writer() != nil {
		inputHash, err := hashOpInput(tmpl)
		if err != nil {
			return CitationTemplateView{}, err
		}
		return op.RunIdempotentProjected(
			ctx,
			deps.DB,
			receiptStoreFor(deps.DB, deps.Receipts),
			op.DefaultReceiptTTL,
			nil,
			newReceiptKey(caller, "citation-template.set", in.WriteMeta),
			inputHash,
			func(tx *sql.Tx) (string, error) {
				rawVal, err := json.Marshal(tmpl)
				if err != nil {
					return "", err
				}
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO settings (key, value) VALUES (?, ?)
					ON CONFLICT(key) DO UPDATE SET value = excluded.value
				`, citeKeyTemplateSettingKey, string(rawVal)); err != nil {
					return "", fmt.Errorf("persist citekey template: %w", err)
				}
				return tmpl, nil
			},
			func(_ context.Context, saved string, replayed bool) (CitationTemplateView, error) {
				if !replayed {
					emitDomainEvent(deps.Events, event.DomainConfig)
				}
				return CitationTemplateView{
					Template:  saved,
					IsDefault: saved == defaultCitekeyTemplate,
				}, nil
			},
		)
	}
	if deps.Settings == nil {
		return CitationTemplateView{}, errs.New(errs.CodeUnavailable, "settings backend is not configured")
	}
	if err := deps.Settings.SetCitekeyTemplate(ctx, tmpl); err != nil {
		return CitationTemplateView{}, errs.Wrap(errs.CodeInternal, "save citekey template", err)
	}
	emitDomainEvent(deps.Events, event.DomainConfig)
	return CitationTemplateView{
		Template:  tmpl,
		IsDefault: tmpl == defaultCitekeyTemplate,
	}, nil
}
