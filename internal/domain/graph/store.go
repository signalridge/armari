package graph

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
)

const sqlInBatchSize = 400

// Service provides local citation graph queries and cached 1-hop external expansion.
type Service struct {
	db         DB
	cacheTTL   time.Duration
	now        func() time.Time
	authorizer OutboundAuthorizer
	limiter    ProviderLimiter
	providers  map[string]Provider
}

// NewService constructs a graph Service backed by db.
func NewService(db DB, opts ServiceOptions) *Service {
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	provs := make(map[string]Provider, len(opts.Providers))
	for k, p := range opts.Providers {
		if p != nil {
			provs[strings.ToLower(strings.TrimSpace(k))] = p
		}
	}
	return &Service{
		db:         db,
		cacheTTL:   ttl,
		now:        nowFn,
		authorizer: opts.Authorizer,
		limiter:    opts.Limiter,
		providers:  provs,
	}
}

// PaperNodeID returns the canonical graph node ID for a library paper ID.
func PaperNodeID(paperID string) string {
	return "paper:" + strings.TrimSpace(paperID)
}

// CanonicalExternalNodeID derives a deterministic node key for an external work
// using normalized DOI > arXiv > OpenAlex > Semantic Scholar > fallback ref ID.
func CanonicalExternalNodeID(doi, arxivID, openAlexID, s2ID, fallbackID string) string {
	if norm, ok := ident.NormalizeDOI(doi); ok {
		return "doi:" + norm
	}
	if aid, _, ok := ident.NormalizeArXiv(arxivID); ok {
		return "arxiv:" + aid
	}
	if oa := normalizeOpenAlexID(openAlexID); oa != "" {
		return "openalex:" + oa
	}
	if s2 := strings.TrimSpace(s2ID); s2 != "" {
		return "s2:" + s2
	}
	if fb := strings.TrimSpace(fallbackID); fb != "" {
		return fb
	}
	return ""
}

func normalizeOpenAlexID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "https://openalex.org/")
	s = strings.TrimPrefix(s, "http://openalex.org/")
	s = strings.TrimPrefix(s, "openalex:")
	return strings.TrimSpace(s)
}

func deriveArXivFromDOI(normDOI string) string {
	if !ident.IsArXivDOI(normDOI) {
		return ""
	}
	if aid, _, ok := ident.NormalizeArXiv(strings.TrimPrefix(normDOI, "10.48550/arxiv.")); ok {
		return aid
	}
	return ""
}

type edgeKey struct {
	citing string
	cited  string
}

type loadedEdge struct {
	Edge
	RawRef string
}

type privateIdentSet struct {
	dois   map[string]bool
	arxivs map[string]bool
	// openalex and s2 hold the upstream work IDs scraping stored in
	// papers.extra, so a cached node known only by openalex:/s2: is still hidden.
	openalex map[string]bool
	s2       map[string]bool
}

// matchesNode is matches plus the OpenAlex and Semantic Scholar IDs of a cached node.
func (p privateIdentSet) matchesNode(doi, arxiv, openAlexID, s2ID string) bool {
	if p.matches(doi, arxiv) {
		return true
	}
	if oa := normalizeOpenAlexID(openAlexID); oa != "" && p.openalex[strings.ToLower(oa)] {
		return true
	}
	if s2 := strings.ToLower(strings.TrimSpace(s2ID)); s2 != "" && p.s2[s2] {
		return true
	}
	return false
}

func (p privateIdentSet) matches(doi, arxiv string) bool {
	if doi != "" && p.dois[doi] {
		return true
	}
	if arxiv != "" && p.arxivs[arxiv] {
		return true
	}
	if doi != "" && ident.IsArXivDOI(doi) {
		if aid := deriveArXivFromDOI(doi); aid != "" && p.arxivs[aid] {
			return true
		}
	}
	return false
}

func loadPrivateIdentsTx(ctx context.Context, tx *sql.Tx) (privateIdentSet, error) {
	out := privateIdentSet{
		dois:     make(map[string]bool),
		arxivs:   make(map[string]bool),
		openalex: make(map[string]bool),
		s2:       make(map[string]bool),
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(doi, ''), COALESCE(arxiv_id, ''),
		       COALESCE(json_extract(extra, '$.openalex_id'), ''), COALESCE(json_extract(extra, '$.s2_id'), '')
		FROM papers
		WHERE deleted_at IS NULL AND private = 1`)
	if err != nil {
		return out, fmt.Errorf("graph: query private paper identifiers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rawDOI, rawArXiv, rawOA, rawS2 string
		if err := rows.Scan(&rawDOI, &rawArXiv, &rawOA, &rawS2); err != nil {
			return out, fmt.Errorf("graph: scan private paper identifiers: %w", err)
		}
		if oa := normalizeOpenAlexID(rawOA); oa != "" {
			out.openalex[strings.ToLower(oa)] = true
		}
		if s2 := strings.ToLower(strings.TrimSpace(rawS2)); s2 != "" {
			out.s2[s2] = true
		}
		if d, ok := ident.NormalizeDOI(rawDOI); ok {
			out.dois[d] = true
			if aid := deriveArXivFromDOI(d); aid != "" {
				out.arxivs[aid] = true
			}
		}
		if a, _, ok := ident.NormalizeArXiv(rawArXiv); ok {
			out.arxivs[a] = true
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("graph: iterate private paper identifiers: %w", err)
	}
	return out, nil
}

// hydrateLibraryNodesTx loads papers and authors ONLY for the specified paperIDs.
func hydrateLibraryNodesTx(ctx context.Context, tx *sql.Tx, paperIDs []string, allowPrivate bool) (map[string]*Node, error) {
	out := make(map[string]*Node, len(paperIDs))
	if len(paperIDs) == 0 {
		return out, nil
	}
	privClause := ""
	if !allowPrivate {
		privClause = " AND private = 0"
	}
	for start := 0; start < len(paperIDs); start += sqlInBatchSize {
		batch := paperIDs[start:min(start+sqlInBatchSize, len(paperIDs))]
		ph, args := sqlPlaceholders(batch)
		rows, err := tx.QueryContext(ctx, `
			SELECT id, title, year, venue, COALESCE(doi, ''), COALESCE(arxiv_id, ''),
			       COALESCE(citation_key, ''), COALESCE(url, '')
			FROM papers
			WHERE id IN (`+ph+`) AND deleted_at IS NULL`+privClause, args...)
		if err != nil {
			return nil, fmt.Errorf("graph: hydrate papers: %w", err)
		}
		for rows.Next() {
			var (
				id, title, venue, rawDOI, rawArXiv, citeKey, rawURL string
				yearNull                                            sql.NullInt64
			)
			if err := rows.Scan(&id, &title, &yearNull, &venue, &rawDOI, &rawArXiv, &citeKey, &rawURL); err != nil {
				rows.Close()
				return nil, fmt.Errorf("graph: scan hydrated paper: %w", err)
			}
			normDOI, _ := ident.NormalizeDOI(rawDOI)
			normArXiv, _, _ := ident.NormalizeArXiv(rawArXiv)
			if normArXiv == "" && normDOI != "" {
				normArXiv = deriveArXivFromDOI(normDOI)
			}
			var yearPtr *int
			if yearNull.Valid && yearNull.Int64 > 0 {
				y := int(yearNull.Int64)
				yearPtr = &y
			}
			out[id] = &Node{
				ID:          PaperNodeID(id),
				PaperID:     id,
				InLibrary:   true,
				CitationKey: citeKey,
				Title:       title,
				Year:        yearPtr,
				Venue:       venue,
				DOI:         normDOI,
				ArXivID:     normArXiv,
				URL:         rawURL,
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("graph: iterate hydrated papers: %w", err)
		}
		rows.Close()

		cRows, err := tx.QueryContext(ctx, `
			SELECT pc.paper_id, COALESCE(c.literal, ''), c.given, c.family
			FROM paper_creators pc
			JOIN creators c ON c.id = pc.creator_id
			WHERE pc.paper_id IN (`+ph+`) AND pc.role = 'author'
			ORDER BY pc.paper_id ASC, pc.position ASC
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("graph: hydrate paper creators: %w", err)
		}
		for cRows.Next() {
			var pid, literal, given, family string
			if err := cRows.Scan(&pid, &literal, &given, &family); err != nil {
				cRows.Close()
				return nil, fmt.Errorf("graph: scan hydrated creator: %w", err)
			}
			if n, ok := out[pid]; ok {
				if name := formatCreatorName(literal, given, family); name != "" {
					n.Authors = append(n.Authors, name)
				}
			}
		}
		if err := cRows.Err(); err != nil {
			cRows.Close()
			return nil, fmt.Errorf("graph: iterate hydrated creators: %w", err)
		}
		cRows.Close()
	}
	return out, nil
}

type rawGraphNode struct {
	ID            string
	Title         string
	Authors       []string
	Year          *int
	Venue         string
	DOI           string
	ArXivID       string
	OpenAlexID    string
	S2ID          string
	URL           string
	CitationCount *int
}

func hydrateGraphNodesTx(ctx context.Context, tx *sql.Tx, nodeIDs []string) (map[string]rawGraphNode, error) {
	out := make(map[string]rawGraphNode, len(nodeIDs))
	if len(nodeIDs) == 0 {
		return out, nil
	}
	for start := 0; start < len(nodeIDs); start += sqlInBatchSize {
		batch := nodeIDs[start:min(start+sqlInBatchSize, len(nodeIDs))]
		ph, args := sqlPlaceholders(batch)
		rows, err := tx.QueryContext(ctx, `
			SELECT id, title, authors, year, venue, COALESCE(doi, ''), COALESCE(arxiv_id, ''),
			       COALESCE(openalex_id, ''), COALESCE(s2_id, ''), url, citation_count
			FROM graph_nodes
			WHERE id IN (`+ph+`)
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("graph: hydrate cached nodes: %w", err)
		}
		for rows.Next() {
			var (
				n                      rawGraphNode
				authorsJSON            string
				yearNull, citCountNull sql.NullInt64
			)
			if err := rows.Scan(&n.ID, &n.Title, &authorsJSON, &yearNull, &n.Venue, &n.DOI, &n.ArXivID, &n.OpenAlexID, &n.S2ID, &n.URL, &citCountNull); err != nil {
				rows.Close()
				return nil, fmt.Errorf("graph: scan hydrated cached node: %w", err)
			}
			if err := json.Unmarshal([]byte(authorsJSON), &n.Authors); err != nil {
				rows.Close()
				return nil, fmt.Errorf("graph: decode cached node %s authors: %w", n.ID, err)
			}
			if yearNull.Valid && yearNull.Int64 > 0 {
				y := int(yearNull.Int64)
				n.Year = &y
			}
			if citCountNull.Valid {
				c := int(citCountNull.Int64)
				n.CitationCount = &c
			}
			out[n.ID] = n
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("graph: iterate hydrated cached nodes: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

// findGraphNodeIDsForPaperTx returns all cached graph_nodes.id rows whose
// normalized DOI or arXiv ID matches the given paper, using indexed lookups.
func findGraphNodeIDsForPaperTx(ctx context.Context, tx *sql.Tx, doi, arxiv string) ([]string, error) {
	var ids []string
	seen := make(map[string]bool)
	if doi != "" {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM graph_nodes WHERE doi = ?`, doi)
		if err != nil {
			return nil, fmt.Errorf("graph: lookup cached nodes by doi: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	if arxiv != "" {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM graph_nodes WHERE arxiv_id = ?`, arxiv)
		if err != nil {
			return nil, fmt.Errorf("graph: lookup cached nodes by arxiv: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return ids, nil
}

// resolveExternalToVisiblePaperTx uses indexed lookups on papers(doi) and
// papers(arxiv_id) to unambiguously match a cached external work to a visible
// library paper (leaving ambiguous >1 matches unlinked per B-10).
func resolveExternalToVisiblePaperTx(ctx context.Context, tx *sql.Tx, doi, arxiv string, allowPrivate bool) (string, bool, error) {
	privClause := ""
	if !allowPrivate {
		privClause = " AND private = 0"
	}
	if doi != "" {
		rows, err := tx.QueryContext(ctx, `
			SELECT id FROM papers WHERE doi = ? AND deleted_at IS NULL`+privClause+` LIMIT 2
		`, doi)
		if err != nil {
			return "", false, fmt.Errorf("graph: resolve doi %s: %w", doi, err)
		}
		var matches []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return "", false, err
			}
			matches = append(matches, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", false, err
		}
		rows.Close()
		if len(matches) == 1 {
			return matches[0], true, nil
		}
		if len(matches) > 1 {
			return "", false, nil
		}
	}
	if arxiv == "" && doi != "" {
		arxiv = deriveArXivFromDOI(doi)
	}
	if arxiv != "" {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, COALESCE(doi, '') FROM papers WHERE arxiv_id = ? AND deleted_at IS NULL`+privClause+` LIMIT 2
		`, arxiv)
		if err != nil {
			return "", false, fmt.Errorf("graph: resolve arxiv %s: %w", arxiv, err)
		}
		type cand struct {
			id  string
			doi string
		}
		var matches []cand
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.id, &c.doi); err != nil {
				rows.Close()
				return "", false, err
			}
			matches = append(matches, c)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", false, err
		}
		rows.Close()
		if len(matches) == 1 {
			candDOI, _ := ident.NormalizeDOI(matches[0].doi)
			if doi != "" && !ident.IsArXivDOI(doi) && candDOI != "" && !ident.IsArXivDOI(candDOI) && doi != candDOI {
				return "", false, nil
			}
			return matches[0].id, true, nil
		}
	}
	return "", false, nil
}

func enrichLibraryNodeFromCache(libNode *Node, gn rawGraphNode) {
	if libNode.OpenAlexID == "" && gn.OpenAlexID != "" {
		libNode.OpenAlexID = gn.OpenAlexID
	}
	if libNode.S2ID == "" && gn.S2ID != "" {
		libNode.S2ID = gn.S2ID
	}
	if libNode.CitationCount == nil && gn.CitationCount != nil {
		c := *gn.CitationCount
		libNode.CitationCount = &c
	}
	if libNode.URL == "" && gn.URL != "" {
		libNode.URL = gn.URL
	}
}

func rawGraphNodeToNode(gn rawGraphNode) *Node {
	return &Node{
		ID:            gn.ID,
		InLibrary:     false,
		Title:         gn.Title,
		Authors:       gn.Authors,
		Year:          gn.Year,
		Venue:         gn.Venue,
		DOI:           gn.DOI,
		ArXivID:       gn.ArXivID,
		OpenAlexID:    gn.OpenAlexID,
		S2ID:          gn.S2ID,
		URL:           gn.URL,
		CitationCount: gn.CitationCount,
	}
}

func mergeEdge(dst map[edgeKey]*loadedEdge, citingID, citedID, source string, contexts, intents []string, influential bool, refID, rawRef string) {
	if citingID == "" || citedID == "" || citingID == citedID {
		return
	}
	k := edgeKey{citing: citingID, cited: citedID}
	existing, ok := dst[k]
	if !ok {
		e := &loadedEdge{
			Edge: Edge{
				CitingID:      citingID,
				CitedID:       citedID,
				Sources:       []string{source},
				IsInfluential: influential,
				RefID:         refID,
			},
			RawRef: rawRef,
		}
		for _, c := range contexts {
			addUniqueStr(&e.Contexts, strings.TrimSpace(c))
		}
		for _, in := range intents {
			addUniqueStr(&e.Intents, strings.TrimSpace(in))
		}
		dst[k] = e
		return
	}
	addUniqueStr(&existing.Sources, source)
	sort.Strings(existing.Sources)
	for _, c := range contexts {
		addUniqueStr(&existing.Contexts, strings.TrimSpace(c))
	}
	for _, in := range intents {
		addUniqueStr(&existing.Intents, strings.TrimSpace(in))
	}
	if influential {
		existing.IsInfluential = true
	}
	if existing.RefID == "" && refID != "" {
		existing.RefID = refID
	}
	if existing.RawRef == "" && rawRef != "" {
		existing.RawRef = rawRef
	}
}

func sqlPlaceholders(vals []string) (string, []any) {
	if len(vals) == 0 {
		return "", nil
	}
	var b strings.Builder
	args := make([]any, len(vals))
	for i, v := range vals {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		args[i] = v
	}
	return b.String(), args
}

func formatCreatorName(literal, given, family string) string {
	return model.FormatCreatorName(family, given, literal)
}

func mergeNodeMetadata(dst *Node, title string, authors []string, year *int, venue, doi, arxiv, oaID, s2ID, rawURL string, citCount *int) {
	if dst.Title == "" && title != "" {
		dst.Title = title
	}
	if len(dst.Authors) == 0 && len(authors) > 0 {
		dst.Authors = authors
	}
	if dst.Year == nil && year != nil {
		dst.Year = year
	}
	if dst.Venue == "" && venue != "" {
		dst.Venue = venue
	}
	if dst.DOI == "" && doi != "" {
		dst.DOI = doi
	}
	if dst.ArXivID == "" && arxiv != "" {
		dst.ArXivID = arxiv
	}
	if dst.OpenAlexID == "" && oaID != "" {
		dst.OpenAlexID = oaID
	}
	if dst.S2ID == "" && s2ID != "" {
		dst.S2ID = s2ID
	}
	if dst.URL == "" && rawURL != "" {
		dst.URL = rawURL
	}
	if dst.CitationCount == nil && citCount != nil {
		dst.CitationCount = citCount
	}
}

func addUniqueStr(dst *[]string, val string) {
	if val == "" {
		return
	}
	if slices.Contains(*dst, val) {
		return
	}
	*dst = append(*dst, val)
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func nullIfEmpty(s string) sql.NullString {
	if strings.TrimSpace(s) == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: strings.TrimSpace(s), Valid: true}
}
