package sync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

func exportFingerprintPath(opts ExportOptions) string {
	if opts.StateDir != "" {
		return filepath.Join(opts.StateDir, "export-fingerprints.json")
	}
	return filepath.Join(opts.LibraryDir, "derived", "sync-export-fingerprints.json")
}

func loadExportFingerprints(fpPath string) map[string]string {
	raw, err := os.ReadFile(fpPath)
	if err != nil {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func saveExportFingerprints(fpPath string, m map[string]string) error {
	if m == nil {
		m = map[string]string{}
	}
	data, err := MarshalDeterministicJSON(m)
	if err != nil {
		return err
	}
	_, err = writeFileIfChanged(fpPath, data)
	return err
}

// computePaperChildFingerprints computes a per-paper SHA-256 digest over all
// synced child tables (attachments, annotations, notes, extraction_edits,
// paper_tags, collection_papers, paper_creators) in 7 sequential queries so
// incremental Export catches child deletions, attachment edits, and non-paper
// conflict resolutions even when papers.updated_at was not bumped (#4).
func computePaperChildFingerprints(ctx context.Context, db SQLQuerier, includePrivate bool) (map[string]string, error) {
	privacyClause := "1=1"
	if !includePrivate {
		privacyClause = "private = 0"
	}
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT id FROM papers WHERE %s ORDER BY id`, privacyClause))
	if err != nil {
		return nil, err
	}
	hashers := make(map[string]hash.Hash)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		hashers[id] = sha256.New()
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	writeFields := func(pid, tag string, parts ...string) {
		h, ok := hashers[pid]
		if !ok {
			return
		}
		_, _ = io.WriteString(h, tag)
		for _, p := range parts {
			_, _ = io.WriteString(h, "\x00")
			_, _ = io.WriteString(h, p)
		}
		_, _ = io.WriteString(h, "\n")
	}

	// 1. attachments
	if r, err := db.QueryContext(ctx, `
		SELECT paper_id, id, role, link_mode, path, content_type, sha256, size,
		       COALESCE(page_count, ''), COALESCE(has_text_layer, ''), added_at
		FROM attachments ORDER BY paper_id, id
	`); err != nil {
		return nil, err
	} else {
		for r.Next() {
			var pid, id, role, lm, pth, ct, sha, pc, ht string
			var sz, added int64
			if err := r.Scan(&pid, &id, &role, &lm, &pth, &ct, &sha, &sz, &pc, &ht, &added); err != nil {
				r.Close()
				return nil, err
			}
			writeFields(pid, "att", id, role, lm, pth, ct, sha, strconv.FormatInt(sz, 10), pc, ht, strconv.FormatInt(added, 10))
		}
		r.Close()
		if err := r.Err(); err != nil {
			return nil, err
		}
	}

	// 2. annotations
	if r, err := db.QueryContext(ctx, `
		SELECT a.paper_id, an.id, an.attachment_id, an.type, COALESCE(an.text, ''),
		       COALESCE(an.comment, ''), COALESCE(an.color, ''), an.page_index,
		       COALESCE(an.page_label, ''), an.rects, an.sort_index, an.updated_at
		FROM annotations an
		JOIN attachments a ON a.id = an.attachment_id
		ORDER BY a.paper_id, an.id
	`); err != nil {
		return nil, err
	} else {
		for r.Next() {
			var pid, id, attID, typ, txt, cmt, col, pl, rects, si string
			var pi int
			var upd int64
			if err := r.Scan(&pid, &id, &attID, &typ, &txt, &cmt, &col, &pi, &pl, &rects, &si, &upd); err != nil {
				r.Close()
				return nil, err
			}
			writeFields(pid, "ann", id, attID, typ, txt, cmt, col, strconv.Itoa(pi), pl, rects, si, strconv.FormatInt(upd, 10))
		}
		r.Close()
		if err := r.Err(); err != nil {
			return nil, err
		}
	}

	// 3. notes
	if r, err := db.QueryContext(ctx, `
		SELECT paper_id, id, body_md, origin, updated_at
		FROM notes ORDER BY paper_id, id
	`); err != nil {
		return nil, err
	} else {
		for r.Next() {
			var pid, id, body, orig string
			var upd int64
			if err := r.Scan(&pid, &id, &body, &orig, &upd); err != nil {
				r.Close()
				return nil, err
			}
			writeFields(pid, "note", id, body, orig, strconv.FormatInt(upd, 10))
		}
		r.Close()
		if err := r.Err(); err != nil {
			return nil, err
		}
	}

	// 4. extraction_edits
	if r, err := db.QueryContext(ctx, `
		SELECT paper_id, schema_id, path, op, COALESCE(value, ''), schema_version,
		       COALESCE(locator, ''), updated_at
		FROM extraction_edits ORDER BY paper_id, schema_id, path
	`); err != nil {
		return nil, err
	} else {
		for r.Next() {
			var pid, sid, fp, op, val, loc string
			var sv int
			var upd int64
			if err := r.Scan(&pid, &sid, &fp, &op, &val, &sv, &loc, &upd); err != nil {
				r.Close()
				return nil, err
			}
			writeFields(pid, "ee", sid, fp, op, val, strconv.Itoa(sv), loc, strconv.FormatInt(upd, 10))
		}
		r.Close()
		if err := r.Err(); err != nil {
			return nil, err
		}
	}

	// 5. paper_tags
	if r, err := db.QueryContext(ctx, `
		SELECT paper_id, tag_id, source, origin
		FROM paper_tags ORDER BY paper_id, tag_id
	`); err != nil {
		return nil, err
	} else {
		for r.Next() {
			var pid, tid, src, orig string
			if err := r.Scan(&pid, &tid, &src, &orig); err != nil {
				r.Close()
				return nil, err
			}
			writeFields(pid, "tag", tid, src, orig)
		}
		r.Close()
		if err := r.Err(); err != nil {
			return nil, err
		}
	}

	// 6. collection_papers
	if r, err := db.QueryContext(ctx, `
		SELECT paper_id, collection_id, origin
		FROM collection_papers ORDER BY paper_id, collection_id
	`); err != nil {
		return nil, err
	} else {
		for r.Next() {
			var pid, cid, orig string
			if err := r.Scan(&pid, &cid, &orig); err != nil {
				r.Close()
				return nil, err
			}
			writeFields(pid, "col", cid, orig)
		}
		r.Close()
		if err := r.Err(); err != nil {
			return nil, err
		}
	}

	// 7. paper_creators + creators
	if r, err := db.QueryContext(ctx, `
		SELECT pc.paper_id, pc.creator_id, pc.role, pc.position,
		       c.family, c.given, COALESCE(c.literal, ''), COALESCE(c.orcid, '')
		FROM paper_creators pc
		JOIN creators c ON c.id = pc.creator_id
		ORDER BY pc.paper_id, pc.role, pc.position, pc.creator_id
	`); err != nil {
		return nil, err
	} else {
		for r.Next() {
			var pid, cid, role, fam, giv, lit, orcid string
			var pos int
			if err := r.Scan(&pid, &cid, &role, &pos, &fam, &giv, &lit, &orcid); err != nil {
				r.Close()
				return nil, err
			}
			writeFields(pid, "cr", cid, role, strconv.Itoa(pos), fam, giv, lit, orcid)
		}
		r.Close()
		if err := r.Err(); err != nil {
			return nil, err
		}
	}

	out := make(map[string]string, len(hashers))
	for pid, h := range hashers {
		out[pid] = hex.EncodeToString(h.Sum(nil))
	}
	return out, nil
}

func selectPapersForExport(ctx context.Context, db *sql.DB, opts ExportOptions) ([]string, int, map[string]string, error) {
	var skippedPrivate int
	if !opts.IncludePrivate {
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM papers WHERE private = 1`).Scan(&skippedPrivate); err != nil {
			return nil, 0, nil, fmt.Errorf("count private papers: %w", err)
		}
	}

	curFingerprints, err := computePaperChildFingerprints(ctx, db, opts.IncludePrivate)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("compute paper child fingerprints: %w", err)
	}

	privacyClause := "1=1"
	if !opts.IncludePrivate {
		privacyClause = "p.private = 0"
	}

	if opts.Full || opts.SinceUpdatedAt <= 0 {
		ids := SortedMapKeys(curFingerprints)
		return ids, skippedPrivate, curFingerprints, nil
	}

	since := opts.SinceUpdatedAt
	linkedConvertClause := ""
	if opts.ConvertLinkedToManaged {
		linkedConvertClause = `
			OR EXISTS (SELECT 1 FROM attachments a WHERE a.paper_id = p.id AND a.link_mode = 'linked')`
	}
	query := fmt.Sprintf(`
		SELECT p.id FROM papers p
		WHERE %s AND (
			p.updated_at >= ?
			OR EXISTS (SELECT 1 FROM notes n WHERE n.paper_id = p.id AND n.updated_at >= ?)
			OR EXISTS (
				SELECT 1 FROM annotations an
				JOIN attachments a ON a.id = an.attachment_id
				WHERE a.paper_id = p.id AND an.updated_at >= ?
			)
			OR EXISTS (SELECT 1 FROM extraction_edits ee WHERE ee.paper_id = p.id AND ee.updated_at >= ?)
			OR EXISTS (SELECT 1 FROM attachments a WHERE a.paper_id = p.id AND a.added_at >= ?)%s
		)
		ORDER BY p.id
	`, privacyClause, linkedConvertClause)
	rows, err := db.QueryContext(ctx, query, since, since, since, since, since)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("select papers for export: %w", err)
	}
	defer rows.Close()

	selected := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, 0, nil, err
		}
		selected[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, nil, err
	}

	prevFingerprints := loadExportFingerprints(exportFingerprintPath(opts))
	for pid, curFP := range curFingerprints {
		if _, already := selected[pid]; already {
			continue
		}
		if prevFP, ok := prevFingerprints[pid]; !ok || prevFP != curFP {
			selected[pid] = struct{}{}
			continue
		}
		paperJSON := filepath.Join(opts.LibraryDir, filepath.FromSlash(PaperRelDir(pid)), "paper.json")
		if _, err := os.Stat(paperJSON); err != nil {
			selected[pid] = struct{}{}
		}
	}

	return SortedMapKeys(selected), skippedPrivate, curFingerprints, nil
}
