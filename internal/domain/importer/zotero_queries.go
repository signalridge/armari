package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

func listSQLiteTables(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type IN ('table','view')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[strings.ToLower(name)] = true
	}
	return out, rows.Err()
}

func loadAllowedZoteroLibraries(ctx context.Context, db *sql.DB, tables map[string]bool, opts ZoteroImportOptions) (map[int64]bool, error) {
	if opts.LibraryID > 0 {
		return map[int64]bool{opts.LibraryID: true}, nil
	}
	if opts.IncludeGroupLibraries || !tables["libraries"] {
		return nil, nil // nil means allow all libraries
	}
	rows, err := db.QueryContext(ctx, "SELECT libraryID FROM libraries WHERE type = 'user'")
	if err != nil {
		return nil, nil
	}
	defer rows.Close()
	allowed := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			allowed[id] = true
		}
	}
	if len(allowed) == 0 {
		return nil, nil
	}
	return allowed, nil
}

func loadIDNameMap(ctx context.Context, db *sql.DB, query string) (map[int64]string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]string)
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

func loadIDSet(ctx context.Context, db *sql.DB, query string) (map[int64]bool, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func loadZoteroTagColors(ctx context.Context, db *sql.DB, tables map[string]bool, allowedLibs map[int64]bool) map[string]string {
	colors := make(map[string]string)
	// Zotero 6 & 7 store tag colors in syncedSettings(setting, libraryID, value).
	if tables["syncedsettings"] {
		rows, err := db.QueryContext(ctx, "SELECT libraryID, value FROM syncedSettings WHERE setting = 'tagColors'")
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var libID sql.NullInt64
				var v sql.NullString
				if err := rows.Scan(&libID, &v); err != nil || !v.Valid {
					continue
				}
				if allowedLibs != nil && libID.Valid && !allowedLibs[libID.Int64] {
					continue
				}
				parseTagColorsJSON(v.String, colors)
			}
		}
	}
	if tables["settings"] {
		rows, err := db.QueryContext(ctx, "SELECT key, value FROM settings WHERE setting = 'tagColors'")
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var k, v sql.NullString
				if err := rows.Scan(&k, &v); err != nil || !v.Valid {
					continue
				}
				fallback := make(map[string]string)
				parseTagColorsJSON(v.String, fallback)
				for name, col := range fallback {
					if _, exists := colors[name]; !exists {
						colors[name] = col
					}
				}
			}
		}
	}
	if tables["tagcolors"] {
		rows, err := db.QueryContext(ctx, "SELECT name, color FROM tagColors")
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var name, color sql.NullString
				if err := rows.Scan(&name, &color); err == nil && strings.TrimSpace(name.String) != "" && strings.TrimSpace(color.String) != "" {
					key := strings.ToLower(strings.TrimSpace(name.String))
					if _, exists := colors[key]; !exists {
						colors[key] = strings.TrimSpace(color.String)
					}
				}
			}
		}
	}
	return colors
}

func parseTagColorsJSON(raw string, dst map[string]string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return
	}
	// Format 1 (Zotero 6/7 array): [{"name":"Important","color":"#ff6666"}, ...]
	var arr []struct {
		Name  string `json:"name"`
		Color string `json:"color"`
	}
	if err := json.Unmarshal([]byte(trimmed), &arr); err == nil && len(arr) > 0 {
		for _, entry := range arr {
			if n := strings.TrimSpace(entry.Name); n != "" && strings.TrimSpace(entry.Color) != "" {
				dst[strings.ToLower(n)] = strings.TrimSpace(entry.Color)
			}
		}
		return
	}
	// Format 2 (Zotero 7 map): {"Important":{"color":"#ff6666","position":0}}
	var objMap map[string]struct {
		Color string `json:"color"`
	}
	if err := json.Unmarshal([]byte(trimmed), &objMap); err == nil && len(objMap) > 0 {
		for name, entry := range objMap {
			if n := strings.TrimSpace(name); n != "" && strings.TrimSpace(entry.Color) != "" {
				dst[strings.ToLower(n)] = strings.TrimSpace(entry.Color)
			}
		}
		return
	}
	// Format 3 (flat map): {"Important":"#ff6666"}
	var flatMap map[string]string
	if err := json.Unmarshal([]byte(trimmed), &flatMap); err == nil {
		for name, color := range flatMap {
			if n := strings.TrimSpace(name); n != "" && strings.TrimSpace(color) != "" {
				dst[strings.ToLower(n)] = strings.TrimSpace(color)
			}
		}
	}
}

type rawZoteroCollection struct {
	id       int64
	name     string
	parentID sql.NullInt64
	libID    int64
	key      string
}

func loadZoteroCollections(
	ctx context.Context,
	db *sql.DB,
	tables map[string]bool,
	allowedLibs map[int64]bool,
) ([]ZoteroCollection, map[int64]ZoteroCollection, error) {
	if !tables["collections"] {
		return nil, map[int64]ZoteroCollection{}, nil
	}
	deletedCols := map[int64]bool{}
	if tables["deletedcollections"] {
		if m, err := loadIDSet(ctx, db, "SELECT collectionID FROM deletedCollections"); err == nil {
			deletedCols = m
		}
	}

	rows, err := db.QueryContext(ctx, "SELECT collectionID, collectionName, parentCollectionID, libraryID, key FROM collections ORDER BY collectionID ASC")
	if err != nil {
		return nil, nil, fmt.Errorf("importer: query collections: %w", err)
	}
	defer rows.Close()

	rawByID := make(map[int64]rawZoteroCollection)
	var orderedIDs []int64
	for rows.Next() {
		var c rawZoteroCollection
		var key sql.NullString
		var libID sql.NullInt64
		if err := rows.Scan(&c.id, &c.name, &c.parentID, &libID, &key); err != nil {
			return nil, nil, err
		}
		if deletedCols[c.id] {
			continue
		}
		c.libID = libID.Int64
		if allowedLibs != nil && !allowedLibs[c.libID] {
			continue
		}
		c.key = strings.TrimSpace(key.String)
		if c.key == "" {
			c.key = fmt.Sprintf("col-%d", c.id)
		}
		c.name = strings.TrimSpace(c.name)
		rawByID[c.id] = c
		orderedIDs = append(orderedIDs, c.id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	// Topological sort (parents before children). Collections whose parent or
	// ancestor was deleted, excluded by library filter, or missing are excluded
	// rather than resurrected as root collections.
	visited := make(map[int64]int, len(rawByID)) // 0=unvisited, 1=visiting, 2=alive, 3=excluded
	colByID := make(map[int64]ZoteroCollection, len(rawByID))
	result := make([]ZoteroCollection, 0, len(rawByID))

	var visit func(id int64) bool
	visit = func(id int64) bool {
		switch visited[id] {
		case 2:
			return true
		case 1, 3:
			return false
		}
		visited[id] = 1
		rc := rawByID[id]
		var parentKey, parentPath string
		if rc.parentID.Valid && rc.parentID.Int64 != 0 {
			if _, exists := rawByID[rc.parentID.Int64]; !exists {
				visited[id] = 3
				return false
			}
			if !visit(rc.parentID.Int64) {
				visited[id] = 3
				return false
			}
			if p, ok := colByID[rc.parentID.Int64]; ok {
				parentKey = p.Key
				parentPath = p.Path
			}
		}
		fullPath := rc.name
		if parentPath != "" {
			fullPath = parentPath + "/" + rc.name
		}
		zc := ZoteroCollection{
			ZoteroID:  rc.id,
			Key:       rc.key,
			ParentKey: parentKey,
			Name:      rc.name,
			Path:      fullPath,
		}
		visited[id] = 2
		colByID[id] = zc
		result = append(result, zc)
		return true
	}

	for _, id := range orderedIDs {
		visit(id)
	}
	return result, colByID, nil
}

type zoteroRawItem struct {
	itemID       int64
	itemTypeID   int64
	typeName     string
	key          string
	libraryID    int64
	dateAdded    int64
	dateModified int64
}

func loadZoteroItems(
	ctx context.Context,
	db *sql.DB,
	allowedLibs map[int64]bool,
	deletedIDs map[int64]bool,
	itemTypes map[int64]string,
) ([]zoteroRawItem, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT itemID, itemTypeID, dateAdded, dateModified, libraryID, key
		FROM items
		ORDER BY itemID ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("importer: query items: %w", err)
	}
	defer rows.Close()

	var out []zoteroRawItem
	for rows.Next() {
		var id, typeID int64
		var libID sql.NullInt64
		var dateAdded, dateModified, key sql.NullString
		if err := rows.Scan(&id, &typeID, &dateAdded, &dateModified, &libID, &key); err != nil {
			return nil, err
		}
		if deletedIDs[id] {
			continue
		}
		if allowedLibs != nil && !allowedLibs[libID.Int64] {
			continue
		}
		k := strings.TrimSpace(key.String)
		if k == "" {
			k = fmt.Sprintf("item-%d", id)
		}
		out = append(out, zoteroRawItem{
			itemID:       id,
			itemTypeID:   typeID,
			typeName:     itemTypes[typeID],
			key:          k,
			libraryID:    libID.Int64,
			dateAdded:    parseZoteroTimestamp(dateAdded.String),
			dateModified: parseZoteroTimestamp(dateModified.String),
		})
	}
	return out, rows.Err()
}

func loadZoteroItemData(ctx context.Context, db *sql.DB, fieldsMap map[int64]string) (map[int64]map[string]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT d.itemID, d.fieldID, v.value
		FROM itemData d
		JOIN itemDataValues v ON v.valueID = d.valueID
	`)
	if err != nil {
		return nil, fmt.Errorf("importer: query itemData: %w", err)
	}
	defer rows.Close()

	out := make(map[int64]map[string]string)
	for rows.Next() {
		var itemID, fieldID int64
		var val sql.NullString
		if err := rows.Scan(&itemID, &fieldID, &val); err != nil {
			return nil, err
		}
		fname := fieldsMap[fieldID]
		if fname == "" || !val.Valid {
			continue
		}
		m := out[itemID]
		if m == nil {
			m = make(map[string]string)
			out[itemID] = m
		}
		m[fname] = val.String
	}
	return out, rows.Err()
}

func loadZoteroCreators(
	ctx context.Context,
	db *sql.DB,
	tables map[string]bool,
	creatorTypes map[int64]string,
) (map[int64][]model.Creator, error) {
	if !tables["itemcreators"] || !tables["creators"] {
		return map[int64][]model.Creator{}, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT ic.itemID, ic.creatorTypeID, c.firstName, c.lastName, c.fieldMode
		FROM itemCreators ic
		JOIN creators c ON c.creatorID = ic.creatorID
		ORDER BY ic.itemID ASC, ic.orderIndex ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("importer: query itemCreators: %w", err)
	}
	defer rows.Close()

	out := make(map[int64][]model.Creator)
	for rows.Next() {
		var itemID, ctID int64
		var firstName, lastName sql.NullString
		var fieldMode sql.NullInt64
		if err := rows.Scan(&itemID, &ctID, &firstName, &lastName, &fieldMode); err != nil {
			return nil, err
		}
		role := mapZoteroCreatorRole(creatorTypes[ctID])
		fn := strings.TrimSpace(firstName.String)
		ln := strings.TrimSpace(lastName.String)
		if fn == "" && ln == "" {
			continue
		}
		var cr model.Creator
		if fieldMode.Int64 == 1 {
			lit := ln
			if lit == "" {
				lit = fn
			}
			cr = model.Creator{Literal: lit, Role: role}
		} else {
			cr = model.Creator{Family: ln, Given: fn, Role: role}
		}
		out[itemID] = append(out[itemID], cr)
	}
	return out, rows.Err()
}

func loadZoteroCollectionItems(
	ctx context.Context,
	db *sql.DB,
	tables map[string]bool,
	colByID map[int64]ZoteroCollection,
) (map[int64][]string, error) {
	if !tables["collectionitems"] {
		return map[int64][]string{}, nil
	}
	rows, err := db.QueryContext(ctx, "SELECT collectionID, itemID FROM collectionItems ORDER BY collectionID ASC, orderIndex ASC")
	if err != nil {
		return nil, fmt.Errorf("importer: query collectionItems: %w", err)
	}
	defer rows.Close()

	out := make(map[int64][]string)
	for rows.Next() {
		var colID, itemID int64
		if err := rows.Scan(&colID, &itemID); err != nil {
			return nil, err
		}
		if col, ok := colByID[colID]; ok {
			out[itemID] = append(out[itemID], col.Key)
		}
	}
	return out, rows.Err()
}

func loadZoteroItemTags(
	ctx context.Context,
	db *sql.DB,
	tables map[string]bool,
	tagColors map[string]string,
	allowedItemIDs map[int64]bool,
) (map[int64][]ZoteroTag, []ZoteroTag, error) {
	if !tables["itemtags"] || !tables["tags"] {
		return map[int64][]ZoteroTag{}, nil, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT it.itemID, t.name, it.type
		FROM itemTags it
		JOIN tags t ON t.tagID = it.tagID
		ORDER BY it.itemID ASC, t.name ASC
	`)
	if err != nil {
		return nil, nil, fmt.Errorf("importer: query itemTags: %w", err)
	}
	defer rows.Close()

	byItem := make(map[int64][]ZoteroTag)
	seenGlobal := make(map[string]ZoteroTag)
	for rows.Next() {
		var itemID int64
		var name sql.NullString
		var tagType sql.NullInt64
		if err := rows.Scan(&itemID, &name, &tagType); err != nil {
			return nil, nil, err
		}
		if allowedItemIDs != nil && !allowedItemIDs[itemID] {
			continue
		}
		n := strings.TrimSpace(name.String)
		if n == "" {
			continue
		}
		src := "user"
		if tagType.Int64 == 1 {
			src = "auto"
		}
		color := tagColors[strings.ToLower(n)]
		zt := ZoteroTag{Name: n, Color: color, Source: src}
		byItem[itemID] = append(byItem[itemID], zt)

		key := strings.ToLower(n)
		if prev, exists := seenGlobal[key]; !exists || (prev.Source == "auto" && src == "user") {
			seenGlobal[key] = zt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	allTags := make([]ZoteroTag, 0, len(seenGlobal))
	for _, t := range seenGlobal {
		allTags = append(allTags, t)
	}
	sort.Slice(allTags, func(i, j int) bool {
		return strings.ToLower(allTags[i].Name) < strings.ToLower(allTags[j].Name)
	})
	return byItem, allTags, nil
}

type zoteroNoteRecord struct {
	parentItemID int64
	hasParent    bool
	note         ZoteroNote
}

func loadZoteroNotes(
	ctx context.Context,
	db *sql.DB,
	deletedIDs map[int64]bool,
	itemMeta map[int64]zoteroRawItem,
) ([]zoteroNoteRecord, error) {
	rows, err := db.QueryContext(ctx, "SELECT itemID, parentItemID, note, title FROM itemNotes ORDER BY itemID ASC")
	if err != nil {
		return nil, fmt.Errorf("importer: query itemNotes: %w", err)
	}
	defer rows.Close()

	var out []zoteroNoteRecord
	for rows.Next() {
		var itemID int64
		var parentID sql.NullInt64
		var rawHTML, title sql.NullString
		if err := rows.Scan(&itemID, &parentID, &rawHTML, &title); err != nil {
			return nil, err
		}
		if deletedIDs[itemID] {
			continue
		}
		meta, ok := itemMeta[itemID]
		if !ok {
			continue
		}
		bodyMD := HTMLToMarkdown(rawHTML.String)
		if bodyMD == "" && strings.TrimSpace(title.String) == "" {
			continue
		}
		out = append(out, zoteroNoteRecord{
			parentItemID: parentID.Int64,
			hasParent:    parentID.Valid && parentID.Int64 > 0,
			note: ZoteroNote{
				ZoteroID:  itemID,
				ZoteroKey: meta.key,
				Title:     strings.TrimSpace(title.String),
				BodyMD:    bodyMD,
				RawHTML:   rawHTML.String,
				CreatedAt: meta.dateAdded,
				UpdatedAt: meta.dateModified,
			},
		})
	}
	return out, rows.Err()
}

type zoteroAttachmentRecord struct {
	parentItemID int64
	hasParent    bool
	att          ZoteroAttachment
}

func loadZoteroAttachments(
	ctx context.Context,
	db *sql.DB,
	deletedIDs map[int64]bool,
	itemMeta map[int64]zoteroRawItem,
	itemData map[int64]map[string]string,
	dataDir, linkedBaseDir string,
) ([]zoteroAttachmentRecord, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT itemID, parentItemID, linkMode, contentType, path
		FROM itemAttachments
		ORDER BY itemID ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("importer: query itemAttachments: %w", err)
	}
	defer rows.Close()

	var out []zoteroAttachmentRecord
	for rows.Next() {
		var itemID int64
		var parentID, linkMode sql.NullInt64
		var contentType, rawPath sql.NullString
		if err := rows.Scan(&itemID, &parentID, &linkMode, &contentType, &rawPath); err != nil {
			return nil, err
		}
		if deletedIDs[itemID] {
			continue
		}
		meta, ok := itemMeta[itemID]
		if !ok {
			continue
		}
		mode := int(linkMode.Int64)
		title := strings.TrimSpace(itemData[itemID]["title"])
		resolvedPath, armariMode, isPDF, exists := resolveZoteroAttachmentPath(
			dataDir, linkedBaseDir, meta.key, rawPath.String, contentType.String, mode,
		)
		out = append(out, zoteroAttachmentRecord{
			parentItemID: parentID.Int64,
			hasParent:    parentID.Valid && parentID.Int64 > 0,
			att: ZoteroAttachment{
				ZoteroID:     itemID,
				ZoteroKey:    meta.key,
				Title:        title,
				LinkMode:     armariMode,
				ZoteroMode:   mode,
				ContentType:  strings.TrimSpace(contentType.String),
				RawPath:      rawPath.String,
				ResolvedPath: resolvedPath,
				Exists:       exists,
				IsPDF:        isPDF,
			},
		})
	}
	return out, rows.Err()
}

type zoteroRawAnnotation struct {
	itemID       int64
	parentItemID int64
	key          string
	rawType      string
	authorName   string
	text         string
	comment      string
	color        string
	pageLabel    string
	sortIndex    string
	positionJSON string
	createdAt    int64
	updatedAt    int64
}

func loadZoteroAnnotations(
	ctx context.Context,
	db *sql.DB,
	deletedIDs map[int64]bool,
	itemMeta map[int64]zoteroRawItem,
) ([]zoteroRawAnnotation, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT itemID, parentItemID, type, authorName, text, comment, color, pageLabel, sortIndex, position
		FROM itemAnnotations
		ORDER BY parentItemID ASC, sortIndex ASC, itemID ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("importer: query itemAnnotations: %w", err)
	}
	defer rows.Close()

	var out []zoteroRawAnnotation
	for rows.Next() {
		var itemID, parentID int64
		var rawTypeAny any
		var author, text, comment, color, pageLabel, sortIndex, position sql.NullString
		if err := rows.Scan(&itemID, &parentID, &rawTypeAny, &author, &text, &comment, &color, &pageLabel, &sortIndex, &position); err != nil {
			return nil, err
		}
		if deletedIDs[itemID] {
			continue
		}
		meta, ok := itemMeta[itemID]
		if !ok {
			continue
		}
		out = append(out, zoteroRawAnnotation{
			itemID:       itemID,
			parentItemID: parentID,
			key:          meta.key,
			rawType:      stringifyZoteroAnnotType(rawTypeAny),
			authorName:   strings.TrimSpace(author.String),
			text:         strings.TrimSpace(text.String),
			comment:      strings.TrimSpace(comment.String),
			color:        strings.TrimSpace(color.String),
			pageLabel:    strings.TrimSpace(pageLabel.String),
			sortIndex:    strings.TrimSpace(sortIndex.String),
			positionJSON: strings.TrimSpace(position.String),
			createdAt:    meta.dateAdded,
			updatedAt:    meta.dateModified,
		})
	}
	return out, rows.Err()
}

// zoteroItemRef identifies a Zotero item across libraries.
type zoteroItemRef struct {
	libraryID int64
	key       string
}

// loadBetterBibTeXKeys reads the citation keys Better BibTeX keeps in
// better-bibtex.sqlite next to zotero.sqlite. A missing database is not an error.
func loadBetterBibTeXKeys(ctx context.Context, dataDir string) (map[zoteroItemRef]string, error) {
	path := filepath.Join(dataDir, "better-bibtex.sqlite")
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	db, cleanup, err := openZoteroSnapshot(ctx, path)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	tables, err := listSQLiteTables(ctx, db)
	if err != nil {
		return nil, err
	}
	if !tables["citationkey"] {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, "SELECT libraryID, itemKey, citationKey FROM citationkey WHERE citationKey <> ''")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make(map[zoteroItemRef]string)
	for rows.Next() {
		var ref zoteroItemRef
		var key string
		if err := rows.Scan(&ref.libraryID, &ref.key, &key); err != nil {
			return nil, err
		}
		keys[ref] = key
	}
	return keys, rows.Err()
}
