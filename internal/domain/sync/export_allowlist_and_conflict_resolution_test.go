package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

// B4: Metadata-only sync export (and full sync export) must strip local
// absolute paths and attachment-derived first-page text from extra (allowlist).
func TestB4ExportFiltersExtraAllowlist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	paperID := newUUIDv7(t)
	now := time.Now().UTC().UnixMilli()
	extraMap := map[string]any{
		"arxiv_version": "v2",
		"dblp_key":      "conf/nips/Vaswani17",
		"keywords":      []string{"transformer"},
		"identify": map[string]any{
			"pdf_path":        "/Users/secretuser/Desktop/unpublished.pdf",
			"first_page_text": "Confidential First Page Draft Text That Must Not Leak",
			"filename":        "unpublished.pdf",
		},
		"local_parse_cache": "/Users/secretuser/Library/derived/doc.json",
	}
	extraBytes, err := json.Marshal(extraMap)
	if err != nil {
		t.Fatal(err)
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Public Metadata Title', '', '', '', 0, 0, 0, 'unread', ?, '{}', ?, ?)
		`, paperID, string(extraBytes), now, now)
		return err
	}); err != nil {
		t.Fatalf("insert paper: %v", err)
	}

	if _, err := Export(ctx, db.Writer(), ExportOptions{
		LibraryDir: libDir,
		SkipPDFs:   true,
		Full:       true,
	}); err != nil {
		t.Fatalf("Export: %v", err)
	}

	paperJSONPath := filepath.Join(libDir, filepath.FromSlash(PaperRelDir(paperID)), "paper.json")
	raw, err := os.ReadFile(paperJSONPath)
	if err != nil {
		t.Fatalf("ReadFile paper.json: %v", err)
	}
	content := string(raw)

	for _, forbidden := range []string{
		"/Users/secretuser",
		"Confidential First Page Draft Text",
		`"identify"`,
		`"local_parse_cache"`,
	} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("paper.json leaked %s:\n%s", forbidden, content)
		}
	}
	for _, kept := range []string{`"arxiv_version"`, `"dblp_key"`, `"keywords"`} {
		if !strings.Contains(content, kept) {
			t.Fatalf("paper.json dropped allowlisted extra key %s:\n%s", kept, content)
		}
	}
}

// The stale-attachment cleanup in the in-library export must keep crash-window
// pending files (`<final>.armari-pending`) while still removing real strays.
func TestExportStaleCleanupKeepsPendingFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()
	libDir := t.TempDir()

	paperID := newUUIDv7(t)
	now := time.Now().UTC().UnixMilli()
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Pending Keep', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now)
		return err
	}); err != nil {
		t.Fatalf("insert paper: %v", err)
	}

	opts := ExportOptions{LibraryDir: libDir, SkipPDFs: true, Full: true}
	if _, err := Export(ctx, db.Writer(), opts); err != nil {
		t.Fatalf("Export: %v", err)
	}
	paperDir := filepath.Join(libDir, filepath.FromSlash(PaperRelDir(paperID)))
	pending := filepath.Join(paperDir, "Final.pdf.armari-pending")
	stray := filepath.Join(paperDir, "stray.pdf")
	for _, p := range []string{pending, stray} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Export(ctx, db.Writer(), opts); err != nil {
		t.Fatalf("Export 2: %v", err)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("pending file removed: %v", err)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("stray file should be removed, stat err=%v", err)
	}
}

func TestResolveConflictDiscardedAnnotationRectsAndCreatorsOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	paperID := newUUIDv7(t)
	attID := newUUIDv7(t)
	annID := newUUIDv7(t)
	c1 := newUUIDv7(t)
	c2 := newUUIDv7(t)
	c3 := newUUIDv7(t)
	now := time.Now().UTC().UnixMilli()

	remoteID := newUUIDv7(t)
	var rectsConflictID, orderConflictID int64
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO remotes (id, kind, url, branch, created_at) VALUES (?, 'git', 'https://example.invalid/repo.git', 'main', ?)
		`, remoteID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Conflict Test', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		for i, cid := range []string{c1, c2, c3} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO creators (id, family, given) VALUES (?, ?, 'G')`, cid, "Fam"+string(rune('A'+i))); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', ?)`, paperID, cid, i); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', 'p.pdf', 'application/pdf', 'deadbeef', 10, ?, 'ok', ?)
		`, attID, paperID, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO annotations (id, attachment_id, type, page_index, rects, sort_index, created_at, updated_at)
			VALUES (?, ?, 'highlight', 0, '[[0.1,0.2,0.3,0.1]]', '00000:00000', ?, ?)
		`, annID, attID, now, now); err != nil {
			return err
		}
		res1, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'annotation', ?, 'rects', '[[0.1,0.2,0.3,0.1]]', '[[0.5,0.6,0.2,0.1]]', 'peer', ?)
		`, remoteID, annID, now)
		if err != nil {
			return err
		}
		rectsConflictID, _ = res1.LastInsertId()

		keptOrder, _ := json.Marshal([]string{"author:" + c1, "author:" + c2})
		discOrder, _ := json.Marshal([]string{"author:" + c2, "author:" + c1})
		res2, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'paper', ?, 'creators_order_author', ?, ?, 'peer', ?)
		`, remoteID, paperID, string(keptOrder), string(discOrder), now)
		if err != nil {
			return err
		}
		orderConflictID, _ = res2.LastInsertId()
		return nil
	}); err != nil {
		t.Fatalf("seed conflict test: %v", err)
	}

	eng, err := NewEngine(EngineOptions{DB: db, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.ResolveConflict(ctx, rectsConflictID, "discarded"); err != nil {
		t.Fatalf("ResolveConflict(annotation.rects, discarded): %v", err)
	}
	var gotRectsRaw string
	if err := db.Reader().QueryRowContext(ctx, `SELECT rects FROM annotations WHERE id = ?`, annID).Scan(&gotRectsRaw); err != nil {
		t.Fatal(err)
	}
	var gotRects []model.Rect
	if err := json.Unmarshal([]byte(gotRectsRaw), &gotRects); err != nil || len(gotRects) != 1 || gotRects[0][0] != 0.5 {
		t.Fatalf("annotations.rects = %q (err=%v), want [0][0]=0.5", gotRectsRaw, err)
	}

	if err := eng.ResolveConflict(ctx, orderConflictID, "discarded"); err != nil {
		t.Fatalf("ResolveConflict(creators_order_author, discarded): %v", err)
	}
	rows, err := db.Reader().QueryContext(ctx, `SELECT creator_id FROM paper_creators WHERE paper_id = ? AND role = 'author' ORDER BY position ASC`, paperID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var gotOrder []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		gotOrder = append(gotOrder, id)
	}
	wantOrder := []string{c2, c1, c3}
	if len(gotOrder) != len(wantOrder) || gotOrder[0] != wantOrder[0] || gotOrder[1] != wantOrder[1] || gotOrder[2] != wantOrder[2] {
		t.Fatalf("creators order = %v, want %v", gotOrder, wantOrder)
	}
}
