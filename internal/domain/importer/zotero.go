package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdfannot"
)

// ErrInvalidZoteroDB is returned when the supplied path is not a readable Zotero SQLite database.
var ErrInvalidZoteroDB = errors.New("importer: invalid or unreadable zotero.sqlite database")

var (
	zoteroYearRe  = regexp.MustCompile(`\b(1[5-9]\d{2}|20\d{2}|21\d{2})\b`)
	zoteroISORe   = regexp.MustCompile(`^(\d{4})(?:-(\d{2})(?:-(\d{2}))?)?`)
	zoteroArXivRe = regexp.MustCompile(`(?i)\barxiv\s*[:\s]\s*([a-z\-]+(?:\.[a-z\-]+)?/\d{7}(?:v\d+)?|\d{4}\.\d{4,5}(?:v\d+)?)`)
)

// ImportZoteroSQLite reads a Zotero 7 (or Zotero 6) SQLite database by copying
// it to an isolated temporary snapshot and opening the snapshot read-only.
// The original zotero.sqlite (and any sibling -wal/-shm files) is never
// modified or locked for writing.
func ImportZoteroSQLite(ctx context.Context, sqlitePath string, opts ZoteroImportOptions) (ZoteroImportResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ZoteroImportResult{}, err
	}
	if strings.TrimSpace(sqlitePath) == "" {
		return ZoteroImportResult{}, fmt.Errorf("%w: empty path", ErrInvalidZoteroDB)
	}

	info, err := os.Stat(sqlitePath)
	if err != nil {
		return ZoteroImportResult{}, fmt.Errorf("%w: %v", ErrInvalidZoteroDB, err)
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return ZoteroImportResult{}, fmt.Errorf("%w: %q is not a regular file", ErrInvalidZoteroDB, sqlitePath)
	}

	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = filepath.Dir(sqlitePath)
	}

	db, cleanup, err := openZoteroSnapshot(ctx, sqlitePath)
	if err != nil {
		return ZoteroImportResult{}, err
	}
	defer cleanup()

	tables, err := listSQLiteTables(ctx, db)
	if err != nil {
		return ZoteroImportResult{}, fmt.Errorf("%w: inspect schema: %v", ErrInvalidZoteroDB, err)
	}
	for _, req := range []string{"items", "itemdata", "itemdatavalues"} {
		if !tables[req] {
			return ZoteroImportResult{}, fmt.Errorf("%w: missing required table %q", ErrInvalidZoteroDB, req)
		}
	}
	if !tables["itemtypes"] && !tables["itemtypescombined"] {
		return ZoteroImportResult{}, fmt.Errorf("%w: missing required table \"itemTypes\"", ErrInvalidZoteroDB)
	}
	if !tables["fields"] && !tables["fieldscombined"] {
		return ZoteroImportResult{}, fmt.Errorf("%w: missing required table \"fields\"", ErrInvalidZoteroDB)
	}

	res := ZoteroImportResult{Source: "zotero-sqlite"}

	// Determine eligible libraries.
	allowedLibs, err := loadAllowedZoteroLibraries(ctx, db, tables, opts)
	if err != nil {
		return ZoteroImportResult{}, err
	}

	tagColors := loadZoteroTagColors(ctx, db, tables, allowedLibs)

	// 1. Load collections (nested hierarchy, topologically ordered).
	collections, colByID, err := loadZoteroCollections(ctx, db, tables, allowedLibs)
	if err != nil {
		return ZoteroImportResult{}, err
	}
	res.Collections = collections

	// 2. Load top-level bibliographic items, excluding deletedItems and child types.
	itemTypes := make(map[int64]string)
	if tables["itemtypes"] {
		m, merr := loadIDNameMap(ctx, db, "SELECT itemTypeID, typeName FROM itemTypes")
		if merr != nil {
			return ZoteroImportResult{}, merr
		}
		for k, v := range m {
			itemTypes[k] = v
		}
	}
	if tables["itemtypescombined"] {
		if m, merr := loadIDNameMap(ctx, db, "SELECT itemTypeID, typeName FROM itemTypesCombined"); merr == nil {
			for k, v := range m {
				itemTypes[k] = v
			}
		}
	}
	fieldsMap := make(map[int64]string)
	if tables["fields"] {
		m, merr := loadIDNameMap(ctx, db, "SELECT fieldID, fieldName FROM fields")
		if merr != nil {
			return ZoteroImportResult{}, merr
		}
		for k, v := range m {
			fieldsMap[k] = v
		}
	}
	if tables["fieldscombined"] {
		if m, merr := loadIDNameMap(ctx, db, "SELECT fieldID, fieldName FROM fieldsCombined"); merr == nil {
			for k, v := range m {
				fieldsMap[k] = v
			}
		}
	}
	creatorTypes := map[int64]string{}
	if tables["creatortypes"] {
		if m, merr := loadIDNameMap(ctx, db, "SELECT creatorTypeID, creatorType FROM creatorTypes"); merr == nil {
			creatorTypes = m
		}
	}

	deletedIDs := map[int64]bool{}
	if tables["deleteditems"] {
		if m, derr := loadIDSet(ctx, db, "SELECT itemID FROM deletedItems"); derr == nil {
			deletedIDs = m
		}
	}

	rawItems, err := loadZoteroItems(ctx, db, allowedLibs, deletedIDs, itemTypes)
	if err != nil {
		return ZoteroImportResult{}, err
	}

	// Build indexes by itemID for papers, attachments, and notes.
	itemDataByID, err := loadZoteroItemData(ctx, db, fieldsMap)
	if err != nil {
		return ZoteroImportResult{}, err
	}
	creatorsByID, err := loadZoteroCreators(ctx, db, tables, creatorTypes)
	if err != nil {
		return ZoteroImportResult{}, err
	}
	itemColsByID, err := loadZoteroCollectionItems(ctx, db, tables, colByID)
	if err != nil {
		return ZoteroImportResult{}, err
	}

	bbtKeys, err := loadBetterBibTeXKeys(ctx, dataDir)
	if err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("Better BibTeX citation keys could not be read: %v", err))
	}

	itemMetaByID := make(map[int64]zoteroRawItem, len(rawItems))
	allowedTagItems := make(map[int64]bool, len(rawItems))
	for _, ri := range rawItems {
		itemMetaByID[ri.itemID] = ri
		switch ri.typeName {
		case "attachment", "note", "annotation":
			// Added selectively below only for surviving top-level standalone attachments.
		default:
			allowedTagItems[ri.itemID] = true
		}
	}

	// Load attachments early so top-level standalone attachments (parentItemID IS NULL)
	// are included in allowedTagItems while child attachments of trashed/excluded items are not.
	var loadedAtts []zoteroAttachmentRecord
	if tables["itemattachments"] {
		atts, err := loadZoteroAttachments(ctx, db, deletedIDs, itemMetaByID, itemDataByID, dataDir, opts.LinkedAttachmentBaseDir)
		if err != nil {
			return ZoteroImportResult{}, err
		}
		loadedAtts = atts
		if opts.AllowAttachmentPath != nil {
			for i := range loadedAtts {
				if loadedAtts[i].att.ResolvedPath == "" {
					continue
				}
				if resolved, ok := opts.AllowAttachmentPath(loadedAtts[i].att.ResolvedPath); ok {
					loadedAtts[i].att.ResolvedPath = resolved
				} else {
					res.Warnings = append(res.Warnings, fmt.Sprintf("attachment %q is outside allowed import directories and was skipped", filepath.Base(loadedAtts[i].att.ResolvedPath)))
					loadedAtts[i].att.ResolvedPath = ""
					loadedAtts[i].att.Exists = false
				}
			}
		}
		for _, a := range loadedAtts {
			if !a.hasParent {
				allowedTagItems[a.att.ZoteroID] = true
			}
		}
	}

	itemTagsByID, allTags, err := loadZoteroItemTags(ctx, db, tables, tagColors, allowedTagItems)
	if err != nil {
		return ZoteroImportResult{}, err
	}
	res.Tags = allTags

	// 3. Construct top-level ZoteroItem entries for non-attachment/note/annotation items.
	paperIdxByID := make(map[int64]int, len(rawItems))
	for _, ri := range rawItems {
		switch ri.typeName {
		case "attachment", "note", "annotation":
			continue
		}
		bbtKey := bbtKeys[zoteroItemRef{libraryID: ri.libraryID, key: ri.key}]
		zItem := buildZoteroItem(ri, itemDataByID[ri.itemID], creatorsByID[ri.itemID], itemColsByID[ri.itemID], itemTagsByID[ri.itemID], bbtKey, opts)
		paperIdxByID[ri.itemID] = len(res.Items)
		res.Items = append(res.Items, zItem)
	}

	// 4. Attach child attachments to parent items, and promote top-level standalone
	// attachments (parentItemID IS NULL) into draft ZoteroItems so standalone PDFs
	// and their Zotero 7 annotations are preserved.
	attLocation := make(map[int64][2]int) // attachmentItemID -> [paperIdx, attIdx]
	for _, a := range loadedAtts {
		if a.hasParent {
			if pIdx, ok := paperIdxByID[a.parentItemID]; ok {
				aIdx := len(res.Items[pIdx].Attachments)
				res.Items[pIdx].Attachments = append(res.Items[pIdx].Attachments, a.att)
				attLocation[a.att.ZoteroID] = [2]int{pIdx, aIdx}
			}
			continue
		}
		// Top-level standalone attachment.
		meta, ok := itemMetaByID[a.att.ZoteroID]
		if !ok {
			continue
		}
		zItem := buildStandaloneAttachmentItem(meta, a.att, itemColsByID[a.att.ZoteroID], itemTagsByID[a.att.ZoteroID], opts)
		pIdx := len(res.Items)
		res.Items = append(res.Items, zItem)
		paperIdxByID[a.att.ZoteroID] = pIdx
		attLocation[a.att.ZoteroID] = [2]int{pIdx, 0}
	}

	// 5. Load notes and attach them to their parent items (or StandaloneNotes when parentItemID IS NULL).
	// Child notes of deleted or excluded parent items are discarded rather than promoted to StandaloneNotes.
	if tables["itemnotes"] {
		notes, err := loadZoteroNotes(ctx, db, deletedIDs, itemMetaByID)
		if err != nil {
			return ZoteroImportResult{}, err
		}
		for _, n := range notes {
			if n.hasParent {
				if idx, ok := paperIdxByID[n.parentItemID]; ok {
					res.Items[idx].Notes = append(res.Items[idx].Notes, n.note)
				}
				continue
			}
			res.StandaloneNotes = append(res.StandaloneNotes, n.note)
		}
	}

	// 6. Load Zotero 7 native PDF annotations (itemAnnotations) and convert coordinates.
	if tables["itemannotations"] && len(attLocation) > 0 {
		rawAnnots, err := loadZoteroAnnotations(ctx, db, deletedIDs, itemMetaByID)
		if err != nil {
			return ZoteroImportResult{}, err
		}
		if len(rawAnnots) > 0 {
			var pdfEng *pdfannot.Engine
			defer func() {
				if pdfEng != nil {
					_ = pdfEng.Close()
				}
			}()
			pageBoxCache := make(map[string][]pdfannot.PageBox)
			pageBoxErrs := make(map[string]bool)

			for _, ra := range rawAnnots {
				loc, ok := attLocation[ra.parentItemID]
				if !ok {
					continue
				}
				att := &res.Items[loc[0]].Attachments[loc[1]]

				var boxes []pdfannot.PageBox
				if !opts.SkipPDFCoordinateConversion && att.IsPDF && att.Exists && att.ResolvedPath != "" {
					if cached, hit := pageBoxCache[att.ResolvedPath]; hit {
						boxes = cached
					} else if !pageBoxErrs[att.ResolvedPath] {
						if pdfEng == nil {
							eng, eerr := pdfannot.NewEngine(ctx)
							if eerr != nil {
								res.Warnings = append(res.Warnings, fmt.Sprintf("pdfannot engine init failed: %v", eerr))
								pageBoxErrs[att.ResolvedPath] = true
							} else {
								pdfEng = eng
							}
						}
						if pdfEng != nil {
							pb, perr := pdfEng.ReadPageBoxes(ctx, att.ResolvedPath)
							if perr != nil {
								res.Warnings = append(res.Warnings, fmt.Sprintf("read PDF page boxes for %s: %v", filepath.Base(att.ResolvedPath), perr))
								pageBoxErrs[att.ResolvedPath] = true
								// If a corrupt PDF aborted the WASM module, discard the dead engine so
								// remaining valid PDFs re-initialize a fresh instance cleanly.
								if errors.Is(perr, pdfannot.ErrEngineClosed) {
									_ = pdfEng.Close()
									pdfEng = nil
								}
							} else {
								boxes = pb
								pageBoxCache[att.ResolvedPath] = pb
							}
						}
					}
				}

				za, warn := convertZoteroAnnotation(ra, boxes)
				if warn != "" {
					res.Warnings = append(res.Warnings, warn)
				}
				att.Annotations = append(att.Annotations, za)
			}

			// Keep annotations deterministically sorted on each attachment.
			for i := range res.Items {
				for j := range res.Items[i].Attachments {
					anns := res.Items[i].Attachments[j].Annotations
					sort.SliceStable(anns, func(a, b int) bool {
						return anns[a].Annotation.SortIndex < anns[b].Annotation.SortIndex
					})
				}
			}
		}
	}

	return res, nil
}

func openZoteroSnapshot(ctx context.Context, sqlitePath string) (*sql.DB, func(), error) {
	tmpDir, err := os.MkdirTemp("", "armari-zotero-snapshot-*")
	if err != nil {
		return nil, nil, fmt.Errorf("importer: create snapshot dir: %w", err)
	}
	cleanupDir := func() {
		_ = os.RemoveAll(tmpDir)
	}

	snapPath := filepath.Join(tmpDir, "zotero.sqlite")
	if err := copyFileReadOnly(sqlitePath, snapPath); err != nil {
		cleanupDir()
		return nil, nil, fmt.Errorf("%w: copy snapshot: %v", ErrInvalidZoteroDB, err)
	}

	hasSidecar := false
	if err := copyFileReadOnly(sqlitePath+"-wal", snapPath+"-wal"); err == nil {
		// Copy -wal only; let SQLite safely rebuild -shm on the disposable snapshot.
		hasSidecar = true
	} else if !errors.Is(err, os.ErrNotExist) {
		cleanupDir()
		return nil, nil, fmt.Errorf("%w: copy wal: %v", ErrInvalidZoteroDB, err)
	}
	if err := copyFileReadOnly(sqlitePath+"-journal", snapPath+"-journal"); err == nil {
		// Copy rollback journal (Zotero's default journal mode) so SQLite rolls back safely on the snapshot.
		hasSidecar = true
	} else if !errors.Is(err, os.ErrNotExist) {
		cleanupDir()
		return nil, nil, fmt.Errorf("%w: copy journal: %v", ErrInvalidZoteroDB, err)
	}

	dsn := sqliteFileDSN(snapPath, !hasSidecar)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		cleanupDir()
		return nil, nil, fmt.Errorf("%w: open snapshot: %v", ErrInvalidZoteroDB, err)
	}
	db.SetMaxOpenConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		cleanupDir()
		return nil, nil, fmt.Errorf("%w: ping snapshot: %v", ErrInvalidZoteroDB, err)
	}
	// Enforce query_only on the snapshot connection (after WAL/journal recovery if any).
	if _, err := db.ExecContext(ctx, "PRAGMA query_only = ON;"); err != nil {
		_ = db.Close()
		cleanupDir()
		return nil, nil, fmt.Errorf("%w: enforce query_only: %v", ErrInvalidZoteroDB, err)
	}

	cleanup := func() {
		_ = db.Close()
		_ = os.RemoveAll(tmpDir)
	}
	return db, cleanup, nil
}

func sqliteFileDSN(path string, readOnly bool) string {
	slashed := filepath.ToSlash(path)
	u := &url.URL{
		Scheme: "file",
		Path:   slashed,
	}
	q := u.Query()
	if readOnly {
		q.Set("mode", "ro")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func copyFileReadOnly(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

type zoteroAnnotPosition struct {
	PageIndex     int          `json:"pageIndex"`
	Rects         [][4]float64 `json:"rects"`
	NextPageRects [][4]float64 `json:"nextPageRects"`
	Paths         [][]float64  `json:"paths"`
	Rotation      int          `json:"rotation"`
}

func convertZoteroAnnotation(ra zoteroRawAnnotation, pageBoxes []pdfannot.PageBox) (ZoteroAnnotation, string) {
	armariType, rawKind := mapZoteroAnnotType(ra.rawType)
	var pos zoteroAnnotPosition
	var warning string
	if ra.positionJSON != "" {
		if err := json.Unmarshal([]byte(ra.positionJSON), &pos); err != nil {
			warning = fmt.Sprintf("zotero annotation %s: malformed position JSON: %v", ra.key, err)
		}
	}
	if pos.PageIndex < 0 {
		pos.PageIndex = 0
	}

	rawRects := pos.Rects
	if len(rawRects) == 0 && len(pos.Paths) > 0 {
		rawRects = inkPathsToBoundingRects(pos.Paths)
	}

	var rects []model.Rect
	coordsConverted := false
	if len(rawRects) > 0 {
		if pos.PageIndex < len(pageBoxes) {
			pb := pageBoxes[pos.PageIndex]
			rects = make([]model.Rect, 0, len(rawRects))
			for _, r := range rawRects {
				converted, err := pdfannot.FromPDFRect(r, pb.CropBox, pb.Rotate)
				if err != nil {
					rects = append(rects, docjson.NormalizeRect(model.Rect(r)))
					continue
				}
				rects = append(rects, converted)
			}
			coordsConverted = true
		} else {
			rects = make([]model.Rect, 0, len(rawRects))
			for _, r := range rawRects {
				rects = append(rects, docjson.NormalizeRect(model.Rect(r)))
			}
		}
	}

	pageLabel := ra.pageLabel
	if pageLabel == "" && pos.PageIndex < len(pageBoxes) {
		pageLabel = pageBoxes[pos.PageIndex].PageLabel
	}

	// Always emit armari's canonical dot-delimited sort_index (%05d.%06d.%06d).
	sortIndex := pdfannot.BuildSortIndex(pos.PageIndex, rects)

	ann := model.Annotation{
		Type:      armariType,
		Text:      ra.text,
		Comment:   ra.comment,
		Color:     pdfannot.NormalizeColor(ra.color),
		PageIndex: pos.PageIndex,
		PageLabel: pageLabel,
		Rects:     rects,
		SortIndex: sortIndex,
		CreatedAt: ra.createdAt,
		UpdatedAt: ra.updatedAt,
	}

	return ZoteroAnnotation{
		ZoteroID:       ra.itemID,
		ZoteroKey:      ra.key,
		Annotation:     ann,
		Author:         ra.authorName,
		RawColor:       ra.color,
		RawType:        rawKind,
		CoordsInPage56: coordsConverted,
	}, warning
}

func inkPathsToBoundingRects(paths [][]float64) [][4]float64 {
	out := make([][4]float64, 0, len(paths))
	for _, pts := range paths {
		if len(pts) < 2 {
			continue
		}
		minX, maxX := pts[0], pts[0]
		minY, maxY := pts[1], pts[1]
		for i := 2; i+1 < len(pts); i += 2 {
			x, y := pts[i], pts[i+1]
			if x < minX {
				minX = x
			}
			if x > maxX {
				maxX = x
			}
			if y < minY {
				minY = y
			}
			if y > maxY {
				maxY = y
			}
		}
		out = append(out, [4]float64{minX, minY, maxX, maxY})
	}
	return out
}

func buildStandaloneAttachmentItem(
	ri zoteroRawItem,
	att ZoteroAttachment,
	colKeys []string,
	tags []ZoteroTag,
	opts ZoteroImportOptions,
) ZoteroItem {
	title := strings.TrimSpace(att.Title)
	if title == "" {
		base := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(att.RawPath), "storage:"), "attachments:")
		base = strings.ReplaceAll(base, "\\", "/")
		base = filepath.Base(base)
		if base != "" && base != "." && base != "/" {
			title = strings.TrimSuffix(base, filepath.Ext(base))
		}
	}
	modelTags := make([]model.Tag, 0, len(tags))
	for _, t := range tags {
		modelTags = append(modelTags, model.Tag{Name: t.Name, Color: t.Color, Source: t.Source})
	}
	extra := map[string]any{
		"zotero_key":                   ri.key,
		"zotero_type":                  "attachment",
		"zotero_standalone_attachment": true,
	}
	sources := map[string]string{}
	if title != "" {
		sources["title"] = "zotero"
	}
	paper := model.Paper{
		Status:       model.StatusDraft,
		Type:         "other",
		Title:        title,
		Private:      opts.Private,
		Extra:        extra,
		FieldSources: sources,
		AddedAt:      ri.dateAdded,
		UpdatedAt:    ri.dateModified,
		Tags:         modelTags,
		Collections:  append([]string(nil), colKeys...),
	}
	return ZoteroItem{
		ZoteroID:       ri.itemID,
		ZoteroKey:      ri.key,
		ZoteroType:     "attachment",
		Paper:          paper,
		Complete:       false,
		CollectionKeys: append([]string(nil), colKeys...),
		Tags:           append([]ZoteroTag(nil), tags...),
		Attachments:    []ZoteroAttachment{att},
	}
}

func buildZoteroItem(
	ri zoteroRawItem,
	fields map[string]string,
	creators []model.Creator,
	colKeys []string,
	tags []ZoteroTag,
	bbtKey string,
	opts ZoteroImportOptions,
) ZoteroItem {
	const srcName = "zotero"

	title := strings.TrimSpace(fields["title"])
	abstract := strings.TrimSpace(fields["abstractNote"])
	rawDate := strings.TrimSpace(fields["date"])
	isoDate, yearPtr := parseZoteroDate(rawDate)

	venue := firstNonEmpty(
		fields["publicationTitle"],
		fields["proceedingsTitle"],
		fields["conferenceName"],
		fields["bookTitle"],
		fields["blogTitle"],
		fields["websiteTitle"],
		fields["university"],
		fields["institution"],
	)
	venueShort := strings.TrimSpace(fields["journalAbbreviation"])
	volume := strings.TrimSpace(fields["volume"])
	issue := firstNonEmpty(fields["issue"], fields["number"])
	pages := strings.TrimSpace(fields["pages"])
	publisher := strings.TrimSpace(fields["publisher"])
	rawURL := strings.TrimSpace(fields["url"])
	language := strings.TrimSpace(fields["language"])

	extraKey, extraDOI, extraArXiv, extraArXivVer, extraPMID, extraRem := parseZoteroExtra(fields["extra"])
	// Zotero's own field first, then a key pinned in Extra, then the key Better
	// BibTeX generated and keeps only in its own database.
	citationKey := strings.TrimSpace(firstNonEmpty(fields["citationKey"], extraKey, bbtKey))

	doi := ""
	arxivID := extraArXiv
	arxivVer := extraArXivVer
	if rawDOI := firstNonEmpty(fields["DOI"], extraDOI); rawDOI != "" {
		if norm, ok := ident.NormalizeDOI(rawDOI); ok {
			doi = norm
			if arxivID == "" && strings.HasPrefix(norm, "10.48550/arxiv.") {
				if aid, ver, aok := ident.NormalizeArXiv(strings.TrimPrefix(norm, "10.48550/arxiv.")); aok {
					arxivID = aid
					arxivVer = ver
				}
			}
		} else {
			doi = strings.ToLower(strings.TrimSpace(rawDOI))
		}
	}
	if arxivID == "" {
		if m := zoteroArXivRe.FindStringSubmatch(firstNonEmpty(fields["archiveID"], fields["archive"])); len(m) == 2 {
			if aid, ver, ok := ident.NormalizeArXiv(m[1]); ok {
				arxivID = aid
				arxivVer = ver
			}
		}
	}
	if arxivID == "" && rawURL != "" {
		if uids := ident.ExtractURLIdentifiers(rawURL); uids.ArXivID != "" {
			arxivID = uids.ArXivID
			arxivVer = uids.ArXivVersion
		}
	}
	if doi == "" && rawURL != "" {
		if uids := ident.ExtractURLIdentifiers(rawURL); uids.DOI != "" {
			doi = uids.DOI
		}
	}

	extra := make(map[string]any)
	extra["zotero_key"] = ri.key
	if ri.typeName != "" {
		extra["zotero_type"] = ri.typeName
	}
	if arxivVer != "" {
		extra["arxiv_version"] = arxivVer
	}
	if extraRem != "" {
		extra["zotero_extra"] = extraRem
	}
	for _, k := range []string{"ISBN", "ISSN", "shortTitle", "series", "place", "edition", "rights", "callNumber", "archive", "archiveLocation"} {
		if v := strings.TrimSpace(fields[k]); v != "" {
			extra[strings.ToLower(k)] = v
		}
	}

	sources := make(map[string]string)
	mark := func(field, val string) {
		if strings.TrimSpace(val) != "" {
			sources[field] = srcName
		}
	}
	mark("title", title)
	mark("abstract", abstract)
	mark("venue", venue)
	mark("venue_short", venueShort)
	mark("volume", volume)
	mark("issue", issue)
	mark("pages", pages)
	mark("publisher", publisher)
	mark("doi", doi)
	mark("arxiv_id", arxivID)
	mark("pmid", extraPMID)
	mark("url", rawURL)
	mark("language", language)
	mark("date", isoDate)
	if yearPtr != nil {
		sources["year"] = srcName
	}
	if len(creators) > 0 {
		sources["creators"] = srcName
	}

	modelTags := make([]model.Tag, 0, len(tags))
	for _, t := range tags {
		modelTags = append(modelTags, model.Tag{
			Name:   t.Name,
			Color:  t.Color,
			Source: t.Source,
		})
	}

	if subtype := zoteroItemSubtype(ri.typeName); subtype != "" {
		if extra == nil {
			extra = make(map[string]any)
		}
		extra[cite.ExtraSubtypeKey] = subtype
	}
	paper := model.Paper{
		Type:         mapZoteroItemType(ri.typeName),
		Title:        title,
		Abstract:     abstract,
		Year:         yearPtr,
		Date:         isoDate,
		Venue:        venue,
		VenueShort:   venueShort,
		Volume:       volume,
		Issue:        issue,
		Pages:        pages,
		Publisher:    publisher,
		DOI:          doi,
		ArXivID:      arxivID,
		PMID:         extraPMID,
		URL:          rawURL,
		Language:     language,
		CitationKey:  citationKey,
		Private:      opts.Private,
		Extra:        extra,
		FieldSources: sources,
		AddedAt:      ri.dateAdded,
		UpdatedAt:    ri.dateModified,
		Creators:     creators,
		Tags:         modelTags,
		Collections:  append([]string(nil), colKeys...),
	}
	if isBibEntryComplete(paper) {
		paper.Status = model.StatusOK
	} else {
		paper.Status = model.StatusDraft
	}

	return ZoteroItem{
		ZoteroID:       ri.itemID,
		ZoteroKey:      ri.key,
		ZoteroType:     ri.typeName,
		Paper:          paper,
		PreferredKey:   citationKey,
		Complete:       isBibEntryComplete(paper),
		CollectionKeys: append([]string(nil), colKeys...),
		Tags:           append([]ZoteroTag(nil), tags...),
	}
}

func resolveZoteroAttachmentPath(dataDir, linkedBaseDir, itemKey, rawPath, contentType string, linkMode int) (resolvedPath, armariMode string, isPDF, exists bool) {
	rawPath = strings.TrimSpace(rawPath)
	isPDF = strings.EqualFold(strings.TrimSpace(contentType), "application/pdf") ||
		strings.HasSuffix(strings.ToLower(rawPath), ".pdf")

	switch linkMode {
	case 0, 1: // LINK_MODE_IMPORTED_FILE, LINK_MODE_IMPORTED_URL
		armariMode = model.LinkManaged
		if strings.HasPrefix(rawPath, "storage:") {
			rel := strings.TrimPrefix(rawPath, "storage:")
			if normRel, ok := normalizeRelativeSubpath(rel); ok && dataDir != "" && isSafeSinglePathSegment(itemKey) {
				storageBase := filepath.Join(dataDir, "storage")
				itemDir := filepath.Join(storageBase, itemKey)
				candidate := filepath.Join(itemDir, filepath.FromSlash(normRel))
				// Enforce strict lexical + symlink confinement within both dataDir/storage and storage/<itemKey>.
				if _, _, okItem := confinePath(itemDir, candidate); okItem {
					if resolved, ex, okBase := confinePath(storageBase, candidate); okBase {
						resolvedPath = resolved
						exists = ex
					}
				}
			}
		}
	case 2: // LINK_MODE_LINKED_FILE
		armariMode = model.LinkLinked
		if strings.HasPrefix(rawPath, "attachments:") {
			rel := strings.TrimPrefix(rawPath, "attachments:")
			if normRel, ok := normalizeRelativeSubpath(rel); ok && linkedBaseDir != "" {
				candidate := filepath.Join(linkedBaseDir, filepath.FromSlash(normRel))
				if resolved, ex, ok := confinePath(linkedBaseDir, candidate); ok {
					resolvedPath = resolved
					exists = ex
				}
			}
		} else if filepath.IsAbs(rawPath) && !hasTraversalSegment(rawPath) && !strings.ContainsRune(rawPath, '\x00') {
			cleaned := filepath.Clean(rawPath)
			resolvedPath = cleaned
			if info, err := os.Stat(cleaned); err == nil && info.Mode().IsRegular() {
				exists = true
			}
		}
	default: // 3=LINK_MODE_LINKED_URL, 4=LINK_MODE_EMBEDDED_IMAGE
		armariMode = "url"
	}

	return resolvedPath, armariMode, isPDF, exists
}

func isSafeSinglePathSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsAny(seg, `/\:`+"\x00") {
		return false
	}
	return true
}

// normalizeRelativeSubpath normalizes Windows backslashes to forward slashes and
// rejects empty, absolute, drive-prefixed, NUL-containing, or '..' traversal paths.
func normalizeRelativeSubpath(rel string) (string, bool) {
	s := strings.TrimSpace(rel)
	if s == "" || strings.ContainsRune(s, '\x00') {
		return "", false
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.HasPrefix(s, "/") {
		return "", false
	}
	// Reject Windows drive-letter prefixes such as "C:/..." or "C:foo".
	if len(s) >= 2 && isASCIIAlpha(s[0]) && s[1] == ':' {
		return "", false
	}
	segs := strings.Split(s, "/")
	cleanSegs := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", false
		}
		cleanSegs = append(cleanSegs, seg)
	}
	if len(cleanSegs) == 0 {
		return "", false
	}
	return strings.Join(cleanSegs, "/"), true
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// confinePath verifies that target resides strictly inside baseDir both lexically
// and after resolving symlinks (for existing targets and existing ancestor dirs).
func confinePath(baseDir, target string) (resolved string, exists bool, ok bool) {
	baseAbs, err1 := filepath.Abs(baseDir)
	targetAbs, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return "", false, false
	}
	if !isPathWithin(baseAbs, targetAbs) || targetAbs == baseAbs {
		return "", false, false
	}

	baseReal := baseAbs
	if br, err := filepath.EvalSymlinks(baseAbs); err == nil {
		baseReal = br
	}

	// Check whether target exists (without following a symlink yet).
	if _, lerr := os.Lstat(targetAbs); lerr == nil {
		targetReal, err := filepath.EvalSymlinks(targetAbs)
		if err != nil {
			// Broken symlink or unreadable target: reject.
			return "", false, false
		}
		if !isPathWithin(baseReal, targetReal) || targetReal == baseReal {
			return "", false, false
		}
		if info, err := os.Stat(targetReal); err == nil && info.Mode().IsRegular() {
			return targetAbs, true, true
		}
		return targetAbs, false, true
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", false, false
	}

	// Target does not exist; still verify no existing ancestor directory symlinks outside baseReal.
	for cur := filepath.Dir(targetAbs); cur != baseAbs && cur != filepath.Dir(cur); cur = filepath.Dir(cur) {
		if _, err := os.Lstat(cur); err == nil {
			curReal, err := filepath.EvalSymlinks(cur)
			if err != nil || !isPathWithin(baseReal, curReal) {
				return "", false, false
			}
			break
		}
	}
	return targetAbs, false, true
}

func isPathWithin(baseDir, target string) bool {
	baseAbs, err1 := filepath.Abs(baseDir)
	targetAbs, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

func mapZoteroItemType(typeName string) string {
	switch strings.ToLower(strings.TrimSpace(typeName)) {
	case "journalarticle", "magazinearticle", "newspaperarticle", "article":
		return "article"
	case "conferencepaper", "conference", "inproceedings":
		return "conference"
	case "preprint":
		return "preprint"
	case "book":
		return "book"
	case "booksection", "encyclopediaarticle", "dictionaryentry", "chapter", "inbook", "incollection":
		return "chapter"
	case "thesis":
		return "thesis"
	case "report", "patent", "standard", "manuscript":
		return "report"
	default:
		return "other"
	}
}

// zoteroItemSubtype names the citation subtype of item types stored as "other".
func zoteroItemSubtype(typeName string) string {
	switch strings.ToLower(strings.TrimSpace(typeName)) {
	case "webpage", "blogpost", "forumpost":
		return cite.TypeWebpage.Subtype()
	case "dataset":
		return cite.TypeDataset.Subtype()
	case "computerprogram", "software":
		return cite.TypeSoftware.Subtype()
	}
	return ""
}

func mapZoteroCreatorRole(roleName string) string {
	switch strings.ToLower(strings.TrimSpace(roleName)) {
	case "editor", "serieseditor", "bookauthor":
		return "editor"
	case "translator":
		return "translator"
	default:
		return "author"
	}
}

func stringifyZoteroAnnotType(v any) string {
	switch tv := v.(type) {
	case int64:
		return strconv.FormatInt(tv, 10)
	case int:
		return strconv.Itoa(tv)
	case string:
		return strings.TrimSpace(tv)
	case []byte:
		return strings.TrimSpace(string(tv))
	default:
		return ""
	}
}

// mapZoteroAnnotType maps Zotero 7 itemAnnotations.type integers (1=highlight,
// 2=note, 3=image, 4=ink, 5=underline, 6=text) or string names to armari's
// annotation types (highlight, underline, note, image).
func mapZoteroAnnotType(raw string) (armariType, rawKind string) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "highlight":
		return "highlight", "highlight"
	case "2", "note":
		return "note", "note"
	case "3", "image":
		return "image", "image"
	case "4", "ink":
		return "image", "ink"
	case "5", "underline":
		return "underline", "underline"
	case "6", "text":
		return "note", "text"
	default:
		return "highlight", raw
	}
}

// parseZoteroDate parses Zotero's internal multipart date strings (such as
// "2023-05-12 2023-05-12", "2023-00-00 2023", "2023-06", or "May 2023")
// into a normalized ISO 8601 date string and 4-digit year pointer.
func parseZoteroDate(raw string) (string, *int) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	// Zotero stores multipart dates as "<parsed-iso> <user-string>"; inspect leading ISO first.
	firstToken := strings.Fields(s)[0]
	if m := zoteroISORe.FindStringSubmatch(firstToken); len(m) == 4 {
		yr, _ := strconv.Atoi(m[1])
		var yearPtr *int
		if yr > 0 {
			yearPtr = &yr
		}
		if m[2] == "" || m[2] == "00" {
			return m[1], yearPtr
		}
		if m[3] == "" || m[3] == "00" {
			return m[1] + "-" + m[2], yearPtr
		}
		return m[1] + "-" + m[2] + "-" + m[3], yearPtr
	}
	if m := zoteroYearRe.FindStringSubmatch(s); len(m) == 2 {
		yr, _ := strconv.Atoi(m[1])
		return m[1], &yr
	}
	return s, nil
}

func parseZoteroTimestamp(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e12 {
			return n
		}
		if n > 1e9 {
			return n * 1000
		}
		return n
	}
	layouts := []string{
		"2006-01-02 15:04:05",
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().UnixMilli()
		}
	}
	return 0
}

// parseZoteroExtra extracts structured Key: Value lines commonly stored in Zotero's
// Extra field (Better BibTeX Citation Key, arXiv ID, PMID, DOI) and returns any
// remaining unconsumed lines.
func parseZoteroExtra(extraText string) (citationKey, doi, arxivID, arxivVer, pmid, remainder string) {
	if strings.TrimSpace(extraText) == "" {
		return "", "", "", "", "", ""
	}
	var kept []string
	for _, rawLine := range strings.Split(strings.ReplaceAll(extraText, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			kept = append(kept, line)
			continue
		}
		k := strings.ToLower(strings.TrimSpace(line[:colon]))
		v := strings.TrimSpace(line[colon+1:])
		if v == "" {
			continue
		}
		switch k {
		case "citation key", "tex.citation-key", "citationkey":
			if citationKey == "" {
				citationKey = v
			}
		case "doi":
			if doi == "" {
				doi = v
			}
		case "arxiv":
			if arxivID == "" {
				if aid, ver, ok := ident.NormalizeArXiv(v); ok {
					arxivID = aid
					arxivVer = ver
				}
			}
		case "pmid", "pubmed id":
			if pmid == "" {
				pmid = strings.TrimSpace(v)
			}
		default:
			kept = append(kept, line)
		}
	}
	return citationKey, doi, arxivID, arxivVer, pmid, strings.Join(kept, "\n")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
