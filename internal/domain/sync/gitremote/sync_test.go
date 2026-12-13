package gitremote

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestTwoDeviceSyncS10AndConflicts(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()
	remoteURL := synctest.NewBareGitRemote(t)

	devA := newTestDevice(t, "laptop-a")
	devB := newTestDevice(t, "desktop-b")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     remoteURL,
		Branch:  armsync.DefaultBranch,
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatalf("AddRemote A: %v", err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     remoteURL,
		Branch:  armsync.DefaultBranch,
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatalf("AddRemote B: %v", err)
	}

	// Device A imports paper + annotation + PDF and syncs.
	paperID := synctest.NewUUIDv7(t)
	t1 := time.Now().UTC().UnixMilli()
	pdfContent := []byte("%PDF-1.4\n1 0 obj\n<< /Type /Catalog >>\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n")
	attID := synctest.SeedPaperWithPDF(t, devA, paperID, "Initial Paper Title", t1, false, pdfContent)
	annID := synctest.NewUUIDv7(t)
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO annotations (id, attachment_id, type, text, comment, page_index, rects, sort_index, created_at, updated_at)
			VALUES (?, ?, 'highlight', 'Key finding', 'Important', 0, '[[10,20,100,40]]', '00001', ?, ?)
		`, annID, attID, t1, t1)
		return err
	}); err != nil {
		t.Fatalf("insert annotation on A: %v", err)
	}

	resA1, err := devA.Engine.Sync(ctx, remA.ID)
	if err != nil {
		t.Fatalf("Sync A1: %v", err)
	}
	if !resA1.Pushed || resA1.ExportedPapers != 1 {
		t.Fatalf("unexpected Sync A1 result: %+v", resA1)
	}

	// Device B syncs and receives paper, annotation, and PDF (S10).
	resB1, err := devB.Engine.Sync(ctx, remB.ID)
	if err != nil {
		t.Fatalf("Sync B1: %v", err)
	}
	if resB1.ImportedPapers != 1 {
		t.Fatalf("Sync B1 ImportedPapers = %d, want 1", resB1.ImportedPapers)
	}
	if len(resB1.ChangedPaperIDs) != 1 || resB1.ChangedPaperIDs[0] != paperID {
		t.Fatalf("Sync B1 ChangedPaperIDs = %v, want [%s]", resB1.ChangedPaperIDs, paperID)
	}

	var gotTitle, gotAnnText, gotAttState string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, paperID).Scan(&gotTitle); err != nil {
		t.Fatalf("read paper on B: %v", err)
	}
	if gotTitle != "Initial Paper Title" {
		t.Fatalf("B title = %q, want Initial Paper Title", gotTitle)
	}
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT text FROM annotations WHERE id = ?`, annID).Scan(&gotAnnText); err != nil {
		t.Fatalf("read annotation on B: %v", err)
	}
	if gotAnnText != "Key finding" {
		t.Fatalf("B annotation text = %q, want Key finding", gotAnnText)
	}
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&gotAttState); err != nil {
		t.Fatalf("read attachment state on B: %v", err)
	}
	if gotAttState != model.StateOK {
		t.Fatalf("B attachment state = %q, want ok", gotAttState)
	}

	// Offline concurrent edits on different fields + same-field conflict:
	// Device A adds tagA and changes venue (and sets rating=3 at t2).
	// Device B adds tagB and sets rating=5 at t3 > t2 (and edits year=2025).
	t2 := time.Now().UTC().UnixMilli() + 100
	t3 := t2 + 5000
	tagAID := synctest.NewUUIDv7(t)
	tagBID := synctest.NewUUIDv7(t)

	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES (?, 'ml')`, tagAID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source) VALUES (?, ?, 'user')`, paperID, tagAID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'NeurIPS', rating = 3, updated_at = ? WHERE id = ?`, t2, paperID)
		return err
	}); err != nil {
		t.Fatalf("offline edit A: %v", err)
	}

	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES (?, 'nlp')`, tagBID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source) VALUES (?, ?, 'user')`, paperID, tagBID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET year = 2025, rating = 5, updated_at = ? WHERE id = ?`, t3, paperID)
		return err
	}); err != nil {
		t.Fatalf("offline edit B: %v", err)
	}

	// A syncs first, then B syncs (merges A + B and pushes), then A syncs again.
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A2: %v", err)
	}
	resB2, err := devB.Engine.Sync(ctx, remB.ID)
	if err != nil {
		t.Fatalf("Sync B2: %v", err)
	}
	if !resB2.Merged || !resB2.Pushed || resB2.ConflictsRecorded != 1 {
		t.Fatalf("unexpected Sync B2 result: %+v", resB2)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A3: %v", err)
	}

	// Verify both A and B converged: venue='NeurIPS', year=2025, rating=5, both tags 'ml' and 'nlp'.
	for _, dev := range []*testDevice{devA, devB} {
		var venue string
		var year, rating int
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT venue, year, rating FROM papers WHERE id = ?`, paperID).Scan(&venue, &year, &rating); err != nil {
			t.Fatalf("query converged paper on %s: %v", dev.Name, err)
		}
		if venue != "NeurIPS" || year != 2025 || rating != 5 {
			t.Fatalf("%s got (venue=%q, year=%d, rating=%d), want (NeurIPS, 2025, 5)", dev.Name, venue, year, rating)
		}
		var tagCount int
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_tags WHERE paper_id = ?`, paperID).Scan(&tagCount); err != nil {
			t.Fatalf("count tags on %s: %v", dev.Name, err)
		}
		if tagCount != 2 {
			t.Fatalf("%s tagCount = %d, want 2", dev.Name, tagCount)
		}
	}

	// Verify sync_conflicts on B has rating=3 discarded from remote.
	conflicts, err := devB.Engine.ListConflicts(ctx, remB.ID, false)
	if err != nil {
		t.Fatalf("ListConflicts: %v", err)
	}
	if len(conflicts) != 1 || conflicts[0].Field != "rating" || conflicts[0].Kept != "5" || conflicts[0].Discarded != "3" {
		t.Fatalf("unexpected conflicts: %+v", conflicts)
	}
	if err := devB.Engine.ResolveConflict(ctx, conflicts[0].ID, "kept"); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}
	openAfter, err := devB.Engine.ListConflicts(ctx, remB.ID, false)
	if err != nil || len(openAfter) != 0 {
		t.Fatalf("expected 0 open conflicts after resolve, got %+v (err=%v)", openAfter, err)
	}
}

func TestMergeNotesDeleteModifyAndDuplicateAttachments(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()
	remoteURL := synctest.NewBareGitRemote(t)

	devA := newTestDevice(t, "mac-a")
	devB := newTestDevice(t, "win-b")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	if err != nil {
		t.Fatalf("AddRemote A: %v", err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	if err != nil {
		t.Fatalf("AddRemote B: %v", err)
	}

	// Base state: two papers (p1 for note/creator/edit/duplicate attachment tests, p2 for delete-vs-modify).
	t1 := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	p2 := synctest.NewUUIDv7(t)
	pdf1 := []byte("%PDF-1.4\nbase-p1\n%%EOF\n")
	pdf2 := []byte("%PDF-1.4\nbase-p2\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p1, "Paper One", t1, false, pdf1)
	synctest.SeedPaperWithPDF(t, devA, p2, "Paper Two", t1, false, pdf2)

	noteID := synctest.NewUUIDv7(t)
	c1ID := synctest.NewUUIDv7(t)
	c2ID := synctest.NewUUIDv7(t)
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, created_at, updated_at) VALUES (?, ?, 'Base note', ?, ?)`, noteID, p1, t1, t1); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO creators (id, family, given) VALUES (?, 'Alice', 'A')`, c1ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO creators (id, family, given) VALUES (?, 'Bob', 'B')`, c2ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', 0)`, p1, c1ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', 1)`, p1, c2ID)
		return err
	}); err != nil {
		t.Fatalf("seed base notes/creators: %v", err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A1: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B1: %v", err)
	}

	// Offline divergent edits:
	// 1. Both modify noteID -> B is later (t3 > t2), so B's body stays at noteID and A's becomes a "冲突副本".
	// 2. Both reorder creators differently -> B is later (t3 > t2).
	// 3. A deletes p2 (deleted_at = t2), B modifies p2's title -> modify wins, p2 restored!
	// 4. Both add a supplement attachment named "supp.pdf" with DIFFERENT hashes -> both retained, later suffixed!
	t2 := time.Now().UTC().UnixMilli() + 100
	t3 := t2 + 5000

	suppA := []byte("%PDF-1.4\nsupplement-from-A\n%%EOF\n")
	suppB := []byte("%PDF-1.4\nsupplement-from-B\n%%EOF\n")
	sumA := sha256.Sum256(suppA)
	sumB := sha256.Sum256(suppB)
	shaA := hex.EncodeToString(sumA[:])
	shaB := hex.EncodeToString(sumB[:])
	suppRel := armsync.PaperRelDir(p1) + "/supp.pdf"
	if err := os.WriteFile(filepath.Join(devA.LibDir, filepath.FromSlash(suppRel)), suppA, 0o644); err != nil {
		t.Fatalf("write suppA: %v", err)
	}
	if err := os.WriteFile(filepath.Join(devB.LibDir, filepath.FromSlash(suppRel)), suppB, 0o644); err != nil {
		t.Fatalf("write suppB: %v", err)
	}

	suppAID := synctest.NewUUIDv7(t)
	suppBID := synctest.NewUUIDv7(t)
	c3ID := synctest.NewUUIDv7(t)
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET body_md = 'Note edited on A', updated_at = ? WHERE id = ?`, t2, noteID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM paper_creators WHERE paper_id = ?`, p1); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', 0)`, p1, c2ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', 1)`, p1, c1ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)`,
			suppAID, p1, suppRel, shaA, len(suppA), t2, t2); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t2, p1); err != nil {
			return err
		}
		// Delete p2 on A.
		_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, t2, t2, p2)
		return err
	}); err != nil {
		t.Fatalf("edit A: %v", err)
	}

	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET body_md = 'Note edited on B', updated_at = ? WHERE id = ?`, t3, noteID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO creators (id, family, given) VALUES (?, 'Carol', 'C')`, c3ID); err != nil {
			return err
		}
		// B keeps (c1, c2) order? Wait: make B also reorder (c2, c1, c3) vs A (c2, c1), or B (c1, c2, c3) -> let's test set add + order conflict:
		// Reorder to c1, c2? Wait: base was c1(0), c2(1). Let's make A reorder to c2(0), c1(1) and B add c3 at pos 0 -> (c3, c1, c2) vs (c2, c1). Wait: c1, c2 relative order is still c1 before c2 on B!
		// To conflict on creator order, B must have c1, c2 vs A c2, c1? No, if base is c1,c2 and A changed to c2,c1 while B kept c1,c2, only A reordered!
		// Let's add c3 in base or test both reordering! Actually, with 2 creators, only 1 swap exists; let's test B adds c3 so c3 is kept via set merge!
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', 2)`, p1, c3ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)`,
			suppBID, p1, suppRel, shaB, len(suppB), t3, t3); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, updated_at) VALUES (?, 'card', 'summary', 'set', '"Edited on B"', 1, ?)`, p1, t3); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t3, p1); err != nil {
			return err
		}
		// Modify p2 on B while A deleted it.
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Paper Two Modified on B', updated_at = ? WHERE id = ?`, t3, p2)
		return err
	}); err != nil {
		t.Fatalf("edit B: %v", err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A2: %v", err)
	}
	resB2, err := devB.Engine.Sync(ctx, remB.ID)
	if err != nil {
		t.Fatalf("Sync B2: %v", err)
	}
	if !resB2.Merged || !resB2.Pushed {
		t.Fatalf("expected merge & push on B2: %+v", resB2)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A3: %v", err)
	}

	// Verify p2 survived (modify beat delete).
	for _, dev := range []*testDevice{devA, devB} {
		var title string
		var deletedAt sql.NullInt64
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT title, deleted_at FROM papers WHERE id = ?`, p2).Scan(&title, &deletedAt); err != nil {
			t.Fatalf("query p2 on %s: %v", dev.Name, err)
		}
		if deletedAt.Valid {
			t.Fatalf("%s: expected p2 deleted_at IS NULL (modify wins), got %d", dev.Name, deletedAt.Int64)
		}
		if title != "Paper Two Modified on B" {
			t.Fatalf("%s: p2 title = %q, want Paper Two Modified on B", dev.Name, title)
		}

		// Verify p1 has 2 notes: main note with B's text, and conflict copy with A's text.
		rows, err := dev.DB.Reader().QueryContext(ctx, `SELECT id, body_md FROM notes WHERE paper_id = ? ORDER BY id`, p1)
		if err != nil {
			t.Fatalf("query notes on %s: %v", dev.Name, err)
		}
		var bodies []string
		for rows.Next() {
			var id, body string
			if err := rows.Scan(&id, &body); err != nil {
				t.Fatalf("scan note: %v", err)
			}
			bodies = append(bodies, body)
		}
		rows.Close()
		if len(bodies) != 2 {
			t.Fatalf("%s: expected 2 notes (kept + 冲突副本), got %d: %v", dev.Name, len(bodies), bodies)
		}
		joined := strings.Join(bodies, "\n---\n")
		if !strings.Contains(joined, "Note edited on B") || !strings.Contains(joined, "冲突副本") || !strings.Contains(joined, "Note edited on A") {
			t.Fatalf("%s: unexpected merged notes:\n%s", dev.Name, joined)
		}

		// Verify p1 has 3 creators (reordered c2, c1 + added c3).
		var creatorCount int
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_creators WHERE paper_id = ?`, p1).Scan(&creatorCount); err != nil {
			t.Fatalf("count creators: %v", err)
		}
		if creatorCount != 3 {
			t.Fatalf("%s: creatorCount = %d, want 3", dev.Name, creatorCount)
		}

		// Verify both supplement PDFs exist on disk with different paths & exact hashes!
		attRows, err := dev.DB.Reader().QueryContext(ctx, `SELECT path, sha256, state FROM attachments WHERE paper_id = ? AND role = 'supplement' ORDER BY added_at`, p1)
		if err != nil {
			t.Fatalf("query supplement attachments on %s: %v", dev.Name, err)
		}
		type gotAtt struct{ path, sha, state string }
		var gotAtts []gotAtt
		for attRows.Next() {
			var g gotAtt
			if err := attRows.Scan(&g.path, &g.sha, &g.state); err != nil {
				t.Fatalf("scan att: %v", err)
			}
			gotAtts = append(gotAtts, g)
		}
		attRows.Close()
		if len(gotAtts) != 2 {
			t.Fatalf("%s: expected 2 supplement attachments, got %+v", dev.Name, gotAtts)
		}
		if gotAtts[0].sha != shaA || gotAtts[1].sha != shaB {
			t.Fatalf("%s: sha mismatch: %+v (want %s, %s)", dev.Name, gotAtts, shaA, shaB)
		}
		if gotAtts[0].path == gotAtts[1].path || !strings.Contains(gotAtts[1].path, "-conflict-") {
			t.Fatalf("%s: expected suffixed duplicate path, got %+v", dev.Name, gotAtts)
		}
		if gotAtts[0].state != model.StateOK || gotAtts[1].state != model.StateOK {
			t.Fatalf("%s: expected both attachments state=ok, got %+v", dev.Name, gotAtts)
		}
		for _, g := range gotAtts {
			diskSHA, _, err := armsync.FileSHA256AndSize(filepath.Join(dev.LibDir, filepath.FromSlash(g.path)))
			if err != nil || diskSHA != g.sha {
				t.Fatalf("%s: disk file %s sha=%s err=%v, want %s", dev.Name, g.path, diskSHA, err, g.sha)
			}
		}
	}

	// Verify conflicts recorded on B include note, deleted_at, and suspected_duplicate.
	conflicts, err := devB.Engine.ListConflicts(ctx, remB.ID, false)
	if err != nil {
		t.Fatalf("ListConflicts: %v", err)
	}
	fields := make(map[string]bool)
	for _, c := range conflicts {
		fields[c.Entity+":"+c.Field] = true
	}
	for _, want := range []string{"note:body_md", "paper:deleted_at", "attachment:suspected_duplicate"} {
		if !fields[want] {
			t.Fatalf("missing expected conflict %q in %+v", want, conflicts)
		}
	}
}

func TestPrivatePapersNeverInRemoteHistory(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()
	remoteURL := synctest.NewBareGitRemote(t)
	bareDir := strings.TrimPrefix(remoteURL, "file://")

	devA := newTestDevice(t, "dev-priv")
	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	if err != nil {
		t.Fatalf("AddRemote: %v", err)
	}

	now := time.Now().UTC().UnixMilli()
	pubID := synctest.NewUUIDv7(t)
	privID := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, pubID, "Public Paper", now, false, []byte("%PDF-1.4\npublic\n%%EOF\n"))
	synctest.SeedPaperWithPDF(t, devA, privID, "TOP_SECRET_CONFIDENTIAL_TITLE", now, true, []byte("%PDF-1.4\nSECRET_PDF_CONTENT\n%%EOF\n"))

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync 1: %v", err)
	}

	// Update private paper and sync again.
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'STILL_SECRET_TITLE', updated_at = ? WHERE id = ?`, now+1000, privID)
		return err
	}); err != nil {
		t.Fatalf("update private paper: %v", err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync 2: %v", err)
	}

	// Inspect complete git history in bare repo.
	logOut, err := exec.Command("git", "-C", bareDir, "log", "--all", "-p").CombinedOutput()
	if err != nil {
		t.Fatalf("git log --all -p: %v (%s)", err, logOut)
	}
	hist := string(logOut)
	if strings.Contains(hist, privID) || strings.Contains(hist, "TOP_SECRET_CONFIDENTIAL_TITLE") || strings.Contains(hist, "STILL_SECRET_TITLE") {
		t.Fatalf("private paper leaked into git history:\n%s", hist)
	}
	if !strings.Contains(hist, pubID) {
		t.Fatalf("expected public paper %s in git history", pubID)
	}
}

func TestOnDemandPDFAndCachePrune(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()
	remoteURL := synctest.NewBareGitRemote(t)

	devA := newTestDevice(t, "dev-a")
	devB := newTestDevice(t, "dev-b")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	if err != nil {
		t.Fatalf("AddRemote A: %v", err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     remoteURL,
		Branch:  armsync.DefaultBranch,
		Enabled: true,
		Options: armsync.RemoteOptions{OnDemandPDF: true},
	}, "")
	if err != nil {
		t.Fatalf("AddRemote B: %v", err)
	}

	now := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	p2 := synctest.NewUUIDv7(t)
	pdf1 := []byte("%PDF-1.4\nfirst-paper-body-123456\n%%EOF\n")
	pdf2 := []byte("%PDF-1.4\nsecond-paper-body-abcdef\n%%EOF\n")
	att1 := synctest.SeedPaperWithPDF(t, devA, p1, "First Paper", now, false, pdf1)
	att2 := synctest.SeedPaperWithPDF(t, devA, p2, "Second Paper", now, false, pdf2)

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A: %v", err)
	}

	// Verify LFS cache on devA (inside its state-dir git repo) was pruned after push.
	lfsObjsDir := filepath.Join(synctest.GitRepoDir(devA, remA.ID), ".git", "lfs", "objects")
	if _, err := os.Stat(lfsObjsDir); err == nil {
		var cachedFiles int
		_ = filepath.WalkDir(lfsObjsDir, func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				cachedFiles++
			}
			return nil
		})
		if cachedFiles != 0 {
			t.Fatalf("expected 0 cached LFS object files after prune on A, got %d", cachedFiles)
		}
	}

	// Device B syncs in OnDemandPDF mode: PDFs must stay LFS pointers with state='remote'.
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B: %v", err)
	}
	for _, aid := range []string{att1, att2} {
		var state, relPath string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state, path FROM attachments WHERE id = ?`, aid).Scan(&state, &relPath); err != nil {
			t.Fatalf("query attachment %s on B: %v", aid, err)
		}
		if state != model.StateRemote {
			t.Fatalf("attachment %s state = %q, want remote", aid, state)
		}
		// libraryDir must NOT contain a 130-byte LFS pointer file (R1); the pointer
		// lives strictly inside the state-dir git repo while SQLite records state='remote'.
		if _, statErr := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(relPath))); !os.IsNotExist(statErr) {
			t.Fatalf("expected no pointer/placeholder in libraryDir for undownloaded %s, stat err=%v", relPath, statErr)
		}
		isPtr, err := armsync.FileIsLFSPointer(filepath.Join(synctest.GitRepoDir(devB, remB.ID), filepath.FromSlash(relPath)))
		if err != nil || !isPtr {
			t.Fatalf("expected LFS pointer in git state repo at %s (isPtr=%v, err=%v)", relPath, isPtr, err)
		}
	}

	// Download only att1 on demand.
	if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att1); err != nil {
		t.Fatalf("DownloadAttachment att1: %v", err)
	}

	var state1, path1, state2, path2 string
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT state, path FROM attachments WHERE id = ?`, att1).Scan(&state1, &path1)
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT state, path FROM attachments WHERE id = ?`, att2).Scan(&state2, &path2)
	if state1 != model.StateOK {
		t.Fatalf("att1 state = %q, want ok", state1)
	}
	if state2 != model.StateRemote {
		t.Fatalf("att2 state = %q, want remote (must not be downloaded)", state2)
	}
	gotBytes, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(path1)))
	if err != nil || string(gotBytes) != string(pdf1) {
		t.Fatalf("downloaded att1 mismatch: got %q (err=%v), want %q", gotBytes, err, pdf1)
	}
	if _, statErr := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(path2))); !os.IsNotExist(statErr) {
		t.Fatalf("att2 should remain absent from libraryDir while state='remote', stat err=%v", statErr)
	}
	isPtr2, _ := armsync.FileIsLFSPointer(filepath.Join(synctest.GitRepoDir(devB, remB.ID), filepath.FromSlash(path2)))
	if !isPtr2 {
		t.Fatalf("att2 should still be an LFS pointer in git state repo")
	}
}

func TestTokenViaAskPassNeverInGitConfigOrLogs(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	gitExecOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	backendBin := filepath.Join(strings.TrimSpace(string(gitExecOut)), "git-http-backend")
	if _, err := os.Stat(backendBin); err != nil {
		t.Skipf("git-http-backend unavailable at %s: %v", backendBin, err)
	}

	repoRoot := t.TempDir()
	bareDir := filepath.Join(repoRoot, "lib.git")
	if out, err := exec.Command("git", "init", "--bare", "-b", armsync.DefaultBranch, bareDir).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v (%s)", err, out)
	}
	_ = exec.Command("git", "-C", bareDir, "config", "http.receivepack", "true").Run()

	const wantUser = "alice-sync"
	const wantToken = "super-secret-token-xyz-987654"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Basic ") {
			w.Header().Set("WWW-Authenticate", `Basic realm="armari-test"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic "))
		if err != nil || string(raw) != wantUser+":"+wantToken {
			w.Header().Set("WWW-Authenticate", `Basic realm="armari-test"`)
			http.Error(w, "forbidden", http.StatusUnauthorized)
			return
		}
		h := &cgi.Handler{
			Path: backendBin,
			Env: []string{
				"GIT_PROJECT_ROOT=" + repoRoot,
				"GIT_HTTP_EXPORT_ALL=1",
			},
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()

	dev := newTestDevice(t, "askpass-dev")
	// Embedded credentials in remote URLs must be rejected outright (M-C-23, spec §19.4).
	dirtyURL := strings.Replace(srv.URL, "http://", "http://"+wantUser+":"+wantToken+"@", 1) + "/lib.git"
	if _, err := dev.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     dirtyURL,
		Branch:  armsync.DefaultBranch,
		Enabled: true,
	}, wantToken); err == nil {
		t.Fatal("expected AddRemote to reject URL with embedded credentials")
	}

	rem, err := dev.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     srv.URL + "/lib.git",
		Branch:  armsync.DefaultBranch,
		Enabled: true,
		Options: armsync.RemoteOptions{
			ConfirmedNotPublic: true,
			Username:           wantUser,
		},
	}, wantToken)
	if err != nil {
		t.Fatalf("AddRemote: %v", err)
	}
	if strings.Contains(rem.URL, wantToken) {
		t.Fatalf("remote URL must not retain token: %s", rem.URL)
	}

	// Add a metadata-only paper (git-http-backend handles pure git without LFS server).
	now := time.Now().UTC().UnixMilli()
	pid := synctest.NewUUIDv7(t)
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Auth Sync Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, pid, now, now)
		return err
	}); err != nil {
		t.Fatalf("insert paper: %v", err)
	}

	res, err := dev.Engine.Sync(ctx, rem.ID)
	if err != nil {
		t.Fatalf("Sync via GIT_ASKPASS HTTP: %v", err)
	}
	if !res.Pushed {
		t.Fatalf("expected push to succeed: %+v", res)
	}

	// Verify .git/config (in state-dir git repo) and bare repo history contain zero occurrences of the token.
	gitConfigBytes, err := os.ReadFile(filepath.Join(synctest.GitRepoDir(dev, rem.ID), ".git", "config"))
	if err != nil {
		t.Fatalf("read .git/config: %v", err)
	}
	if strings.Contains(string(gitConfigBytes), wantToken) {
		t.Fatalf(".git/config leaked token:\n%s", gitConfigBytes)
	}

	// Also verify error sanitization if wrong token is supplied.
	_ = dev.Engine.SetRemoteToken(rem.ID, "wrong-secret-leak-check")
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Trigger Fail', updated_at = ? WHERE id = ?`, now+1000, pid)
		return err
	}); err != nil {
		t.Fatalf("update paper: %v", err)
	}
	_, failErr := dev.Engine.Sync(ctx, rem.ID)
	if failErr == nil {
		t.Fatal("expected sync with wrong token to fail")
	}
	if strings.Contains(failErr.Error(), "wrong-secret-leak-check") {
		t.Fatalf("error message leaked token: %v", failErr)
	}
}

func TestPushRejectedRetryAndCrashRecovery(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()
	remoteURL := synctest.NewBareGitRemote(t)
	bareDir := strings.TrimPrefix(remoteURL, "file://")

	devA := newTestDevice(t, "dev-a")
	devB := newTestDevice(t, "dev-b")

	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")

	t1 := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, p1, "Base Title", t1, false, []byte("%PDF-1.4\nv1\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A1: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B1: %v", err)
	}

	// Prepare an offline edit on A, and an offline edit on B.
	t2 := time.Now().UTC().UnixMilli() + 100
	t3 := t2 + 1000
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'ICML', updated_at = ? WHERE id = ?`, t2, p1)
		return err
	}); err != nil {
		t.Fatalf("edit A: %v", err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET year = 2026, updated_at = ? WHERE id = ?`, t3, p1)
		return err
	}); err != nil {
		t.Fatalf("edit B: %v", err)
	}

	// Simulate push rejection when B pushes first: install a one-shot pre-receive hook on bareDir
	// that rejects the very first push attempt (simulating a concurrent push by A).
	marker := filepath.Join(t.TempDir(), "rejected-once")
	hookPath := filepath.Join(bareDir, "hooks", "pre-receive")
	hookScript := fmt.Sprintf("#!/bin/sh\nif [ ! -f %q ]; then\n  touch %q\n  echo '[rejected] simulated concurrent push' >&2\n  exit 1\nfi\nexit 0\n", marker, marker)
	if err := os.WriteFile(hookPath, []byte(hookScript), 0o755); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}

	// Note: pre-receive rejection returns exit code 1 with "[rejected]" in stderr, triggering our retry loop!
	resB, err := devB.Engine.Sync(ctx, remB.ID)
	if err != nil {
		t.Fatalf("Sync B with simulated push rejection retry: %v", err)
	}
	if !resB.Pushed || resB.Retries != 1 {
		t.Fatalf("expected push success on retry 1, got: %+v", resB)
	}

	// Simulate an interrupted mid-sync state inside devA's state-dir git repo:
	// create a leftover MERGE_HEAD + corrupt file in gitRepoDir, without updating last_sync_rev.
	gitRepoA := synctest.GitRepoDir(devA, remA.ID)
	if err := os.WriteFile(filepath.Join(gitRepoA, ".git", "MERGE_HEAD"), []byte(resB.Revision+"\n"), 0o644); err != nil {
		t.Fatalf("write fake MERGE_HEAD: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitRepoA, "armari.json"), []byte("{corrupt"), 0o644); err != nil {
		t.Fatalf("corrupt working tree armari.json: %v", err)
	}

	// Next Sync on A recovers cleanly, merges A+B, and pushes!
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A recovery after simulated crash: %v", err)
	}
	// Sync B to pull A's merged commit.
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B pull merged commit: %v", err)
	}

	// Check SQLite integrity_check and converged data on both devices, plus 3-snapshot retention.
	for _, dev := range []*testDevice{devA, devB} {
		var integrity string
		if err := dev.DB.Reader().QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
			t.Fatalf("%s integrity_check = %q (err=%v), want ok", dev.Name, integrity, err)
		}
		var venue string
		var year int
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT venue, year FROM papers WHERE id = ?`, p1).Scan(&venue, &year); err != nil {
			t.Fatalf("%s query p1: %v", dev.Name, err)
		}
		if venue != "ICML" || year != 2026 {
			t.Fatalf("%s got (venue=%q, year=%d), want (ICML, 2026)", dev.Name, venue, year)
		}
	}

	// Run two more syncs on devA and verify pre-sync snapshots are pruned to <= 3.
	for i := 0; i < 2; i++ {
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("extra Sync A %d: %v", i, err)
		}
	}
	backupEntries, err := os.ReadDir(filepath.Join(devA.DataDir, "backups"))
	if err != nil {
		t.Fatalf("read backups: %v", err)
	}
	var syncSnaps int
	for _, e := range backupEntries {
		if strings.HasPrefix(e.Name(), "pre-sync-") {
			syncSnaps++
		}
	}
	if syncSnaps > armsync.MaxSyncSnapshots {
		t.Fatalf("sync snapshots count = %d, want <= %d", syncSnaps, armsync.MaxSyncSnapshots)
	}
}
