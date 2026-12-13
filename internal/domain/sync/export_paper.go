package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

func exportOnePaper(ctx context.Context, db *sql.DB, opts ExportOptions, paperID string) (int, []string, error) {
	if err := ValidateSyncID(paperID); err != nil {
		return 0, nil, fmt.Errorf("export paper: %w", err)
	}
	paper, err := loadSyncPaper(ctx, db, paperID)
	if err != nil {
		return 0, nil, err
	}

	relDir := PaperRelDir(paperID)
	outRoot := opts.MetaOutputDir
	if outRoot == "" {
		outRoot = opts.LibraryDir
	}
	paperDir, err := SafeJoinUnderRoot(outRoot, relDir)
	if err != nil {
		return 0, nil, fmt.Errorf("export paper dir: %w", err)
	}
	paperLibDir, err := SafeJoinUnderRoot(opts.LibraryDir, relDir)
	if err != nil {
		return 0, nil, fmt.Errorf("export paper library dir: %w", err)
	}
	if err := os.MkdirAll(paperDir, 0o755); err != nil {
		return 0, nil, fmt.Errorf("create paper dir: %w", err)
	}

	var syncedFiles []string

	// Optionally convert linked attachments into managed copies before serializing paper.json.
	activeManagedFiles := make(map[string]struct{}, len(paper.Attachments))
	for i := range paper.Attachments {
		att := &paper.Attachments[i]
		if att.LinkMode == model.LinkLinked {
			if opts.ConvertLinkedToManaged {
				if err := convertLinkedAttachment(ctx, db, opts.LibraryDir, paperID, paperLibDir, att); err != nil {
					return 0, nil, fmt.Errorf("convert linked attachment %s: %w", att.ID, err)
				}
			} else {
				// Never leak local absolute paths to other devices (spec §19.3).
				att.Path = filepath.Base(att.Path)
			}
		}
		if att.LinkMode == model.LinkManaged && att.Path != "" {
			if filepath.IsAbs(att.Path) {
				if rel, err := filepath.Rel(opts.LibraryDir, att.Path); err == nil && !strings.HasPrefix(rel, "..") {
					att.Path = filepath.ToSlash(rel)
				} else {
					att.Path = filepath.Base(att.Path)
				}
			}
			if relBase, ok := strings.CutPrefix(att.Path, relDir+"/"); ok && !strings.Contains(relBase, "/") {
				activeManagedFiles[relBase] = struct{}{}
			}
			if opts.SkipPDFs && strings.EqualFold(path.Ext(att.Path), ".pdf") {
				continue
			}
			fullAtt, err := SafeJoinUnderRoot(opts.LibraryDir, att.Path)
			if err != nil {
				return 0, nil, fmt.Errorf("export managed attachment %s: %w", att.ID, err)
			}
			if _, err := os.Stat(fullAtt); err == nil {
				syncedFiles = append(syncedFiles, att.Path)
			}
		}
	}

	written := 0
	paperBytes, err := MarshalDeterministicJSON(paper)
	if err != nil {
		return 0, nil, fmt.Errorf("marshal paper.json: %w", err)
	}
	if changed, err := writeFileIfChanged(filepath.Join(paperDir, "paper.json"), paperBytes); err != nil {
		return 0, nil, fmt.Errorf("write paper.json: %w", err)
	} else if changed {
		written++
	}
	syncedFiles = append(syncedFiles, path.Join(relDir, "paper.json"))

	anns, err := loadPaperAnnotations(ctx, db, paperID)
	if err != nil {
		return 0, nil, err
	}
	annPath := filepath.Join(paperDir, "annotations.json")
	if len(anns) > 0 {
		annBytes, err := MarshalDeterministicJSON(anns)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal annotations.json: %w", err)
		}
		if changed, err := writeFileIfChanged(annPath, annBytes); err != nil {
			return 0, nil, fmt.Errorf("write annotations.json: %w", err)
		} else if changed {
			written++
		}
		syncedFiles = append(syncedFiles, path.Join(relDir, "annotations.json"))
	} else if err := os.Remove(annPath); err != nil && !os.IsNotExist(err) {
		return 0, nil, fmt.Errorf("remove empty annotations.json: %w", err)
	}

	edits, err := loadPaperExtractionEdits(ctx, db, paperID)
	if err != nil {
		return 0, nil, err
	}
	editsPath := filepath.Join(paperDir, "extraction-edits.json")
	if len(edits) > 0 {
		editsBytes, err := MarshalDeterministicJSON(edits)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal extraction-edits.json: %w", err)
		}
		if changed, err := writeFileIfChanged(editsPath, editsBytes); err != nil {
			return 0, nil, fmt.Errorf("write extraction-edits.json: %w", err)
		} else if changed {
			written++
		}
		syncedFiles = append(syncedFiles, path.Join(relDir, "extraction-edits.json"))
	} else if err := os.Remove(editsPath); err != nil && !os.IsNotExist(err) {
		return 0, nil, fmt.Errorf("remove empty extraction-edits.json: %w", err)
	}

	notes, err := loadPaperNotes(ctx, db, paperID)
	if err != nil {
		return 0, nil, err
	}
	notesDir := filepath.Join(paperDir, "notes")
	activeNoteFiles := make(map[string]struct{}, len(notes))
	for _, note := range notes {
		if err := ValidateSyncID(note.ID); err != nil {
			return 0, nil, fmt.Errorf("export note for paper %s: %w", paperID, err)
		}
		fname := note.ID + ".md"
		noteFull, err := SafeJoinUnderRoot(notesDir, fname)
		if err != nil {
			return 0, nil, fmt.Errorf("export note %s: %w", fname, err)
		}
		activeNoteFiles[fname] = struct{}{}
		noteBytes := FormatNoteFile(note)
		if changed, err := writeFileIfChanged(noteFull, noteBytes); err != nil {
			return 0, nil, fmt.Errorf("write note %s: %w", fname, err)
		} else if changed {
			written++
		}
		syncedFiles = append(syncedFiles, path.Join(relDir, "notes", fname))
	}
	if entries, err := os.ReadDir(notesDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
				continue
			}
			if _, ok := activeNoteFiles[entry.Name()]; !ok {
				if err := os.Remove(filepath.Join(notesDir, entry.Name())); err != nil && !os.IsNotExist(err) {
					return 0, nil, fmt.Errorf("remove stale note %s: %w", entry.Name(), err)
				}
			}
		}
	}
	if opts.MetaOutputDir == "" {
		if entries, err := os.ReadDir(paperDir); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				name := entry.Name()
				switch name {
				case "paper.json", "annotations.json", "extraction-edits.json":
					continue
				}
				if strings.HasPrefix(name, ".armari-") || strings.HasSuffix(name, ".armari-pending") {
					continue
				}
				if _, ok := activeManagedFiles[name]; !ok {
					if err := os.Remove(filepath.Join(paperDir, name)); err != nil && !os.IsNotExist(err) {
						return 0, nil, fmt.Errorf("remove stale attachment %s: %w", name, err)
					}
				}
			}
		}
	}

	return written, syncedFiles, nil
}

func convertLinkedAttachment(ctx context.Context, db *sql.DB, libraryDir, paperID, paperDir string, att *SyncAttachment) error {
	srcPath := att.Path
	if srcPath == "" {
		return nil
	}
	if !filepath.IsAbs(srcPath) {
		att.Path = filepath.Base(att.Path)
		return nil
	}
	info, err := os.Stat(srcPath)
	if err != nil {
		// Linked file missing on disk: keep as linked so we don't fail export.
		att.Path = filepath.Base(att.Path)
		return nil
	}
	baseName := filepath.Base(srcPath)
	if baseName == "" || baseName == "." || baseName == string(filepath.Separator) {
		baseName = att.ID + ".pdf"
	}
	destPath := uniqueTargetPath(paperDir, baseName)
	if err := copyFile(srcPath, destPath); err != nil {
		return err
	}
	shaHex, size, err := FileSHA256AndSize(destPath)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(libraryDir, destPath)
	if err != nil {
		return err
	}
	relSlash := filepath.ToSlash(rel)
	mtime := info.ModTime().UTC().UnixMilli()

	att.LinkMode = model.LinkManaged
	att.Path = relSlash
	att.SHA256 = shaHex
	att.Size = size

	if _, err := db.ExecContext(ctx,
		`UPDATE attachments SET link_mode = ?, path = ?, sha256 = ?, size = ?, mtime = ?, state = 'ok' WHERE id = ? AND paper_id = ?`,
		model.LinkManaged, relSlash, shaHex, size, mtime, att.ID, paperID,
	); err != nil {
		return fmt.Errorf("update converted attachment in db: %w", err)
	}
	return nil
}

func uniqueTargetPath(dir, name string) string {
	candidate := filepath.Join(dir, name)
	if _, err := os.Stat(candidate); os.IsNotExist(err) {
		return candidate
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; i < 10000; i++ {
		c := filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if _, err := os.Stat(c); os.IsNotExist(err) {
			return c
		}
	}
	return path.Join(dir, name)
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".armari-copy-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func loadSyncPaper(ctx context.Context, q SQLQuerier, paperID string) (SyncPaper, error) {
	var p SyncPaper
	var year sql.NullInt64
	var deletedAt sql.NullInt64
	var date, volume, issue, pages, publisher, doi, arxivID, pmid, urlStr, language, citationKey sql.NullString
	var extraRaw, sourcesRaw string
	var flagged, private int

	err := q.QueryRowContext(ctx, `
		SELECT id, status, type, title, abstract, year, date, venue, venue_short,
		       volume, issue, pages, publisher, doi, arxiv_id, pmid, url, language,
		       citation_key, rating, flagged, private, read_status, extra, field_sources,
		       added_at, updated_at, deleted_at
		FROM papers WHERE id = ?
	`, paperID).Scan(
		&p.ID, &p.Status, &p.Type, &p.Title, &p.Abstract, &year, &date, &p.Venue, &p.VenueShort,
		&volume, &issue, &pages, &publisher, &doi, &arxivID, &pmid, &urlStr, &language,
		&citationKey, &p.Rating, &flagged, &private, &p.ReadStatus, &extraRaw, &sourcesRaw,
		&p.AddedAt, &p.UpdatedAt, &deletedAt,
	)
	if err != nil {
		return SyncPaper{}, fmt.Errorf("select paper %s: %w", paperID, err)
	}
	if year.Valid {
		y := int(year.Int64)
		p.Year = &y
	}
	if deletedAt.Valid {
		d := deletedAt.Int64
		p.DeletedAt = &d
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

	if extraRaw != "" && extraRaw != "{}" {
		dec := json.NewDecoder(strings.NewReader(extraRaw))
		dec.UseNumber()
		if err := dec.Decode(&p.Extra); err != nil {
			return SyncPaper{}, fmt.Errorf("parse extra for %s: %w", paperID, err)
		}
		p.Extra = filterSyncExtra(p.Extra)
	}
	if sourcesRaw != "" && sourcesRaw != "{}" {
		if err := json.Unmarshal([]byte(sourcesRaw), &p.FieldSources); err != nil {
			return SyncPaper{}, fmt.Errorf("parse field_sources for %s: %w", paperID, err)
		}
		if len(p.FieldSources) == 0 {
			p.FieldSources = nil
		}
	}

	// Creators ordered by role, position.
	cRows, err := q.QueryContext(ctx, `
		SELECT c.id, c.family, c.given, COALESCE(c.literal, ''), COALESCE(c.orcid, ''), pc.role
		FROM paper_creators pc
		JOIN creators c ON c.id = pc.creator_id
		WHERE pc.paper_id = ?
		ORDER BY pc.role, pc.position
	`, paperID)
	if err != nil {
		return SyncPaper{}, fmt.Errorf("select creators for %s: %w", paperID, err)
	}
	defer cRows.Close()
	p.Creators = []SyncCreator{}
	for cRows.Next() {
		var c SyncCreator
		if err := cRows.Scan(&c.ID, &c.Family, &c.Given, &c.Literal, &c.ORCID, &c.Role); err != nil {
			return SyncPaper{}, err
		}
		p.Creators = append(p.Creators, c)
	}
	if err := cRows.Err(); err != nil {
		return SyncPaper{}, err
	}

	// Tags sorted by tag_id.
	tRows, err := q.QueryContext(ctx, `
		SELECT tag_id, source, origin FROM paper_tags WHERE paper_id = ? ORDER BY tag_id
	`, paperID)
	if err != nil {
		return SyncPaper{}, fmt.Errorf("select paper_tags for %s: %w", paperID, err)
	}
	defer tRows.Close()
	p.Tags = []SyncTagRef{}
	for tRows.Next() {
		var tr SyncTagRef
		if err := tRows.Scan(&tr.ID, &tr.Source, &tr.Origin); err != nil {
			return SyncPaper{}, err
		}
		if tr.Origin == "user" {
			tr.Origin = ""
		}
		p.Tags = append(p.Tags, tr)
	}
	if err := tRows.Err(); err != nil {
		return SyncPaper{}, err
	}

	// Collections sorted lexicographically (preserving non-default origin provenance per M-R-12).
	colRows, err := q.QueryContext(ctx, `
		SELECT collection_id, origin FROM collection_papers WHERE paper_id = ? ORDER BY collection_id
	`, paperID)
	if err != nil {
		return SyncPaper{}, fmt.Errorf("select collection_papers for %s: %w", paperID, err)
	}
	defer colRows.Close()
	p.Collections = []string{}
	for colRows.Next() {
		var cid, origin string
		if err := colRows.Scan(&cid, &origin); err != nil {
			return SyncPaper{}, err
		}
		p.Collections = append(p.Collections, cid)
		if origin != "" && origin != "user" {
			if p.CollectionOrigins == nil {
				p.CollectionOrigins = make(map[string]string)
			}
			p.CollectionOrigins[cid] = origin
		}
	}
	if err := colRows.Err(); err != nil {
		return SyncPaper{}, err
	}

	// Attachments sorted by id.
	aRows, err := q.QueryContext(ctx, `
		SELECT id, role, link_mode, path, content_type, sha256, size, page_count, has_text_layer, added_at
		FROM attachments WHERE paper_id = ? ORDER BY id
	`, paperID)
	if err != nil {
		return SyncPaper{}, fmt.Errorf("select attachments for %s: %w", paperID, err)
	}
	defer aRows.Close()
	p.Attachments = []SyncAttachment{}
	for aRows.Next() {
		var a SyncAttachment
		var pageCount, hasText sql.NullInt64
		if err := aRows.Scan(&a.ID, &a.Role, &a.LinkMode, &a.Path, &a.ContentType, &a.SHA256, &a.Size, &pageCount, &hasText, &a.AddedAt); err != nil {
			return SyncPaper{}, err
		}
		if pageCount.Valid {
			pc := int(pageCount.Int64)
			a.PageCount = &pc
		}
		if hasText.Valid {
			ht := hasText.Int64 != 0
			a.HasTextLayer = &ht
		}
		p.Attachments = append(p.Attachments, a)
	}
	if err := aRows.Err(); err != nil {
		return SyncPaper{}, err
	}

	return p, nil
}

func loadPaperAnnotations(ctx context.Context, q SQLQuerier, paperID string) (map[string]SyncAnnotation, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT an.id, an.attachment_id, an.type, COALESCE(an.text, ''), COALESCE(an.comment, ''),
		       COALESCE(an.color, ''), an.page_index, COALESCE(an.page_label, ''), an.rects,
		       an.sort_index, an.created_at, an.updated_at
		FROM annotations an
		JOIN attachments a ON a.id = an.attachment_id
		WHERE a.paper_id = ?
		ORDER BY an.id
	`, paperID)
	if err != nil {
		return nil, fmt.Errorf("select annotations for %s: %w", paperID, err)
	}
	defer rows.Close()

	out := make(map[string]SyncAnnotation)
	for rows.Next() {
		var an SyncAnnotation
		var rectsRaw string
		if err := rows.Scan(
			&an.ID, &an.AttachmentID, &an.Type, &an.Text, &an.Comment, &an.Color,
			&an.PageIndex, &an.PageLabel, &rectsRaw, &an.SortIndex, &an.CreatedAt, &an.UpdatedAt,
		); err != nil {
			return nil, err
		}
		an.Rects = []model.Rect{}
		if rectsRaw != "" && rectsRaw != "[]" {
			if err := json.Unmarshal([]byte(rectsRaw), &an.Rects); err != nil {
				return nil, fmt.Errorf("parse annotation rects %s: %w", an.ID, err)
			}
		}
		out[an.ID] = an
	}
	return out, rows.Err()
}

func loadPaperExtractionEdits(ctx context.Context, q SQLQuerier, paperID string) (map[string]map[string]SyncExtractionEdit, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT schema_id, path, op, value, schema_version, COALESCE(locator, ''), updated_at
		FROM extraction_edits
		WHERE paper_id = ?
		ORDER BY schema_id, path
	`, paperID)
	if err != nil {
		return nil, fmt.Errorf("select extraction_edits for %s: %w", paperID, err)
	}
	defer rows.Close()

	out := make(map[string]map[string]SyncExtractionEdit)
	for rows.Next() {
		var schemaID, fieldPath string
		var valueRaw sql.NullString
		var edit SyncExtractionEdit
		if err := rows.Scan(&schemaID, &fieldPath, &edit.Op, &valueRaw, &edit.SchemaVersion, &edit.Locator, &edit.UpdatedAt); err != nil {
			return nil, err
		}
		if valueRaw.Valid && valueRaw.String != "" {
			dec := json.NewDecoder(strings.NewReader(valueRaw.String))
			dec.UseNumber()
			if err := dec.Decode(&edit.Value); err != nil {
				return nil, fmt.Errorf("parse extraction_edit value (%s, %s): %w", schemaID, fieldPath, err)
			}
		}
		if out[schemaID] == nil {
			out[schemaID] = make(map[string]SyncExtractionEdit)
		}
		out[schemaID][fieldPath] = edit
	}
	return out, rows.Err()
}

func loadPaperNotes(ctx context.Context, q SQLQuerier, paperID string) ([]SyncNote, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, paper_id, body_md, origin, created_at, updated_at
		FROM notes
		WHERE paper_id = ?
		ORDER BY id
	`, paperID)
	if err != nil {
		return nil, fmt.Errorf("select notes for %s: %w", paperID, err)
	}
	defer rows.Close()

	var notes []SyncNote
	for rows.Next() {
		var n SyncNote
		if err := rows.Scan(&n.ID, &n.PaperID, &n.BodyMD, &n.Origin, &n.CreatedAt, &n.UpdatedAt); err != nil {
			return nil, err
		}
		if n.Origin == "user" {
			n.Origin = ""
		}
		notes = append(notes, n)
	}
	sort.Slice(notes, func(i, j int) bool { return notes[i].ID < notes[j].ID })
	return notes, rows.Err()
}

// syncExtraAllowlist enumerates bibliographic/metadata keys in papers.extra that
// are safe to export across devices. Machine-local caches (such as extra.identify,
// which holds local PDF absolute paths and first-page body text) are excluded (B4).
var syncExtraAllowlist = map[string]bool{
	"arxiv_version":          true,
	"arxiv_journal_ref":      true,
	"arxiv_primary_category": true,
	"arxiv_categories":       true,
	"primary_class":          true,
	"thesis_type":            true,
	"report_type":            true,
	"series":                 true,
	"chapter":                true,
	"edition":                true,
	"address":                true,
	"isbn":                   true,
	"issn":                   true,
	"note":                   true,
	"keywords":               true,
	"bib_type":               true,
	"subtype":                true,
	"dblp_key":               true,
	"oa_pdf_url":             true,
	"open_access_pdf_url":    true,
	"needs_review_reason":    true,
}

func isSyncAllowedExtraKey(key string) bool {
	return syncExtraAllowlist[key]
}

func filterSyncExtra(extra map[string]any) map[string]any {
	if len(extra) == 0 {
		return nil
	}
	var out map[string]any
	for k, v := range extra {
		if !isSyncAllowedExtraKey(k) {
			continue
		}
		if out == nil {
			out = make(map[string]any)
		}
		out[k] = v
	}
	return out
}
