package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
)

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func loadFullPaper(ctx context.Context, q rowQueryer, whereClause string, args ...any) (model.Paper, error) {
	row := q.QueryRowContext(ctx, `
		SELECT
			p.id, p.seq, p.status, p.type, p.title, p.abstract, p.year, p.date,
			p.venue, p.venue_short, p.volume, p.issue, p.pages, p.publisher,
			p.doi, p.arxiv_id, p.pmid, p.url, p.language, p.citation_key,
			p.rating, p.flagged, p.private, p.read_status,
			p.extra, p.field_sources, p.added_at, p.updated_at, p.deleted_at
		FROM papers p
		`+whereClause, args...)

	p, err := scanFullPaperRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Paper{}, ErrNotFound
	}
	if err != nil {
		return model.Paper{}, fmt.Errorf("library: load paper: %w", err)
	}

	creatorsMap, err := loadCreatorsForPapers(ctx, q, []string{p.ID})
	if err != nil {
		return model.Paper{}, err
	}
	p.Creators = nonNilCreators(creatorsMap[p.ID])

	tagsMap, err := loadTagsForPapers(ctx, q, []string{p.ID})
	if err != nil {
		return model.Paper{}, err
	}
	p.Tags = nonNilTags(tagsMap[p.ID])

	colsMap, err := loadCollectionsForPapers(ctx, q, []string{p.ID})
	if err != nil {
		return model.Paper{}, err
	}
	p.Collections = colsMap[p.ID]

	attsMap, err := loadAttachmentsForPapers(ctx, q, []string{p.ID})
	if err != nil {
		return model.Paper{}, err
	}
	p.Attachments = attsMap[p.ID]

	return p, nil
}

func scanFullPaperRow(row *sql.Row) (model.Paper, error) {
	var p model.Paper
	var year sql.NullInt64
	var date, volume, issue, pages, publisher sql.NullString
	var doi, arxivID, pmid, urlStr, language, citationKey sql.NullString
	var flagged, private int
	var extraRaw, fsRaw string
	var deletedAt sql.NullInt64

	err := row.Scan(
		&p.ID, &p.Seq, &p.Status, &p.Type, &p.Title, &p.Abstract, &year, &date,
		&p.Venue, &p.VenueShort, &volume, &issue, &pages, &publisher,
		&doi, &arxivID, &pmid, &urlStr, &language, &citationKey,
		&p.Rating, &flagged, &private, &p.ReadStatus,
		&extraRaw, &fsRaw, &p.AddedAt, &p.UpdatedAt, &deletedAt,
	)
	if err != nil {
		return model.Paper{}, err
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
	p.Language = language.String
	p.CitationKey = citationKey.String
	p.Flagged = flagged != 0
	p.Private = private != 0
	if deletedAt.Valid {
		d := deletedAt.Int64
		p.DeletedAt = &d
	}
	if extraRaw != "" && extraRaw != "{}" {
		if err := json.Unmarshal([]byte(extraRaw), &p.Extra); err != nil {
			return model.Paper{}, fmt.Errorf("decode extra json: %w", err)
		}
	}
	if fsRaw != "" && fsRaw != "{}" {
		if err := json.Unmarshal([]byte(fsRaw), &p.FieldSources); err != nil {
			return model.Paper{}, fmt.Errorf("decode field_sources json: %w", err)
		}
	}
	return p, nil
}

func updatePaperRowTx(ctx context.Context, tx *sql.Tx, p *model.Paper) error {
	extraJSON, err := marshalJSONMap(p.Extra)
	if err != nil {
		return fmt.Errorf("library: encode extra: %w", err)
	}
	fsJSON, err := marshalStringMap(p.FieldSources)
	if err != nil {
		return fmt.Errorf("library: encode field_sources: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE papers SET
			status = ?, type = ?, title = ?, abstract = ?, year = ?, date = ?,
			venue = ?, venue_short = ?, volume = ?, issue = ?, pages = ?, publisher = ?,
			doi = ?, arxiv_id = ?, pmid = ?, url = ?, language = ?, citation_key = ?,
			rating = ?, flagged = ?, private = ?, read_status = ?,
			extra = ?, field_sources = ?, updated_at = ?, deleted_at = ?
		WHERE id = ?`,
		p.Status, p.Type, p.Title, p.Abstract, nullIntPtr(p.Year), nullString(p.Date),
		p.Venue, p.VenueShort, nullString(p.Volume), nullString(p.Issue),
		nullString(p.Pages), nullString(p.Publisher),
		nullString(p.DOI), nullString(p.ArXivID), nullString(p.PMID),
		nullString(p.URL), nullString(p.Language), nullString(p.CitationKey),
		p.Rating, boolToInt(p.Flagged), boolToInt(p.Private), p.ReadStatus,
		extraJSON, fsJSON, p.UpdatedAt, nullInt64Ptr(p.DeletedAt),
		p.ID,
	); err != nil {
		return fmt.Errorf("library: update paper %s: %w", p.ID, err)
	}
	return nil
}

type creatorLookupKey struct {
	family  string
	given   string
	literal string
	orcid   string
}

type bulkImportBatchKey struct{}

// BulkImportCache accelerates repeated CreatePaperWithOriginTx inserts during
// bulk migrations by indexing existing creators, tags, and active citation keys
// in memory. Per-transaction writes go through BulkImportBatch so rolled-back
// transactions never pollute the cache.
type BulkImportCache struct {
	creators   map[creatorLookupKey]string
	tagsByName map[string]model.Tag
	citeKeys   map[string]struct{}
}

// BulkImportBatch buffers newly inserted creators, tags, and citation keys for
// a single write transaction and merges them into its parent cache on Commit.
type BulkImportBatch struct {
	parent     *BulkImportCache
	creators   map[creatorLookupKey]string
	tagsByName map[string]model.Tag
	citeKeys   map[string]struct{}
}

// LoadBulkImportCache snapshots existing creators, tags, and active citation
// keys from q into a BulkImportCache.
func LoadBulkImportCache(ctx context.Context, q rowQueryer) (*BulkImportCache, error) {
	c := &BulkImportCache{
		creators:   make(map[creatorLookupKey]string),
		tagsByName: make(map[string]model.Tag),
		citeKeys:   make(map[string]struct{}),
	}
	cRows, err := q.QueryContext(ctx, `SELECT id, family, given, COALESCE(literal, ''), COALESCE(orcid, '') FROM creators`)
	if err != nil {
		return nil, fmt.Errorf("library: preload creators cache: %w", err)
	}
	for cRows.Next() {
		var id string
		var k creatorLookupKey
		if err := cRows.Scan(&id, &k.family, &k.given, &k.literal, &k.orcid); err != nil {
			_ = cRows.Close()
			return nil, fmt.Errorf("library: scan creators cache: %w", err)
		}
		if _, exists := c.creators[k]; !exists {
			c.creators[k] = id
		}
	}
	if err := cRows.Err(); err != nil {
		_ = cRows.Close()
		return nil, fmt.Errorf("library: iterate creators cache: %w", err)
	}
	_ = cRows.Close()

	tRows, err := q.QueryContext(ctx, `SELECT id, name, COALESCE(color, '') FROM tags`)
	if err != nil {
		return nil, fmt.Errorf("library: preload tags cache: %w", err)
	}
	for tRows.Next() {
		var t model.Tag
		if err := tRows.Scan(&t.ID, &t.Name, &t.Color); err != nil {
			_ = tRows.Close()
			return nil, fmt.Errorf("library: scan tags cache: %w", err)
		}
		cacheTag(c.tagsByName, t)
	}
	if err := tRows.Err(); err != nil {
		_ = tRows.Close()
		return nil, fmt.Errorf("library: iterate tags cache: %w", err)
	}
	_ = tRows.Close()

	kRows, err := q.QueryContext(ctx, `SELECT citation_key FROM papers WHERE citation_key IS NOT NULL AND citation_key <> '' AND deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("library: preload citation keys cache: %w", err)
	}
	for kRows.Next() {
		var key string
		if err := kRows.Scan(&key); err != nil {
			_ = kRows.Close()
			return nil, fmt.Errorf("library: scan citation keys cache: %w", err)
		}
		c.citeKeys[key] = struct{}{}
	}
	if err := kRows.Err(); err != nil {
		_ = kRows.Close()
		return nil, fmt.Errorf("library: iterate citation keys cache: %w", err)
	}
	_ = kRows.Close()
	return c, nil
}

// BeginBatch creates a transaction-scoped staging layer backed by c.
func (c *BulkImportCache) BeginBatch() *BulkImportBatch {
	if c == nil {
		return nil
	}
	return &BulkImportBatch{
		parent:     c,
		creators:   make(map[creatorLookupKey]string),
		tagsByName: make(map[string]model.Tag),
		citeKeys:   make(map[string]struct{}),
	}
}

// Commit merges all staged keys from b into its parent BulkImportCache.
func (b *BulkImportBatch) Commit() {
	if b == nil || b.parent == nil {
		return
	}
	for k, v := range b.creators {
		b.parent.creators[k] = v
	}
	for k, v := range b.tagsByName {
		b.parent.tagsByName[k] = v
	}
	for k := range b.citeKeys {
		b.parent.citeKeys[k] = struct{}{}
	}
}

// HasCitationKey reports whether key exists in the cache or current batch.
func (b *BulkImportBatch) HasCitationKey(key string) bool {
	if b == nil {
		return false
	}
	if _, ok := b.citeKeys[key]; ok {
		return true
	}
	if b.parent != nil {
		_, ok := b.parent.citeKeys[key]
		return ok
	}
	return false
}

// WithBulkImportBatch attaches b to ctx so CreatePaperWithOriginTx uses it.
func WithBulkImportBatch(ctx context.Context, b *BulkImportBatch) context.Context {
	if b == nil {
		return ctx
	}
	return context.WithValue(ctx, bulkImportBatchKey{}, b)
}

func bulkImportBatchFromContext(ctx context.Context) *BulkImportBatch {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(bulkImportBatchKey{}).(*BulkImportBatch)
	return b
}

func replacePaperCreatorsTx(ctx context.Context, tx *sql.Tx, paperID string, creators []model.Creator) ([]model.Creator, error) {
	delRes, err := tx.ExecContext(ctx, `DELETE FROM paper_creators WHERE paper_id = ?`, paperID)
	if err != nil {
		return nil, fmt.Errorf("library: clear paper_creators: %w", err)
	}
	deletedPrior, _ := delRes.RowsAffected()

	positions := map[string]int{}
	out := make([]model.Creator, 0, len(creators))
	for _, c := range creators {
		role := c.Role
		if role == "" {
			role = "author"
		}
		if !validCreatorRoles[role] {
			return nil, fmt.Errorf("%w: invalid creator role %q", ErrInvalidInput, role)
		}

		creatorID, err := findOrCreateCreatorTx(ctx, tx, c)
		if err != nil {
			return nil, err
		}

		pos := positions[role]
		positions[role] = pos + 1

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, ?, ?)`,
			paperID, creatorID, role, pos,
		); err != nil {
			return nil, fmt.Errorf("library: insert paper_creator: %w", err)
		}

		c.ID = creatorID
		c.Role = role
		out = append(out, c)
	}

	// Only scan for newly orphaned creators when prior creator links were removed.
	if deletedPrior > 0 {
		if err := cleanupOrphanCreatorsTx(ctx, tx); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func findOrCreateCreatorTx(ctx context.Context, tx *sql.Tx, c model.Creator) (string, error) {
	key := creatorLookupKey{
		family:  c.Family,
		given:   c.Given,
		literal: c.Literal,
		orcid:   c.ORCID,
	}
	batch := bulkImportBatchFromContext(ctx)
	if batch != nil {
		if id, ok := batch.creators[key]; ok {
			return id, nil
		}
		if batch.parent != nil {
			if id, ok := batch.parent.creators[key]; ok {
				return id, nil
			}
		}
	} else {
		var existingID string
		err := tx.QueryRowContext(ctx, `
		SELECT id FROM creators
		WHERE family = ? AND given = ?
		  AND COALESCE(literal, '') = ?
		  AND COALESCE(orcid, '') = ?
		LIMIT 1`,
			c.Family, c.Given, c.Literal, c.ORCID,
		).Scan(&existingID)
		if err == nil {
			return existingID, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("library: lookup creator: %w", err)
		}
	}

	id := c.ID
	if id == "" {
		var err error
		id, err = newID()
		if err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO creators (id, family, given, literal, orcid) VALUES (?, ?, ?, ?, ?)`,
		id, c.Family, c.Given, nullString(c.Literal), nullString(c.ORCID),
	); err != nil {
		return "", fmt.Errorf("library: insert creator: %w", err)
	}
	if batch != nil {
		batch.creators[key] = id
	}
	return id, nil
}

func cleanupOrphanCreatorsTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM creators WHERE NOT EXISTS (SELECT 1 FROM paper_creators pc WHERE pc.creator_id = creators.id)`,
	); err != nil {
		return fmt.Errorf("library: cleanup orphan creators: %w", err)
	}
	return nil
}

func attachPaperTagsTx(ctx context.Context, tx *sql.Tx, paperID string, tags []model.Tag) ([]model.Tag, error) {
	return attachPaperTagsWithOriginTx(ctx, tx, paperID, tags, userSource)
}

func attachPaperTagsWithOriginTx(ctx context.Context, tx *sql.Tx, paperID string, tags []model.Tag, origin string) ([]model.Tag, error) {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		origin = userSource
	}
	out := make([]model.Tag, 0, len(tags))
	for _, t := range tags {
		name := strings.TrimSpace(t.Name)
		if name == "" && t.ID == "" {
			continue
		}
		src := t.Source
		if src == "" {
			src = userSource
		}
		if src != userSource && src != "auto" {
			return nil, fmt.Errorf("%w: invalid tag source %q", ErrInvalidInput, src)
		}

		tag, err := findOrCreateTagTx(ctx, tx, t.ID, name, t.Color)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, ?, ?)
			ON CONFLICT(paper_id, tag_id) DO UPDATE SET
				source = CASE WHEN excluded.source = 'user' THEN 'user' ELSE paper_tags.source END,
				origin = CASE WHEN excluded.source = 'user' THEN excluded.origin ELSE paper_tags.origin END`,
			paperID, tag.ID, src, origin,
		); err != nil {
			return nil, fmt.Errorf("library: attach tag %s to paper %s: %w", tag.ID, paperID, err)
		}
		tag.Source = src
		out = append(out, tag)
	}
	return out, nil
}

// cacheTag stores t under its exact name and, unless another spelling is already
// cached, under its case-folded name (marked so it cannot shadow an exact name).
func cacheTag(m map[string]model.Tag, t model.Tag) {
	m[t.Name] = t
	if folded := foldedTagKey(t.Name); m[folded].ID == "" {
		m[folded] = t
	}
}

func cachedTag(m map[string]model.Tag, name string) (model.Tag, bool) {
	if t, ok := m[name]; ok {
		return t, true
	}
	t, ok := m[foldedTagKey(name)]
	return t, ok
}

func foldedTagKey(name string) string { return "\x00" + strings.ToLower(name) }

func findOrCreateTagTx(ctx context.Context, tx *sql.Tx, id, name, color string) (model.Tag, error) {
	batch := bulkImportBatchFromContext(ctx)
	if batch != nil && id == "" && name != "" {
		if t, ok := cachedTag(batch.tagsByName, name); ok {
			return t, nil
		}
		if batch.parent != nil {
			if t, ok := cachedTag(batch.parent.tagsByName, name); ok {
				return t, nil
			}
		}
	}
	var tag model.Tag
	var col sql.NullString
	if id != "" {
		err := tx.QueryRowContext(ctx, `SELECT id, name, color FROM tags WHERE id = ?`, id).
			Scan(&tag.ID, &tag.Name, &col)
		if err == nil {
			tag.Color = col.String
			return tag, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return model.Tag{}, fmt.Errorf("library: lookup tag %s: %w", id, err)
		}
	}
	if name != "" && batch == nil {
		existing, found, err := FindTagByNameTx(ctx, tx, name)
		if err != nil {
			return model.Tag{}, err
		}
		if found {
			return existing, nil
		}
	}
	if name == "" {
		return model.Tag{}, fmt.Errorf("%w: tag name is required", ErrInvalidInput)
	}
	if id == "" {
		var err error
		id, err = newID()
		if err != nil {
			return model.Tag{}, err
		}
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO tags (id, name, color) VALUES (?, ?, ?) ON CONFLICT(name) DO NOTHING`,
		id, name, nullString(color),
	)
	if err != nil {
		return model.Tag{}, fmt.Errorf("library: insert tag %q: %w", name, err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		if err := tx.QueryRowContext(ctx, `SELECT id, name, color FROM tags WHERE name = ?`, name).
			Scan(&tag.ID, &tag.Name, &col); err != nil {
			return model.Tag{}, fmt.Errorf("library: lookup tag %q: %w", name, err)
		}
		tag.Color = col.String
		if batch != nil {
			cacheTag(batch.tagsByName, tag)
		}
		return tag, nil
	}
	created := model.Tag{ID: id, Name: name, Color: color}
	if batch != nil {
		cacheTag(batch.tagsByName, created)
	}
	return created, nil
}

func citationKeyExistsTx(ctx context.Context, q rowQueryer, key, excludePaperID string) (bool, error) {
	if batch := bulkImportBatchFromContext(ctx); batch != nil {
		return batch.HasCitationKey(key), nil
	}
	return citationKeyExistsInDBTx(ctx, q, key, excludePaperID)
}

func citationKeyExistsInDBTx(ctx context.Context, q rowQueryer, key, excludePaperID string) (bool, error) {
	var dummy int
	err := q.QueryRowContext(ctx,
		`SELECT 1 FROM papers WHERE citation_key = ? AND deleted_at IS NULL AND id <> ? LIMIT 1`,
		key, excludePaperID,
	).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("library: check citation_key %q: %w", key, err)
	}
	return true, nil
}

func generateUniqueCitationKeyTx(ctx context.Context, tx *sql.Tx, p *model.Paper) (string, error) {
	return generateUniqueCitationKeyWithTemplateTx(ctx, tx, p, "")
}

func generateUniqueCitationKeyFromDBTx(ctx context.Context, tx *sql.Tx, p *model.Paper) (string, error) {
	batch := bulkImportBatchFromContext(ctx)
	entry := PaperToCiteEntry(*p)
	base := cite.GenerateKeyWithTemplate(entry, "")
	var lookupErr error
	key := cite.Unique(base, func(cand string) bool {
		if batch != nil && batch.HasCitationKey(cand) {
			return true
		}
		exists, err := citationKeyExistsInDBTx(ctx, tx, cand, p.ID)
		if err != nil {
			lookupErr = err
			return false
		}
		if exists && batch != nil {
			batch.citeKeys[cand] = struct{}{}
		}
		return exists
	})
	if lookupErr != nil {
		return "", lookupErr
	}
	return key, nil
}

func isCitationKeyUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") && strings.Contains(msg, "papers.citation_key")
}

func generateUniqueCitationKeyWithTemplateTx(ctx context.Context, tx *sql.Tx, p *model.Paper, template string) (string, error) {
	entry := PaperToCiteEntry(*p)
	base := cite.GenerateKeyWithTemplate(entry, template)
	var lookupErr error
	key := cite.Unique(base, func(cand string) bool {
		exists, err := citationKeyExistsTx(ctx, tx, cand, p.ID)
		if err != nil {
			lookupErr = err
			return false
		}
		return exists
	})
	if lookupErr != nil {
		return "", lookupErr
	}
	return key, nil
}

// PaperToCiteEntry converts a model.Paper into a cite.Entry for citation key
// generation and bibliography export, resolving subtypes of "other", defaulting
// empty types to article, and mapping non-empty tags to keywords.
func PaperToCiteEntry(p model.Paper) cite.Entry {
	entryType := cite.EntryTypeForPaper(p.Type, p.Extra)

	creators := make([]cite.Creator, 0, len(p.Creators))
	for _, c := range p.Creators {
		creators = append(creators, cite.Creator{
			Family:  c.Family,
			Given:   c.Given,
			Literal: c.Literal,
			ORCID:   c.ORCID,
			Role:    cite.Role(c.Role),
		})
	}
	var year int
	if p.Year != nil {
		year = *p.Year
	}
	var keywords []string
	for _, t := range p.Tags {
		if t.Name != "" {
			keywords = append(keywords, t.Name)
		}
	}
	return cite.Entry{
		ID:          p.ID,
		Type:        entryType,
		Title:       p.Title,
		Creators:    creators,
		Year:        year,
		Date:        p.Date,
		Venue:       p.Venue,
		VenueShort:  p.VenueShort,
		Volume:      p.Volume,
		Issue:       p.Issue,
		Pages:       p.Pages,
		Publisher:   p.Publisher,
		DOI:         p.DOI,
		ArXivID:     p.ArXivID,
		PMID:        p.PMID,
		URL:         p.URL,
		Language:    p.Language,
		Abstract:    p.Abstract,
		CitationKey: p.CitationKey,
		Keywords:    keywords,
		Extra:       p.Extra,
	}
}

func normalizeDOIValue(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if norm, ok := ident.NormalizeDOI(s); ok {
		return norm
	}
	return strings.ToLower(s)
}

func normalizeArXivValue(raw string) (id string, version string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	if nid, ver, ok := ident.NormalizeArXiv(s); ok {
		return nid, ver
	}
	return s, ""
}

func loadCreatorsForPapers(ctx context.Context, q rowQueryer, paperIDs []string) (map[string][]model.Creator, error) {
	res := make(map[string][]model.Creator, len(paperIDs))
	if len(paperIDs) == 0 {
		return res, nil
	}
	inClause, args := IDInClause("pc.paper_id", paperIDs)
	rows, err := q.QueryContext(ctx, `
		SELECT pc.paper_id, c.id, c.family, c.given, c.literal, c.orcid, pc.role
		FROM paper_creators pc
		JOIN creators c ON c.id = pc.creator_id
		WHERE `+inClause+`
		ORDER BY pc.paper_id,
			CASE pc.role WHEN 'author' THEN 0 WHEN 'editor' THEN 1 WHEN 'translator' THEN 2 ELSE 3 END,
			pc.position ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("library: load creators: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var paperID string
		var c model.Creator
		var lit, orcid sql.NullString
		if err := rows.Scan(&paperID, &c.ID, &c.Family, &c.Given, &lit, &orcid, &c.Role); err != nil {
			return nil, fmt.Errorf("library: scan creator: %w", err)
		}
		c.Literal = lit.String
		c.ORCID = orcid.String
		res[paperID] = append(res[paperID], c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate creators: %w", err)
	}
	return res, nil
}

func loadTagsForPapers(ctx context.Context, q rowQueryer, paperIDs []string) (map[string][]model.Tag, error) {
	res := make(map[string][]model.Tag, len(paperIDs))
	if len(paperIDs) == 0 {
		return res, nil
	}
	inClause, args := IDInClause("pt.paper_id", paperIDs)
	rows, err := q.QueryContext(ctx, `
		SELECT pt.paper_id, t.id, t.name, t.color, pt.source
		FROM paper_tags pt
		JOIN tags t ON t.id = pt.tag_id
		WHERE `+inClause+`
		ORDER BY t.name COLLATE NOCASE ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("library: load tags: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var paperID string
		var t model.Tag
		var color sql.NullString
		if err := rows.Scan(&paperID, &t.ID, &t.Name, &color, &t.Source); err != nil {
			return nil, fmt.Errorf("library: scan tag: %w", err)
		}
		t.Color = color.String
		res[paperID] = append(res[paperID], t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate tags: %w", err)
	}
	return res, nil
}

func loadCollectionsForPapers(ctx context.Context, q rowQueryer, paperIDs []string) (map[string][]string, error) {
	res := make(map[string][]string, len(paperIDs))
	if len(paperIDs) == 0 {
		return res, nil
	}
	inClause, args := IDInClause("cp.paper_id", paperIDs)
	rows, err := q.QueryContext(ctx, `
		SELECT cp.paper_id, cp.collection_id
		FROM collection_papers cp
		JOIN collections c ON c.id = cp.collection_id
		WHERE `+inClause+`
		ORDER BY c.position ASC, c.name COLLATE NOCASE ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("library: load collections: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var paperID, colID string
		if err := rows.Scan(&paperID, &colID); err != nil {
			return nil, fmt.Errorf("library: scan collection_paper: %w", err)
		}
		res[paperID] = append(res[paperID], colID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate collection_papers: %w", err)
	}
	return res, nil
}

func loadAttachmentsForPapers(ctx context.Context, q rowQueryer, paperIDs []string) (map[string][]model.Attachment, error) {
	res := make(map[string][]model.Attachment, len(paperIDs))
	if len(paperIDs) == 0 {
		return res, nil
	}
	inClause, args := IDInClause("paper_id", paperIDs)
	rows, err := q.QueryContext(ctx, `
		SELECT id, paper_id, role, link_mode, path, content_type, sha256,
		       size, mtime, page_count, has_text_layer, state, added_at
		FROM attachments
		WHERE `+inClause+`
		ORDER BY CASE role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END, added_at ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("library: load attachments: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var a model.Attachment
		var pageCount, hasText sql.NullInt64
		if err := rows.Scan(
			&a.ID, &a.PaperID, &a.Role, &a.LinkMode, &a.Path, &a.ContentType,
			&a.SHA256, &a.Size, &a.MTime, &pageCount, &hasText, &a.State, &a.AddedAt,
		); err != nil {
			return nil, fmt.Errorf("library: scan attachment: %w", err)
		}
		if pageCount.Valid {
			pc := int(pageCount.Int64)
			a.PageCount = &pc
		}
		if hasText.Valid {
			ht := hasText.Int64 != 0
			a.HasTextLayer = &ht
		}
		res[a.PaperID] = append(res[a.PaperID], a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: iterate attachments: %w", err)
	}
	return res, nil
}

const idInClauseJSONThreshold = 500

// IDInClause returns a SQL predicate and bind arguments matching col against
// ids. Up to 500 IDs it emits "col IN (?,...,?)"; above that threshold it
// emits "col IN (SELECT value FROM json_each(?))" with a single JSON array
// parameter so queries never hit SQLite's MAX_VARIABLE_NUMBER (32766) limit.
func IDInClause(col string, ids []string) (string, []any) {
	if len(ids) == 0 {
		return "1 = 0", nil
	}
	if len(ids) <= idInClauseJSONThreshold {
		ph, args := InPlaceholders(ids)
		return col + " IN (" + ph + ")", args
	}
	raw, _ := json.Marshal(ids)
	return col + " IN (SELECT value FROM json_each(?))", []any{string(raw)}
}

// InPlaceholders builds a comma-separated SQL "?" placeholder list and
// matching []any argument slice for ids.
func InPlaceholders(ids []string) (string, []any) {
	var b strings.Builder
	args := make([]any, len(ids))
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		args[i] = id
	}
	return b.String(), args
}

func nonNilCreators(c []model.Creator) []model.Creator {
	if c == nil {
		return []model.Creator{}
	}
	return c
}

func nonNilTags(t []model.Tag) []model.Tag {
	if t == nil {
		return []model.Tag{}
	}
	return t
}

func cloneAnyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func marshalJSONMap(m map[string]any) (string, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func marshalStringMap(m map[string]string) (string, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
