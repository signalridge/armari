package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

const (
	metaKeyPrivateRetainedCollections = "sync:private_retained_collections"
	metaKeyPrivateRetainedTags        = "sync:private_retained_tags"
)

func loadMetaStringSet(ctx context.Context, q SQLQuerier, key string) (map[string]bool, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(raw) == "" {
		return make(map[string]bool), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read meta %s: %w", key, err)
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil, fmt.Errorf("parse meta %s: %w", key, err)
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			out[id] = true
		}
	}
	return out, nil
}

func saveMetaStringSetTx(ctx context.Context, tx *sql.Tx, key string, set map[string]bool) error {
	if len(set) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, key); err != nil {
			return fmt.Errorf("delete meta %s: %w", key, err)
		}
		return nil
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		if id != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	b, err := MarshalDeterministicJSON(ids)
	if err != nil {
		return fmt.Errorf("marshal meta %s: %w", key, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, string(b)); err != nil {
		return fmt.Errorf("upsert meta %s: %w", key, err)
	}
	return nil
}

// filterPrivateRetainedCollections excludes collections retained solely for
// local private=1 papers when IncludePrivate=false, unless they (or a
// descendant) now hold a non-private paper or are an ancestor of a non-retained
// exported collection.
func filterPrivateRetainedCollections(ctx context.Context, q SQLQuerier, collections []SyncCollection) ([]SyncCollection, error) {
	retained, err := loadMetaStringSet(ctx, q, metaKeyPrivateRetainedCollections)
	if err != nil || len(retained) == 0 {
		return collections, err
	}
	rows, err := q.QueryContext(ctx, `
		SELECT DISTINCT cp.collection_id
		FROM collection_papers cp
		JOIN papers p ON p.id = cp.paper_id
		WHERE p.private = 0
	`)
	if err != nil {
		return nil, fmt.Errorf("query non-private paper collections: %w", err)
	}
	keep := make(map[string]bool, len(collections))
	for rows.Next() {
		var cid string
		if sErr := rows.Scan(&cid); sErr != nil {
			rows.Close()
			return nil, sErr
		}
		keep[cid] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	parentByID := make(map[string]string, len(collections))
	for _, c := range collections {
		parentByID[c.ID] = c.ParentID
		if !retained[c.ID] {
			keep[c.ID] = true
		}
	}
	seeds := make([]string, 0, len(keep))
	for cid := range keep {
		seeds = append(seeds, cid)
	}
	for _, cid := range seeds {
		cur := parentByID[cid]
		for cur != "" && !keep[cur] {
			keep[cur] = true
			cur = parentByID[cur]
		}
	}
	out := make([]SyncCollection, 0, len(collections))
	for _, c := range collections {
		if keep[c.ID] {
			out = append(out, c)
		}
	}
	return out, nil
}

// filterPrivateRetainedTags excludes tags retained solely for local private=1
// papers when IncludePrivate=false, unless they now hold at least one
// non-private paper.
func filterPrivateRetainedTags(ctx context.Context, q SQLQuerier, tags []SyncTag) ([]SyncTag, error) {
	retained, err := loadMetaStringSet(ctx, q, metaKeyPrivateRetainedTags)
	if err != nil || len(retained) == 0 {
		return tags, err
	}
	rows, err := q.QueryContext(ctx, `
		SELECT DISTINCT pt.tag_id
		FROM paper_tags pt
		JOIN papers p ON p.id = pt.paper_id
		WHERE p.private = 0
	`)
	if err != nil {
		return nil, fmt.Errorf("query non-private paper tags: %w", err)
	}
	hasNonPrivate := make(map[string]bool)
	for rows.Next() {
		var tid string
		if sErr := rows.Scan(&tid); sErr != nil {
			rows.Close()
			return nil, sErr
		}
		hasNonPrivate[tid] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]SyncTag, 0, len(tags))
	for _, t := range tags {
		if retained[t.ID] && !hasNonPrivate[t.ID] {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}

func importCollections(ctx context.Context, tx *sql.Tx, items []SyncCollection, includePrivate bool) error {
	desired := sliceToMap(items, func(c SyncCollection) string { return c.ID })
	existing, err := queryAllCollections(ctx, tx)
	if err != nil {
		return err
	}
	existingMap := sliceToMap(existing, func(c SyncCollection) string { return c.ID })

	// Insert/update in topological order (parents before children).
	ordered := topoSortCollections(items)
	for _, c := range ordered {
		if prev, ok := existingMap[c.ID]; ok && prev == c {
			continue
		}
		parentVal := sql.NullString{String: c.ParentID, Valid: c.ParentID != ""}
		if parentVal.Valid {
			if _, ok := desired[c.ParentID]; !ok {
				parentVal.Valid = false
			}
		}
		// Clear parent_id temporarily if existing rows might still point differently,
		// or insert root-first which always satisfies FK.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO collections (id, parent_id, name, position)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				parent_id = excluded.parent_id,
				name = excluded.name,
				position = excluded.position
		`, c.ID, parentVal, c.Name, c.Position); err != nil {
			return err
		}
	}

	// L1: Guard removed collections referenced (directly or via any descendant,
	// since collections.parent_id cascades) by local private=1 papers when
	// IncludePrivate=false, preserving private paper memberships while letting
	// remote deletion remove non-private memberships per §19.6.
	protectedByPrivate := make(map[string]bool)
	if !includePrivate {
		pRows, pErr := tx.QueryContext(ctx, `
			SELECT DISTINCT cp.collection_id
			FROM collection_papers cp
			JOIN papers p ON p.id = cp.paper_id
			WHERE p.private = 1
		`)
		if pErr != nil {
			return fmt.Errorf("query private paper collections: %w", pErr)
		}
		var direct []string
		for pRows.Next() {
			var cid string
			if sErr := pRows.Scan(&cid); sErr != nil {
				pRows.Close()
				return sErr
			}
			direct = append(direct, cid)
		}
		pRows.Close()
		if err := pRows.Err(); err != nil {
			return err
		}
		for _, cid := range direct {
			cur := cid
			for cur != "" && !protectedByPrivate[cur] {
				protectedByPrivate[cur] = true
				parent := ""
				if c, ok := existingMap[cur]; ok {
					parent = c.ParentID
				}
				cur = parent
			}
		}
	}

	// Delete removed collections (children before parents).
	retainedCols, err := loadMetaStringSet(ctx, tx, metaKeyPrivateRetainedCollections)
	if err != nil {
		return err
	}
	for id := range retainedCols {
		if _, exists := existingMap[id]; !exists {
			delete(retainedCols, id)
		}
	}
	for id := range desired {
		delete(retainedCols, id)
	}
	var toDelete []SyncCollection
	for _, c := range existing {
		if _, ok := desired[c.ID]; !ok {
			toDelete = append(toDelete, c)
		}
	}
	orderedDelete := topoSortCollections(toDelete)
	for i := len(orderedDelete) - 1; i >= 0; i-- {
		id := orderedDelete[i].ID
		if protectedByPrivate[id] {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM collection_papers
				WHERE collection_id = ?
				  AND paper_id IN (SELECT id FROM papers WHERE private = 0)
			`, id); err != nil {
				return err
			}
			retainedCols[id] = true
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM collections WHERE id = ?`, id); err != nil {
			return err
		}
		delete(retainedCols, id)
	}
	if err := saveMetaStringSetTx(ctx, tx, metaKeyPrivateRetainedCollections, retainedCols); err != nil {
		return err
	}
	return nil
}

func topoSortCollections(items []SyncCollection) []SyncCollection {
	byID := sliceToMap(items, func(c SyncCollection) string { return c.ID })
	visited := make(map[string]int, len(items)) // 0=unvisited, 1=visiting, 2=done
	var out []SyncCollection
	var visit func(id string)
	visit = func(id string) {
		if visited[id] != 0 {
			return
		}
		visited[id] = 1
		c, ok := byID[id]
		if !ok {
			return
		}
		if c.ParentID != "" && c.ParentID != id {
			if _, hasParent := byID[c.ParentID]; hasParent && visited[c.ParentID] != 1 {
				visit(c.ParentID)
			}
		}
		visited[id] = 2
		out = append(out, c)
	}
	for _, id := range SortedMapKeys(byID) {
		visit(id)
	}
	return out
}

func importTags(ctx context.Context, tx *sql.Tx, items []SyncTag, includePrivate bool) ([]string, []string, error) {
	desired := sliceToMap(items, func(t SyncTag) string { return t.ID })
	desiredByName := make(map[string]string, len(items))
	for _, t := range items {
		desiredByName[t.Name] = t.ID
	}
	existing, err := queryAllTags(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	existingMap := sliceToMap(existing, func(t SyncTag) string { return t.ID })

	retainedTags, err := loadMetaStringSet(ctx, tx, metaKeyPrivateRetainedTags)
	if err != nil {
		return nil, nil, err
	}
	for id := range retainedTags {
		if _, exists := existingMap[id]; !exists {
			delete(retainedTags, id)
		}
	}
	for id := range desired {
		delete(retainedTags, id)
	}

	// Delete tags removed in snapshot first (guarding private=1 papers ONLY when !includePrivate).
	// Record active papers losing paper_tags rows so Import refreshes their paper_fts even
	// when importOnePaper takes its bundlesEqual early return.
	keptPrivateRemoved := make(map[string]SyncTag)
	deletedTagPapers := make(map[string]bool)
	for _, id := range SortedMapKeys(existingMap) {
		if _, ok := desired[id]; !ok {
			qAffected := `
				SELECT DISTINCT pt.paper_id
				FROM paper_tags pt
				JOIN papers p ON p.id = pt.paper_id
				WHERE pt.tag_id = ? AND p.deleted_at IS NULL`
			if !includePrivate {
				qAffected += ` AND p.private = 0`
			}
			aRows, err := tx.QueryContext(ctx, qAffected, id)
			if err != nil {
				return nil, nil, err
			}
			for aRows.Next() {
				var pid string
				if err := aRows.Scan(&pid); err != nil {
					aRows.Close()
					return nil, nil, err
				}
				deletedTagPapers[pid] = true
			}
			aRows.Close()
			if err := aRows.Err(); err != nil {
				return nil, nil, err
			}

			if includePrivate {
				if _, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, id); err != nil {
					return nil, nil, err
				}
				delete(retainedTags, id)
				continue
			}
			res, err := tx.ExecContext(ctx, `
				DELETE FROM tags
				WHERE id = ?
				  AND NOT EXISTS (
					SELECT 1 FROM paper_tags pt
					JOIN papers p ON p.id = pt.paper_id
					WHERE pt.tag_id = tags.id AND p.private = 1
				  )
			`, id)
			if err != nil {
				return nil, nil, err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				keptPrivateRemoved[id] = existingMap[id]
				if _, err := tx.ExecContext(ctx, `
					DELETE FROM paper_tags
					WHERE tag_id = ?
					  AND paper_id IN (SELECT id FROM papers WHERE private = 0)
				`, id); err != nil {
					return nil, nil, err
				}
				retainedTags[id] = true
			} else {
				delete(retainedTags, id)
			}
		}
	}

	// Phase 1: park existing tag names that are being renamed or collide with a
	// desired tag name so sequential/swapped renames (e.g. t2: a->b, t1: c->a)
	// never trip UNIQUE(tags.name).
	var migratePrivateTags []struct {
		oldID string
		newID string
	}
	for _, id := range SortedMapKeys(existingMap) {
		prev := existingMap[id]
		if target, ok := desired[id]; ok {
			if prev.Name != target.Name {
				if _, err := tx.ExecContext(ctx, `UPDATE tags SET name = ? WHERE id = ?`, "__sync_tag_pending_"+id, id); err != nil {
					return nil, nil, err
				}
			}
			continue
		}
		if _, kept := keptPrivateRemoved[id]; kept {
			if newID, collides := desiredByName[prev.Name]; collides {
				if _, err := tx.ExecContext(ctx, `UPDATE tags SET name = ? WHERE id = ?`, "__sync_tag_pending_"+id, id); err != nil {
					return nil, nil, err
				}
				migratePrivateTags = append(migratePrivateTags, struct {
					oldID string
					newID string
				}{oldID: id, newID: newID})
			}
		}
	}

	// Phase 2: upsert all desired tags with their final names and colors.
	var renamedTagIDs []string
	for _, t := range items {
		prev, existed := existingMap[t.ID]
		if existed && prev == t {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tags (id, name, color)
			VALUES (?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				name = excluded.name,
				color = excluded.color
		`, t.ID, t.Name, NullIfEmpty(t.Color)); err != nil {
			return nil, nil, err
		}
		if existed && prev.Name != t.Name {
			renamedTagIDs = append(renamedTagIDs, t.ID)
		}
	}

	// Re-point private papers that referenced a deleted tag whose name was reused
	// by a desired tag, then drop the parked old tag row.
	for _, m := range migratePrivateTags {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO paper_tags (paper_id, tag_id, source, origin)
			SELECT paper_id, ?, source, origin FROM paper_tags WHERE tag_id = ?
		`, m.newID, m.oldID); err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM paper_tags WHERE tag_id = ?`, m.oldID); err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, m.oldID); err != nil {
			return nil, nil, err
		}
		delete(retainedTags, m.oldID)
	}

	if err := saveMetaStringSetTx(ctx, tx, metaKeyPrivateRetainedTags, retainedTags); err != nil {
		return nil, nil, err
	}

	return renamedTagIDs, SortedMapKeys(deletedTagPapers), nil
}

func refreshFTSForRenamedTagsTx(ctx context.Context, tx *sql.Tx, tagIDs []string, alreadyRefreshed map[string]bool) error {
	if len(tagIDs) == 0 {
		return nil
	}
	placeholders := make([]string, len(tagIDs))
	args := make([]any, len(tagIDs))
	for i, id := range tagIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT DISTINCT pt.paper_id
		FROM paper_tags pt
		JOIN papers p ON p.id = pt.paper_id
		WHERE p.deleted_at IS NULL AND pt.tag_id IN (%s)
	`, strings.Join(placeholders, ",")), args...)
	if err != nil {
		return err
	}
	var paperIDs []string
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			rows.Close()
			return err
		}
		if !alreadyRefreshed[pid] {
			paperIDs = append(paperIDs, pid)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, pid := range paperIDs {
		if err := RefreshPaperFTSTx(ctx, tx, pid); err != nil {
			return err
		}
	}
	return nil
}

func importSmartFilters(ctx context.Context, tx *sql.Tx, items []SyncSmartFilter) error {
	desired := sliceToMap(items, func(f SyncSmartFilter) string { return f.ID })
	existingList, err := queryAllSmartFilters(ctx, tx)
	if err != nil {
		return err
	}
	existing := sliceToMap(existingList, func(f SyncSmartFilter) string { return f.ID })

	ordered := topoSortSmartFilters(items)
	for _, f := range ordered {
		if prev, ok := existing[f.ID]; ok && prev == f {
			continue
		}
		parentVal := sql.NullString{String: f.ParentID, Valid: f.ParentID != "" && f.ParentID != f.ID}
		if parentVal.Valid {
			if _, ok := desired[f.ParentID]; !ok {
				parentVal.Valid = false
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO smart_filters (id, parent_id, name, query) VALUES (?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				parent_id = excluded.parent_id,
				name = excluded.name,
				query = excluded.query
		`, f.ID, parentVal, f.Name, f.Query); err != nil {
			return err
		}
	}
	for _, id := range SortedMapKeys(existing) {
		if _, ok := desired[id]; !ok {
			if _, err := tx.ExecContext(ctx, `DELETE FROM smart_filters WHERE id = ?`, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func topoSortSmartFilters(items []SyncSmartFilter) []SyncSmartFilter {
	byID := sliceToMap(items, func(f SyncSmartFilter) string { return f.ID })
	visited := make(map[string]int, len(items))
	var out []SyncSmartFilter
	var visit func(id string)
	visit = func(id string) {
		if visited[id] != 0 {
			return
		}
		visited[id] = 1
		f, ok := byID[id]
		if !ok {
			return
		}
		if f.ParentID != "" && f.ParentID != id {
			if _, hasParent := byID[f.ParentID]; hasParent && visited[f.ParentID] != 1 {
				visit(f.ParentID)
			}
		}
		visited[id] = 2
		out = append(out, f)
	}
	for _, id := range SortedMapKeys(byID) {
		visit(id)
	}
	return out
}

func importExtractionSchemas(ctx context.Context, tx *sql.Tx, items []SyncExtractionSchema) error {
	desired := sliceToMap(items, func(s SyncExtractionSchema) string { return s.ID })
	existingList, err := queryAllExtractionSchemas(ctx, tx)
	if err != nil {
		return err
	}
	existing := sliceToMap(existingList, func(s SyncExtractionSchema) string { return s.ID })

	for _, s := range items {
		if prev, ok := existing[s.ID]; ok && prev == s {
			continue
		}
		b := 0
		if s.Builtin {
			b = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO extraction_schemas (id, name, version, json_schema, instructions, builtin)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				name = excluded.name,
				version = excluded.version,
				json_schema = excluded.json_schema,
				instructions = excluded.instructions,
				builtin = excluded.builtin
		`, s.ID, s.Name, s.Version, s.JSONSchema, s.Instructions, b); err != nil {
			return err
		}
	}
	for _, id := range SortedMapKeys(existing) {
		if _, ok := desired[id]; !ok {
			if _, err := tx.ExecContext(ctx, `DELETE FROM extraction_schemas WHERE id = ?`, id); err != nil {
				return err
			}
		}
	}
	return nil
}
