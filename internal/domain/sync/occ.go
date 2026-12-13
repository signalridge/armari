package sync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
)

// PaperVersionSig captures a paper's optimistic-concurrency version at Export
// time so Import only applies papers whose local DB state has not changed
// concurrently in-app during Sync (G3).
type PaperVersionSig struct {
	UpdatedAt        int64
	Revision         int64
	Private          bool
	DeletedAt        int64
	HasDeletedAt     bool
	ChildFingerprint string
}

// CapturePaperVersionSnapshot reads the current version signature for every
// paper in q (including private papers so concurrent inserts/privacy toggles
// are always caught by Import).
func CapturePaperVersionSnapshot(ctx context.Context, q SQLQuerier) (map[string]PaperVersionSig, error) {
	childFP, err := computePaperChildFingerprints(ctx, q, true)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT id, updated_at, revision, private, deleted_at FROM papers ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("query paper versions: %w", err)
	}
	defer rows.Close()

	out := make(map[string]PaperVersionSig, len(childFP))
	for rows.Next() {
		var id string
		var sig PaperVersionSig
		var priv int
		var delAt sql.NullInt64
		if err := rows.Scan(&id, &sig.UpdatedAt, &sig.Revision, &priv, &delAt); err != nil {
			return nil, err
		}
		sig.Private = priv != 0
		if delAt.Valid {
			sig.DeletedAt = delAt.Int64
			sig.HasDeletedAt = true
		}
		sig.ChildFingerprint = childFP[id]
		out[id] = sig
	}
	return out, rows.Err()
}

// verifyPaperVersionsMatch verifies that SQLite's current paper version
// snapshot (including private flags, revisions, deleted_at, and child
// fingerprints) still matches expected for every paper, with no concurrent
// inserts, updates, privacy toggles, or deletes (J1).
func verifyPaperVersionsMatch(ctx context.Context, q SQLQuerier, expected map[string]PaperVersionSig) (bool, error) {
	if expected == nil {
		return true, nil
	}
	cur, err := CapturePaperVersionSnapshot(ctx, q)
	if err != nil {
		return false, err
	}
	if len(cur) != len(expected) {
		return false, nil
	}
	for pid, expSig := range expected {
		curSig, ok := cur[pid]
		if !ok || curSig != expSig {
			return false, nil
		}
	}
	return true, nil
}

// VerifySyncSnapshotUnchanged verifies that neither per-paper versions/private
// flags nor global tables (collections, tags, smart filters, schemas, and
// memberships) changed in SQLite since expected was captured (J1/L1).
func VerifySyncSnapshotUnchanged(ctx context.Context, q SQLQuerier, expectedPapers map[string]PaperVersionSig, expectedGlobals string) (bool, error) {
	ok, err := verifyPaperVersionsMatch(ctx, q, expectedPapers)
	if err != nil || !ok {
		return ok, err
	}
	if expectedGlobals != "" {
		curGlobals, err := CaptureGlobalsFingerprint(ctx, q)
		if err != nil {
			return false, err
		}
		if curGlobals != expectedGlobals {
			return false, nil
		}
	}
	return true, nil
}

// CaptureGlobalsFingerprint computes a deterministic SHA-256 fingerprint over
// the four global sync tables (collections, tags, smart_filters,
// extraction_schemas) plus paper-to-collection and paper-to-tag memberships (L1).
func CaptureGlobalsFingerprint(ctx context.Context, q SQLQuerier) (string, error) {
	cBytes, tBytes, fBytes, sBytes, err := marshalGlobalsJSON(ctx, q)
	if err != nil {
		return "", err
	}
	return hashGlobalsAndMemberships(ctx, q, cBytes, tBytes, fBytes, sBytes)
}

func marshalGlobalsJSON(ctx context.Context, q SQLQuerier) (cBytes, tBytes, fBytes, sBytes []byte, err error) {
	collections, err := queryAllCollections(ctx, q)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("query collections: %w", err)
	}
	cBytes, err = MarshalDeterministicJSON(collections)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("marshal collections.json: %w", err)
	}
	tags, err := queryAllTags(ctx, q)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("query tags: %w", err)
	}
	tBytes, err = MarshalDeterministicJSON(tags)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("marshal tags.json: %w", err)
	}
	filters, err := queryAllSmartFilters(ctx, q)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("query smart_filters: %w", err)
	}
	fBytes, err = MarshalDeterministicJSON(filters)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("marshal smart-filters.json: %w", err)
	}
	schemas, err := queryAllExtractionSchemas(ctx, q)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("query extraction_schemas: %w", err)
	}
	sBytes, err = MarshalDeterministicJSON(schemas)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("marshal extraction-schemas.json: %w", err)
	}
	return cBytes, tBytes, fBytes, sBytes, nil
}

func hashGlobalsAndMemberships(ctx context.Context, q SQLQuerier, cBytes, tBytes, fBytes, sBytes []byte) (string, error) {
	h := sha256.New()
	writeSection := func(name string, data []byte) {
		_, _ = fmt.Fprintf(h, "%s:%d:", name, len(data))
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{'\n'})
	}
	writeSection("collections", cBytes)
	writeSection("tags", tBytes)
	writeSection("smart_filters", fBytes)
	writeSection("extraction_schemas", sBytes)

	cpRows, err := q.QueryContext(ctx, `
		SELECT collection_id, paper_id, COALESCE(origin, '')
		FROM collection_papers
		ORDER BY collection_id, paper_id, origin
	`)
	if err != nil {
		return "", fmt.Errorf("query collection_papers for globals fingerprint: %w", err)
	}
	_, _ = h.Write([]byte("collection_papers:\n"))
	for cpRows.Next() {
		var cid, pid, origin string
		if sErr := cpRows.Scan(&cid, &pid, &origin); sErr != nil {
			cpRows.Close()
			return "", sErr
		}
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\n", cid, pid, origin)
	}
	cpRows.Close()
	if err := cpRows.Err(); err != nil {
		return "", err
	}

	ptRows, err := q.QueryContext(ctx, `
		SELECT paper_id, tag_id, COALESCE(source, ''), COALESCE(origin, '')
		FROM paper_tags
		ORDER BY paper_id, tag_id, source, origin
	`)
	if err != nil {
		return "", fmt.Errorf("query paper_tags for globals fingerprint: %w", err)
	}
	_, _ = h.Write([]byte("paper_tags:\n"))
	for ptRows.Next() {
		var pid, tid, source, origin string
		if sErr := ptRows.Scan(&pid, &tid, &source, &origin); sErr != nil {
			ptRows.Close()
			return "", sErr
		}
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\n", pid, tid, source, origin)
	}
	ptRows.Close()
	if err := ptRows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
