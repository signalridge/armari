package gitremote

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// Repro #3: GIT_ASKPASS must match prompt prefix ("Username for" vs "Password for")
// so usernames or hostnames containing "user" do not receive the username as the password.
func TestSync_AskPassUsernameContainingUserSucceeds(t *testing.T) {
	t.Parallel()
	requireTools(t)
	execPathOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("git --exec-path unavailable")
	}
	backendBin := filepath.Join(strings.TrimSpace(string(execPathOut)), "git-http-backend")
	if _, err := os.Stat(backendBin); err != nil {
		t.Skipf("git-http-backend not available at %s", backendBin)
	}

	ctx := context.Background()
	repoRoot := t.TempDir()
	bareDir := filepath.Join(repoRoot, "lib.git")
	if out, err := exec.Command("git", "init", "--bare", "-b", armsync.DefaultBranch, bareDir).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v (%s)", err, out)
	}
	_ = exec.Command("git", "-C", bareDir, "config", "http.receivepack", "true").Run()

	const wantUser = "alice_user"
	const wantToken = "tok_real_secret_password_99"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(wantUser+":"+wantToken))

	var lastBadAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			if raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Basic "); raw != "" {
				if dec, err := base64.StdEncoding.DecodeString(raw); err == nil {
					lastBadAuth = string(dec)
				}
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="armari-user-test"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h := &cgi.Handler{
			Path: backendBin,
			Env: []string{
				"GIT_PROJECT_ROOT=" + repoRoot,
				"GIT_HTTP_EXPORT_ALL=1",
				"REMOTE_USER=" + wantUser,
			},
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()

	dev := newTestDevice(t, "askpass-user-dev")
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

	now := time.Now().UTC().UnixMilli()
	pid := synctest.NewUUIDv7(t)
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'AskPass User Test', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, pid, now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	res, err := dev.Engine.Sync(ctx, rem.ID)
	if err != nil {
		t.Fatalf("Sync with username=%q failed (badAuth=%q): %v", wantUser, lastBadAuth, err)
	}
	if !res.Pushed {
		t.Fatalf("expected push to succeed, got %+v", res)
	}
}

// Repro #1: Linked attachments (ConvertLinkedToManaged=false) must preserve
// the originating device's valid local absolute path and state='ok' across pulls,
// and peer devices must import multiple linked PDFs sharing a basename without
// colliding on UNIQUE(attachments.path).
func TestSync_LinkedAttachmentOriginPreservedAndDuplicateBasenamesImport(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "linked-A")
	devB := newTestDevice(t, "linked-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, ConvertLinkedToManaged: false},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, ConvertLinkedToManaged: false},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	extDir1 := filepath.Join(t.TempDir(), "dir1")
	extDir2 := filepath.Join(t.TempDir(), "dir2")
	if err := os.MkdirAll(extDir1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	pdf1 := filepath.Join(extDir1, "paper.pdf")
	pdf2 := filepath.Join(extDir2, "paper.pdf")
	if err := os.WriteFile(pdf1, []byte("%PDF-1.4\nlinked one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pdf2, []byte("%PDF-1.4\nlinked two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha1, sz1, _ := armsync.FileSHA256AndSize(pdf1)
	sha2, sz2, _ := armsync.FileSHA256AndSize(pdf2)

	now := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	p2 := synctest.NewUUIDv7(t)
	a1 := synctest.NewUUIDv7(t)
	a2 := synctest.NewUUIDv7(t)

	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for idx, item := range []struct {
			pid, aid, title, path, sha string
			sz                         int64
		}{
			{p1, a1, "Linked One", pdf1, sha1, sz1},
			{p2, a2, "Linked Two", pdf2, sha2, sz2},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
				VALUES (?, ?, 'ok', 'article', ?, '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
			`, item.pid, idx+1, item.title, now, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'main', 'linked', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
			`, item.aid, item.pid, item.path, item.sha, item.sz, now, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Sync A -> B: two linked PDFs with the same basename "paper.pdf" must import cleanly on B.
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A initial: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B duplicate linked basenames crashed: %v", err)
	}

	var bPath1, bState1, bPath2, bState2 string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path, state FROM attachments WHERE id = ?`, a1).Scan(&bPath1, &bState1); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path, state FROM attachments WHERE id = ?`, a2).Scan(&bPath2, &bState2); err != nil {
		t.Fatal(err)
	}
	if bState1 != "missing" || bState2 != "missing" {
		t.Fatalf("Device B linked states = (%q, %q), want (missing, missing)", bState1, bState2)
	}
	if bPath1 == bPath2 || filepath.IsAbs(bPath1) || filepath.IsAbs(bPath2) {
		t.Fatalf("Device B linked paths invalid: (%q, %q)", bPath1, bPath2)
	}

	// Device B modifies Paper 1's title and adds Paper 3, then pushes; Device A pulls.
	p3 := synctest.NewUUIDv7(t)
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Linked One Updated By B', updated_at = ? WHERE id = ?`, now+5000, p1); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 99, 'ok', 'article', 'Paper From B', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, p3, now+5000, now+5000)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B push: %v", err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A pull: %v", err)
	}

	var aPath1, aState1, aTitle1 string
	if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT path, state FROM attachments WHERE id = ?`, a1).Scan(&aPath1, &aState1); err != nil {
		t.Fatal(err)
	}
	if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, p1).Scan(&aTitle1); err != nil {
		t.Fatal(err)
	}
	if aTitle1 != "Linked One Updated By B" {
		t.Fatalf("Device A title = %q, want updated title from B", aTitle1)
	}
	if aPath1 != pdf1 || aState1 != "ok" {
		t.Fatalf("Device A linked attachment corrupted on pull: got (path=%q, state=%q), want (path=%q, state=\"ok\")", aPath1, aState1, pdf1)
	}
}

// Repro #6: smart_filters.parent_id hierarchy preserved, sequential tag renames
// succeed without UNIQUE(tags.name) crash and refresh paper_fts, and M-R-12
// origin provenance on notes/paper_tags/collection_papers survives sync.
func TestSync_SmartFilterParentAndTagRenameUniqueAndFTSAndOrigin(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "meta-A")
	devB := newTestDevice(t, "meta-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().UnixMilli()
	// Ensure t1 < t2 lexicographically to exercise the ascending-UUID rename collision bug.
	t1 := "01900000-0000-7000-8000-000000000001"
	t2 := "01900000-0000-7000-8000-000000000002"
	sfParent := synctest.NewUUIDv7(t)
	sfChild := synctest.NewUUIDv7(t)
	colID := synctest.NewUUIDv7(t)
	pid := synctest.NewUUIDv7(t)
	noteID := synctest.NewUUIDv7(t)

	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO smart_filters (id, parent_id, name, query) VALUES (?, NULL, 'Root Filter', 'year:>=2020')`, sfParent); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO smart_filters (id, parent_id, name, query) VALUES (?, ?, 'Child Filter', 'rating:>=4')`, sfChild, sfParent); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, name, position) VALUES (?, 'Agent Col', 0)`, colID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name, color) VALUES (?, 'old-ml', '#111111'), (?, 'foundationmodel', '#222222')`, t1, t2); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Provenance Study', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, pid, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'auto', 'agent')`, pid, t2); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id, origin) VALUES (?, ?, 'agent')`, colID, pid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at) VALUES (?, ?, 'Agent generated summary.', 'agent', ?, ?)`, noteID, pid, now, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A initial: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B initial: %v", err)
	}

	// Verify smart_filters.parent_id preserved on B.
	var gotParent sql.NullString
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT parent_id FROM smart_filters WHERE id = ?`, sfChild).Scan(&gotParent); err != nil {
		t.Fatal(err)
	}
	if !gotParent.Valid || gotParent.String != sfParent {
		t.Fatalf("child smart filter parent_id lost on sync: got %+v, want %q", gotParent, sfParent)
	}

	// Verify origin provenance on notes, paper_tags, collection_papers survived sync to B.
	var tagOrig, colOrig, noteOrig string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT origin FROM paper_tags WHERE paper_id = ? AND tag_id = ?`, pid, t2).Scan(&tagOrig); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT origin FROM collection_papers WHERE paper_id = ? AND collection_id = ?`, pid, colID).Scan(&colOrig); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT origin FROM notes WHERE id = ?`, noteID).Scan(&noteOrig); err != nil {
		t.Fatal(err)
	}
	if tagOrig != "agent" || colOrig != "agent" || noteOrig != "agent" {
		t.Fatalf("origin provenance lost: paper_tags=%q, collection_papers=%q, notes=%q (want agent)", tagOrig, colOrig, noteOrig)
	}

	// On Device B: sequential tag rename t2: foundationmodel -> genai, t1: old-ml -> foundationmodel.
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tags SET name = 'genai' WHERE id = ?`, t2); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tags SET name = 'foundationmodel' WHERE id = ?`, t1); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B tag renames: %v", err)
	}

	// Sync A must NOT crash with UNIQUE(tags.name) and MUST refresh paper_fts for the renamed tag.
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A crashed on valid sequential tag renames: %v", err)
	}

	var genaiHits, oldHits int
	if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_fts WHERE paper_fts MATCH 'genai'`).Scan(&genaiHits); err != nil {
		t.Fatal(err)
	}
	if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_fts WHERE paper_fts MATCH 'foundationmodel'`).Scan(&oldHits); err != nil {
		t.Fatal(err)
	}
	if genaiHits != 1 || oldHits != 0 {
		t.Fatalf("paper_fts stale on A after synced tag rename: genaiHits=%d (want 1), oldHits=%d (want 0)", genaiHits, oldHits)
	}
}

// Repro #4: Incremental Export must propagate annotation deletes, attachment deletes/edits,
// and extraction_edit deletes even when papers.updated_at is not bumped.
func TestSync_IncrementalExportPropagatesChildDeletesAndEdits(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "inc-child-A")
	devB := newTestDevice(t, "inc-child-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().UnixMilli()
	pid := synctest.NewUUIDv7(t)
	mainAtt := synctest.SeedPaperWithPDF(t, devA, pid, "Child Delete Paper", now, false, []byte("%PDF-1.4\nmain\n%%EOF\n"))
	suppAtt := synctest.NewUUIDv7(t)
	suppRel := path.Join(armsync.PaperRelDir(pid), "supplement.pdf")
	suppFull := filepath.Join(devA.LibDir, filepath.FromSlash(suppRel))
	if err := os.WriteFile(suppFull, []byte("%PDF-1.4\nsupp\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	suppSHA, suppSize, _ := armsync.FileSHA256AndSize(suppFull)
	annID := synctest.NewUUIDv7(t)
	schemaID := synctest.NewUUIDv7(t)

	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
		`, suppAtt, pid, suppRel, suppSHA, suppSize, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO annotations (id, attachment_id, type, text, color, page_index, rects, sort_index, created_at, updated_at)
			VALUES (?, ?, 'highlight', 'Key finding', '#ff0', 0, '[]', '0001', ?, ?)
		`, annID, mainAtt, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO extraction_schemas (id, name, version, json_schema, instructions, builtin)
			VALUES (?, 'TestSchema', 1, '{}', '', 0)
		`, schemaID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, updated_at)
			VALUES (?, ?, 'dataset', 'set', '"ImageNet"', 1, ?)
		`, pid, schemaID, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A1: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B1: %v", err)
	}

	// Delete annotation, supplementary attachment, and extraction edit on A WITHOUT bumping papers.updated_at.
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM annotations WHERE id = ?`, annID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ?`, suppAtt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM extraction_edits WHERE paper_id = ?`, pid); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(suppFull)

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A2 incremental: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B2 pull: %v", err)
	}

	var annCnt, suppCnt, editCnt int
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM annotations WHERE id = ?`, annID).Scan(&annCnt)
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM attachments WHERE id = ?`, suppAtt).Scan(&suppCnt)
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM extraction_edits WHERE paper_id = ?`, pid).Scan(&editCnt)
	if annCnt != 0 || suppCnt != 0 || editCnt != 0 {
		t.Fatalf("incremental sync failed to propagate child deletions to B: annCnt=%d, suppCnt=%d, editCnt=%d (want 0, 0, 0)", annCnt, suppCnt, editCnt)
	}
}

// Repro #5: Delete-vs-modify on paper must consider child edits (annotations/notes/extraction_edits)
// and must NOT silently revert a paper restored from trash without other field edits.
func TestSync_DeleteVsModifyChildEditsAndTrashRestore(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	t.Run("delete_vs_annotation_and_note_edit", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "delmod-A")
		devB := newTestDevice(t, "delmod-B")

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")

		t1 := time.Now().UTC().UnixMilli()
		pid := synctest.NewUUIDv7(t)
		attID := synctest.SeedPaperWithPDF(t, devA, pid, "Target Paper", t1, false, []byte("%PDF-1.4\nbody\n%%EOF\n"))

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Offline: A soft-deletes the paper; B adds an annotation and note (leaving paper metadata unchanged).
		t2 := max(t1+2000, time.Now().UTC().UnixMilli()+1000)
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, t2, t2, pid)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		annID := synctest.NewUUIDv7(t)
		noteID := synctest.NewUUIDv7(t)
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO annotations (id, attachment_id, type, text, color, page_index, rects, sort_index, created_at, updated_at)
				VALUES (?, ?, 'highlight', 'Offline highlight', '#ff0', 0, '[]', '0001', ?, ?)
			`, annID, attID, t2+500, t2+500); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO notes (id, paper_id, body_md, created_at, updated_at)
				VALUES (?, ?, 'Offline note content', ?, ?)
			`, noteID, pid, t2+500, t2+500)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		for _, dev := range []*testDevice{devA, devB} {
			var delAt sql.NullInt64
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT deleted_at FROM papers WHERE id = ?`, pid).Scan(&delAt); err != nil {
				t.Fatal(err)
			}
			if delAt.Valid {
				t.Fatalf("%s: delete beat offline annotation/note edit: deleted_at=%d, want NULL", dev.Name, delAt.Int64)
			}
			var annCnt, noteCnt int
			_ = dev.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM annotations WHERE id = ?`, annID).Scan(&annCnt)
			_ = dev.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM notes WHERE id = ?`, noteID).Scan(&noteCnt)
			if annCnt != 1 || noteCnt != 1 {
				t.Fatalf("%s: child edits lost: annCnt=%d, noteCnt=%d", dev.Name, annCnt, noteCnt)
			}
		}
		conflicts, err := devB.Engine.ListConflicts(ctx, remB.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		foundDelConflict := false
		for _, c := range conflicts {
			if c.Entity == "paper" && c.EntityID == pid && c.Field == "deleted_at" {
				foundDelConflict = true
			}
		}
		if !foundDelConflict {
			t.Fatalf("expected deleted_at conflict on B, got %+v", conflicts)
		}
	})

	t.Run("restore_from_trash_without_other_field_changes", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "restore-A")
		devB := newTestDevice(t, "restore-B")

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")

		t1 := time.Now().UTC().UnixMilli()
		pid := synctest.NewUUIDv7(t)
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at, deleted_at)
				VALUES (?, 1, 'ok', 'article', 'Trashed Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?, ?)
			`, pid, t1, t1, t1)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Both devices start with the paper in trash (base.DeletedAt != nil).
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Device A adds an unrelated paper and pushes; Device B restores pid from trash without editing other fields.
		t2 := max(t1+3000, time.Now().UTC().UnixMilli()+1000)
		otherID := synctest.NewUUIDv7(t)
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
				VALUES (?, 2, 'ok', 'article', 'Unrelated Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
			`, otherID, t2, t2)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = NULL, updated_at = ? WHERE id = ?`, t2, pid)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		for _, dev := range []*testDevice{devA, devB} {
			var delAt sql.NullInt64
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT deleted_at FROM papers WHERE id = ?`, pid).Scan(&delAt); err != nil {
				t.Fatal(err)
			}
			if delAt.Valid {
				t.Fatalf("%s: restoring paper from trash was silently reverted: deleted_at=%d, want NULL", dev.Name, delAt.Int64)
			}
		}
		conflicts, _ := devB.Engine.ListConflicts(ctx, remB.ID, true)
		if len(conflicts) != 0 {
			t.Fatalf("expected zero conflicts for clean trash restore, got %+v", conflicts)
		}
	})
}

// Repro #7: Push failure after local merge commit M1 must not replay stale R0->R1
// conflicts or duplicate '# 冲突副本' notes and sync_conflicts rows on retry.
func TestSync_PushFailureAfterMergeRetryIdempotent(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	bareDir := strings.TrimPrefix(bareURL, "file://")
	devA := newTestDevice(t, "retry-A")
	devB := newTestDevice(t, "retry-B")

	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")

	t1 := time.Now().UTC().UnixMilli()
	pid := synctest.NewUUIDv7(t)
	noteID := synctest.NewUUIDv7(t)
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Note Conflict Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, pid, t1, t1); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO notes (id, paper_id, body_md, created_at, updated_at) VALUES (?, ?, 'Base note body', ?, ?)
		`, noteID, pid, t1, t1)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Both devices edit the same note concurrently offline.
	t2 := max(t1+2000, time.Now().UTC().UnixMilli()+1000)
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE notes SET body_md = 'Device A edit', updated_at = ? WHERE id = ?`, t2+500, noteID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE notes SET body_md = 'Device B edit', updated_at = ? WHERE id = ?`, t2, noteID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// B pushes R1.
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Simulate network failure on A's push (non-retryable error after local merge M1 + Import).
	failFlag := filepath.Join(t.TempDir(), "fail-push")
	if err := os.WriteFile(failFlag, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	hookPath := filepath.Join(bareDir, "hooks", "pre-receive")
	hookScript := fmt.Sprintf("#!/bin/sh\nif [ -f %q ]; then\n  echo 'simulated network drop' >&2\n  exit 1\nfi\nexit 0\n", failFlag)
	if err := os.WriteFile(hookPath, []byte(hookScript), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err == nil {
		t.Fatal("expected A's push to fail while failFlag is present")
	}

	// Restore network and have B push another commit R2 (advancing remote past R1).
	_ = os.Remove(failFlag)
	p2 := synctest.NewUUIDv7(t)
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 2, 'ok', 'article', 'Advance Remote R2', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, p2, t2+2000, t2+2000)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B R2: %v", err)
	}

	// Retry A's sync: must use merge-base(M1, R2)=R1 instead of stale R0, producing zero duplicates.
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A retry failed: %v", err)
	}

	var noteCnt int
	if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM notes WHERE paper_id = ?`, pid).Scan(&noteCnt); err != nil {
		t.Fatal(err)
	}
	conflicts, err := devA.Engine.ListConflicts(ctx, remA.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if noteCnt != 2 || len(conflicts) != 1 {
		t.Fatalf("push failure + retry duplicated conflict artifacts: notes=%d (want 2), conflicts=%d (want 1)", noteCnt, len(conflicts))
	}
}

// Repro #9: Resolving parent_id_cycle with "discarded" must detach the conflicting
// edge instead of creating a live cycle, and DownloadCollectionAttachments must use UNION.
func TestSync_ResolveCollectionCycleAndRecursiveDownloadNoHang(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "cycle-A")
	devB := newTestDevice(t, "cycle-B")

	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")

	c1 := "01900000-0000-7000-8000-000000000010"
	c2 := "01900000-0000-7000-8000-000000000020"
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, parent_id, name, position) VALUES (?, NULL, 'C1', 0), (?, NULL, 'C2', 1)`, c1, c2); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Concurrent opposing moves: A sets C1.parent=C2, B sets C2.parent=C1.
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE collections SET parent_id = ? WHERE id = ?`, c2, c1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE collections SET parent_id = ? WHERE id = ?`, c1, c2)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	conflicts, err := devB.Engine.ListConflicts(ctx, remB.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var cycleConflict *armsync.SyncConflict
	for i := range conflicts {
		if conflicts[i].Entity == "collection" && conflicts[i].Field == "parent_id_cycle" {
			cycleConflict = &conflicts[i]
			break
		}
	}
	if cycleConflict == nil {
		t.Fatalf("expected parent_id_cycle conflict, got %+v", conflicts)
	}

	// Resolve with "discarded": must flip direction cleanly without creating a cycle.
	if err := devB.Engine.ResolveConflict(ctx, cycleConflict.ID, "discarded"); err != nil {
		t.Fatalf("ResolveConflict(parent_id_cycle, discarded): %v", err)
	}
	var p1, p2 sql.NullString
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT parent_id FROM collections WHERE id = ?`, c1).Scan(&p1)
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT parent_id FROM collections WHERE id = ?`, c2).Scan(&p2)
	if p1.String == c2 && p2.String == c1 {
		t.Fatalf("collections still contains cycle %s <-> %s after resolution", c1, c2)
	}
	if !p1.Valid || p1.String != c2 || p2.Valid {
		t.Fatalf("expected flipped acyclic tree C2(root) -> C1, got p1=%+v, p2=%+v", p1, p2)
	}

	// Even if a database manually contained a cycle, recursive DownloadCollectionAttachments must terminate (UNION).
	devRaw := newTestDevice(t, "cycle-cte")
	remRaw, _ := devRaw.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
	if err := devRaw.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, parent_id, name, position) VALUES (?, NULL, 'C1', 0), (?, ?, 'C2', 1)`, c1, c2, c1); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE collections SET parent_id = ? WHERE id = ?`, c2, c1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	tCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := devRaw.Engine.DownloadCollectionAttachments(tCtx, remRaw.ID, c1, true); err != nil {
		t.Fatalf("DownloadCollectionAttachments on cyclic rows failed or hung: %v", err)
	}
}
