package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
)

const (
	defaultAlphaXivBaseURL = "https://api.alphaxiv.org/mcp/v1"
	// alphaXivTool is the only alphaXiv MCP tool this source may call. The
	// account's other tools (folders, bookmarks, AI reports) are never used.
	alphaXivTool = "discover_papers"
	// alphaXivTimeout covers an agent-style retrieval loop, which is slow.
	alphaXivTimeout = 90 * time.Second
	// alphaXivDifficulty is the fixed retrieval effort (1-10): low enough to
	// keep a search quick, high enough to avoid shallow keyword matching.
	alphaXivDifficulty = 3
	// alphaXivMaxKeywords is the number of keywords sent (alphaXiv asks for a few).
	alphaXivMaxKeywords = 4
)

// AlphaXivProvider searches alphaXiv through its remote MCP server with the
// user's own account (OAuth token or API key supplied by SourceConfig.MCPBearer).
// Every search uses the user's alphaXiv assistant quota. Results carry an arXiv
// ID, a title, a date and an abstract preview; "add to library" imports by arXiv ID.
type AlphaXivProvider struct {
	client  *sourceClient
	timeout time.Duration
}

// NewAlphaXivProvider constructs an AlphaXivProvider.
func NewAlphaXivProvider(cfg SourceConfig) *AlphaXivProvider {
	if cfg.MinInterval == 0 {
		cfg.MinInterval = 2 * time.Second
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = alphaXivTimeout
	}
	cfg.Timeout = timeout
	return &AlphaXivProvider{
		client:  newSourceClient(model.DiscoverSourceAlphaXiv, defaultAlphaXivBaseURL, cfg),
		timeout: timeout,
	}
}

// Name returns the canonical source identifier ("alphaxiv").
func (p *AlphaXivProvider) Name() string { return model.DiscoverSourceAlphaXiv }

// Enabled reports whether this provider is enabled.
func (p *AlphaXivProvider) Enabled() bool { return p != nil && p.client.Enabled() }

// Timeout is the per-search deadline for this provider.
func (p *AlphaXivProvider) Timeout() time.Duration { return p.timeout }

// Search runs one discover_papers call.
func (p *AlphaXivProvider) Search(ctx context.Context, q Query) ([]Result, error) {
	if !p.Enabled() {
		return nil, &ProviderError{
			Source: model.DiscoverSourceAlphaXiv,
			Status: model.ProviderStatusDisabled,
			Class:  model.ErrPermanent,
			Err:    ErrSourceDisabled,
		}
	}
	nq, err := normalizeQuery(q)
	if err != nil {
		return nil, &ProviderError{
			Source: model.DiscoverSourceAlphaXiv,
			Status: model.ProviderStatusError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}

	question := strings.TrimSpace(nq.Keywords)
	if nq.Author != "" {
		question = strings.TrimSpace(question + " by " + nq.Author)
	}
	args := map[string]any{
		"keywords":   alphaXivKeywords(question),
		"question":   question,
		"difficulty": alphaXivDifficulty,
		"prioritize": "default",
	}
	if nq.YearFrom != nil {
		args["published_after"] = fmt.Sprintf("%04d-01-01", *nq.YearFrom)
	}
	if nq.YearTo != nil {
		args["published_before"] = fmt.Sprintf("%04d-12-31", *nq.YearTo)
	}

	res, err := p.client.callMCP(ctx, alphaXivTool, classifyQueryRequestKind(nq), querySummary(nq), args)
	if err != nil {
		return nil, err
	}
	items, ok := parseAlphaXivResult(res)
	if !ok {
		return nil, mcpShapeError(model.DiscoverSourceAlphaXiv)
	}

	out := make([]Result, 0, len(items))
	for _, it := range items {
		r := it.toResult()
		if r.ArXivID == "" || r.Title == "" || !matchesYearFilter(r.Year, nq) {
			continue
		}
		if len(out) >= nq.Limit {
			break
		}
		out = append(out, r)
	}
	return out, nil
}

// alphaXivStopWords are dropped when deriving the keyword list from a query.
var alphaXivStopWords = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "in": true, "on": true, "for": true, "and": true,
	"or": true, "to": true, "with": true, "by": true, "from": true, "is": true, "are": true, "how": true,
	"what": true, "about": true, "using": true, "via": true,
}

// alphaXivKeywords derives up to alphaXivMaxKeywords search terms from the query
// text; the full text is sent separately as the question. At least one is returned.
func alphaXivKeywords(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range strings.FieldsFunc(text, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
	}) {
		w := strings.Trim(f, `"'()[]{}.:`)
		lw := strings.ToLower(w)
		if w == "" || alphaXivStopWords[lw] || seen[lw] {
			continue
		}
		seen[lw] = true
		out = append(out, w)
		if len(out) == alphaXivMaxKeywords {
			break
		}
	}
	if len(out) == 0 {
		out = []string{strings.TrimSpace(text)}
	}
	return out
}

// alphaXivItem is one parsed discover_papers hit.
type alphaXivItem struct {
	arxivID  string
	title    string
	date     string
	abstract string
	orgs     []string
}

func (it alphaXivItem) toResult() Result {
	r := Result{
		Title:      provider.CleanText(it.title),
		ArXivID:    it.arxivID,
		Abstract:   provider.CleanText(it.abstract),
		Type:       "preprint",
		IsPreprint: true,
		Sources:    []string{model.DiscoverSourceAlphaXiv},
	}
	if len(it.date) >= 4 {
		var y int
		if _, err := fmt.Sscanf(it.date[:4], "%d", &y); err == nil && y >= 1900 && y <= 2100 {
			r.Year = &y
		}
		if len(it.date) >= 7 {
			r.Date = it.date
		}
	}
	if len(it.orgs) > 0 {
		r.Extra = map[string]any{"alphaxiv_orgs": it.orgs}
	}
	if it.arxivID != "" {
		r.URL = "https://arxiv.org/abs/" + it.arxivID
		r.SourceURLs = map[string]string{model.DiscoverSourceAlphaXiv: "https://www.alphaxiv.org/abs/" + it.arxivID}
		setDiscoverOA(&r, "https://arxiv.org/pdf/"+it.arxivID, model.DiscoverSourceArXiv, model.OAEvidenceArXiv)
	}
	return r
}

// parseAlphaXivResult reads a discover_papers result: structured or JSON text
// content when the server provides it, otherwise the documented ranked text list.
func parseAlphaXivResult(res *mcp.CallToolResult) ([]alphaXivItem, bool) {
	if payload, ok := mcpResultJSON(res); ok {
		if items, ok := parseAlphaXivJSON(payload); ok {
			return items, true
		}
	}
	text := mcpResultText(res)
	if strings.TrimSpace(text) == "" {
		return nil, false
	}
	return parseAlphaXivText(text), true
}

// parseAlphaXivJSON accepts {"results"|"papers": [...]} or a bare array of objects.
func parseAlphaXivJSON(payload json.RawMessage) ([]alphaXivItem, bool) {
	var rows []map[string]any
	var wrapper struct {
		Results []map[string]any `json:"results"`
		Papers  []map[string]any `json:"papers"`
	}
	switch {
	case json.Unmarshal(payload, &wrapper) == nil && (wrapper.Results != nil || wrapper.Papers != nil):
		rows = append(wrapper.Results, wrapper.Papers...)
	case json.Unmarshal(payload, &rows) == nil:
	default:
		return nil, false
	}
	str := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	items := make([]alphaXivItem, 0, len(rows))
	for _, m := range rows {
		it := alphaXivItem{
			title:    str(m, "title"),
			date:     firstDate(str(m, "published", "published_date", "publication_date", "date", "first_publication_date")),
			abstract: str(m, "abstract", "summary", "abstract_preview"),
		}
		for _, cand := range []string{str(m, "arxiv_id", "arxivId"), str(m, "url", "link"), str(m, "id")} {
			if id := alphaXivArXivID(cand); id != "" {
				it.arxivID = id
				break
			}
		}
		if orgs, ok := m["organizations"].([]any); ok {
			for _, o := range orgs {
				if s, ok := o.(string); ok && s != "" {
					it.orgs = append(it.orgs, s)
				}
			}
		}
		items = append(items, it)
	}
	return items, true
}

var (
	alphaXivHandleRe = regexp.MustCompile(`\[ID=([^\]]*)\]`)
	alphaXivLinkRe   = regexp.MustCompile(`alphaxiv\.org/(?:abs|overview|html|pdf)/([A-Za-z0-9.\-/]+)`)
	arxivURLRe       = regexp.MustCompile(`arxiv\.org/(?:abs|pdf)/([A-Za-z0-9.\-/]+)`)
	arxivRefRe       = regexp.MustCompile(`(?i)arxiv:\s*(\d{4}\.\d{4,5}(?:v\d+)?)`)
	dateRe           = regexp.MustCompile(`\b(\d{4}-\d{2}(?:-\d{2})?)\b`)
	mdLinkRe         = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s]+)\)`)
	numberedItemRe   = regexp.MustCompile(`^\s*\d+[.)]\s+\S`)
	listMarkerRe     = regexp.MustCompile(`^\s*(?:#{1,6}\s+|\d+[.)]\s+|[-*]\s+)`)
	orgsLineRe       = regexp.MustCompile(`(?i)^\W*(?:organi[sz]ations?|orgs?|institutions?)\W*[:：]\s*(.*)$`)
	abstractLineRe   = regexp.MustCompile(`(?i)^\W*(?:abstract|summary)\W*(?:preview)?\W*[:：]\s*(.*)$`)
	metaLineRe       = regexp.MustCompile(`(?i)^\W*(?:published|date|first published|votes?|views?|link|url|organi[sz]ations?|orgs?)\b`)
)

// alphaXivArXivID extracts an arXiv ID from an alphaXiv or arXiv URL, a bare
// ID, or an "arXiv:" reference; "" when there is none.
func alphaXivArXivID(s string) string {
	s = strings.TrimSpace(s)
	for _, re := range []*regexp.Regexp{alphaXivLinkRe, arxivURLRe} {
		if m := re.FindStringSubmatch(s); m != nil {
			s = strings.TrimRight(m[1], "./")
			break
		}
	}
	if id, _, ok := ident.NormalizeArXiv(s); ok {
		return id
	}
	return ""
}

func firstDate(s string) string {
	if m := dateRe.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// parseAlphaXivText parses the ranked text list: one block per paper holding an
// [ID=...] handle, title, alphaXiv link, first publication date, organizations,
// vote and view counts and an abstract preview. The exact layout is not
// documented, so blocks are found without relying on the order of lines inside
// a block: numbered list items when the list is numbered, otherwise paragraphs
// (blank-line separated) where a paragraph without an [ID=...] handle continues
// the previous block once handles are used. Text before the first block (a
// header or an echo of the query) never becomes a result.
func parseAlphaXivText(text string) []alphaXivItem {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var blocks [][]string
	numbered := anyLine(lines, func(l string) bool { return numberedItemRe.MatchString(l) })
	if numbered {
		for _, l := range lines {
			if numberedItemRe.MatchString(l) {
				blocks = append(blocks, nil)
			}
			if len(blocks) > 0 {
				blocks[len(blocks)-1] = append(blocks[len(blocks)-1], l)
			}
		}
	} else {
		paras := splitParagraphs(lines)
		hasHandles := false
		for _, para := range paras {
			if alphaXivHandleRe.MatchString(strings.Join(para, "\n")) {
				hasHandles = true
			}
		}
		for _, para := range paras {
			startsBlock := !hasHandles || alphaXivHandleRe.MatchString(strings.Join(para, "\n"))
			switch {
			case startsBlock:
				blocks = append(blocks, para)
			case len(blocks) > 0:
				blocks[len(blocks)-1] = append(blocks[len(blocks)-1], para...)
			}
		}
	}
	var items []alphaXivItem
	for _, b := range blocks {
		if it, ok := parseAlphaXivBlock(b); ok {
			items = append(items, it)
		}
	}
	return items
}

func splitParagraphs(lines []string) [][]string {
	var out [][]string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			out = append(out, cur)
			cur = nil
		}
	}
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			flush()
			continue
		}
		cur = append(cur, l)
	}
	flush()
	return out
}

func anyLine(lines []string, f func(string) bool) bool {
	for _, l := range lines {
		if f(l) {
			return true
		}
	}
	return false
}

func parseAlphaXivBlock(lines []string) (alphaXivItem, bool) {
	block := strings.Join(lines, "\n")
	var it alphaXivItem
	if m := alphaXivLinkRe.FindStringSubmatch(block); m != nil {
		it.arxivID = alphaXivArXivID(m[0])
	}
	if it.arxivID == "" {
		if m := alphaXivHandleRe.FindStringSubmatch(block); m != nil {
			it.arxivID = alphaXivArXivID(m[1])
		}
	}
	if it.arxivID == "" {
		if m := arxivRefRe.FindStringSubmatch(block); m != nil {
			it.arxivID = alphaXivArXivID(m[1])
		}
	}
	if it.arxivID == "" {
		return it, false
	}

	var rest []string
	for _, raw := range lines {
		l := strings.TrimSpace(raw)
		if l == "" {
			continue
		}
		if m := orgsLineRe.FindStringSubmatch(l); m != nil {
			for _, o := range strings.FieldsFunc(m[1], func(r rune) bool { return r == ',' || r == ';' || r == '|' }) {
				if o = strings.TrimSpace(o); o != "" {
					it.orgs = append(it.orgs, o)
				}
			}
			continue
		}
		if m := abstractLineRe.FindStringSubmatch(l); m != nil {
			it.abstract = strings.TrimSpace(m[1])
			continue
		}
		if it.date == "" && metaLineRe.MatchString(l) {
			it.date = firstDate(l)
		}
		if it.title == "" && !metaLineRe.MatchString(l) {
			if t := alphaXivTitleFromLine(l); t != "" {
				it.title = t
				continue
			}
		}
		rest = append(rest, l)
	}
	if it.date == "" {
		it.date = firstDate(block)
	}
	if it.abstract == "" {
		for _, l := range rest {
			if len(l) > 60 && !metaLineRe.MatchString(l) && !strings.Contains(l, "alphaxiv.org/") && len(l) > len(it.abstract) {
				it.abstract = l
			}
		}
	}
	return it, it.title != ""
}

// alphaXivTitleFromLine removes list markers, the [ID=...] handle, bold marks and
// link syntax; a line that is only a URL yields "".
func alphaXivTitleFromLine(l string) string {
	l = alphaXivHandleRe.ReplaceAllString(l, "")
	l = listMarkerRe.ReplaceAllString(l, "")
	l = mdLinkRe.ReplaceAllString(l, "$1")
	l = strings.NewReplacer("**", "", "__", "").Replace(l)
	l = strings.TrimSpace(l)
	l = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(l, "Title:"), "title:"))
	l = strings.Trim(l, " -–—:|")
	if strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") {
		return ""
	}
	return l
}
