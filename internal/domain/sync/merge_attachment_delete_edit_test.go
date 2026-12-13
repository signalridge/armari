package sync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestThreeWayMerge_AttachmentDeleteVsEditPreservesModifiedSurvivor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	shaHex := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}

	makeTree := func(t *testing.T, paperID string, atts []SyncAttachment, updatedAt int64) *MapTreeReader {
		t.Helper()
		p := SyncPaper{
			ID:          paperID,
			Status:      model.StatusOK,
			Type:        "article",
			Title:       "Attachment Delete vs Edit Paper",
			ReadStatus:  model.ReadUnread,
			AddedAt:     1000,
			UpdatedAt:   updatedAt,
			Attachments: atts,
		}
		b, err := MarshalDeterministicJSON(p)
		if err != nil {
			t.Fatalf("marshal paper: %v", err)
		}
		return &MapTreeReader{
			Files: map[string][]byte{
				path.Join(PaperRelDir(paperID), "paper.json"): b,
			},
		}
	}

	t.Run("local replaced and remote deleted preserves local file and records conflict", func(t *testing.T) {
		t.Parallel()
		db, libDir := openSyncTestDB(t)
		paperID := newUUIDv7(t)
		attID := newUUIDv7(t)
		now := time.Now().UnixMilli()

		origBytes := []byte("%PDF-1.4\noriginal-content\n%%EOF\n")
		replBytes := []byte("%PDF-1.4\nlocally-relinked-replacement-pdf\n%%EOF\n")
		origSHA := shaHex(origBytes)
		replSHA := shaHex(replBytes)

		relPath := path.Join(PaperRelDir(paperID), "paper.pdf")
		fullPath := filepath.Join(libDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatalf("mkdir paper dir: %v", err)
		}
		if err := os.WriteFile(fullPath, replBytes, 0o600); err != nil {
			t.Fatalf("write replacement pdf: %v", err)
		}

		// Seed local DB with the remote and locally replaced attachment row.
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO remotes (id, kind, url, branch, options, enabled, created_at)
				VALUES ('rem-1', 'git', 'file:///tmp/rem-1', 'main', '{}', 1, ?)
			`, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
				VALUES (?, 1, 'ok', 'article', 'Attachment Delete vs Edit Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
			`, paperID, now, now+10); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
			`, attID, paperID, relPath, replSHA, int64(len(replBytes)), now+10, now)
			return err
		}); err != nil {
			t.Fatalf("seed local db: %v", err)
		}

		baseAtt := SyncAttachment{
			ID:          attID,
			Role:        "main",
			LinkMode:    model.LinkManaged,
			Path:        relPath,
			ContentType: "application/pdf",
			SHA256:      origSHA,
			Size:        int64(len(origBytes)),
			AddedAt:     now,
		}
		localAtt := baseAtt
		localAtt.SHA256 = replSHA
		localAtt.Size = int64(len(replBytes))

		baseTree := makeTree(t, paperID, []SyncAttachment{baseAtt}, now)
		localTree := makeTree(t, paperID, []SyncAttachment{localAtt}, now+10)
		remoteTree := makeTree(t, paperID, nil, now+20)

		mergeRes, err := ThreeWayMerge(baseTree, localTree, remoteTree, "dev-local", "dev-remote")
		if err != nil {
			t.Fatalf("ThreeWayMerge: %v", err)
		}

		bundle := mergeRes.Snapshot.Papers[paperID]
		if bundle == nil || len(bundle.Paper.Attachments) != 1 {
			t.Fatalf("expected 1 preserved local attachment, got %+v", bundle)
		}
		if bundle.Paper.Attachments[0].ID != attID || bundle.Paper.Attachments[0].SHA256 != replSHA {
			t.Fatalf("unexpected merged attachment: %+v", bundle.Paper.Attachments[0])
		}

		var foundConflict bool
		for _, c := range mergeRes.Conflicts {
			if c.Entity == "attachment" && c.EntityID == attID && c.Field == "deleted" && c.DiscardedFrom == "dev-remote" {
				foundConflict = true
			}
		}
		if !foundConflict {
			t.Fatalf("expected attachment deleted conflict from dev-remote, got %+v", mergeRes.Conflicts)
		}

		// Import into SQLite + disk cleanup (and verify journal would not delete it).
		var removedFiles []MaterializationRemoveFile
		if _, err := Import(ctx, db.Writer(), mergeRes.Snapshot, ImportOptions{
			LibraryDir:     libDir,
			RemoteID:       "rem-1",
			IncludePrivate: true,
			Conflicts:      mergeRes.Conflicts,
			PostImportPlanTx: func(_ *sql.Tx, removedManaged []MaterializationRemoveFile, _ []string, _, _ map[string]bool) error {
				removedFiles = append(removedFiles, removedManaged...)
				return nil
			},
		}); err != nil {
			t.Fatalf("Import: %v", err)
		}
		if len(removedFiles) != 0 {
			t.Fatalf("expected no managed files scheduled for removal, got %+v", removedFiles)
		}

		var dbSHA string
		if err := db.Reader().QueryRowContext(ctx, `SELECT sha256 FROM attachments WHERE id = ?`, attID).Scan(&dbSHA); err != nil {
			t.Fatalf("preserved attachment row missing from SQLite: %v", err)
		}
		if dbSHA != replSHA {
			t.Fatalf("SQLite attachment sha256 = %q, want %q", dbSHA, replSHA)
		}

		gotBytes, err := os.ReadFile(fullPath)
		if err != nil {
			t.Fatalf("replacement managed file missing from disk: %v", err)
		}
		if !bytes.Equal(gotBytes, replBytes) {
			t.Fatalf("replacement managed file content mutated")
		}

		// Resolving the delete/edit conflict by choosing "discarded" (accept peer delete)
		// must remove the attachment row and its managed file cleanly.
		eng, err := NewEngine(EngineOptions{DB: db, LibraryDir: libDir})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		var conflictID int64
		if err := db.Reader().QueryRowContext(ctx, `SELECT id FROM sync_conflicts WHERE entity = 'attachment' AND entity_id = ? AND field = 'deleted'`, attID).Scan(&conflictID); err != nil {
			t.Fatalf("find recorded conflict: %v", err)
		}
		if err := eng.ResolveConflict(ctx, conflictID, "discarded"); err != nil {
			t.Fatalf("ResolveConflict(discarded): %v", err)
		}
		var remaining int
		if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE id = ?`, attID).Scan(&remaining); err != nil {
			t.Fatalf("count attachments: %v", err)
		}
		if remaining != 0 {
			t.Fatalf("attachment still exists after ResolveConflict(discarded)")
		}
		if _, err := os.Stat(fullPath); !os.IsNotExist(err) {
			t.Fatalf("managed file still exists after ResolveConflict(discarded): err=%v", err)
		}
	})

	t.Run("remote replaced and local deleted preserves remote file and records conflict", func(t *testing.T) {
		t.Parallel()
		db, libDir := openSyncTestDB(t)
		paperID := newUUIDv7(t)
		attID := newUUIDv7(t)
		now := time.Now().UnixMilli()

		origBytes := []byte("%PDF-1.4\noriginal-content\n%%EOF\n")
		replBytes := []byte("%PDF-1.4\nremotely-replaced-pdf\n%%EOF\n")
		origSHA := shaHex(origBytes)
		replSHA := shaHex(replBytes)

		relPath := path.Join(PaperRelDir(paperID), "paper.pdf")
		stageDir := t.TempDir()
		stagedPath := filepath.Join(stageDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(stagedPath), 0o755); err != nil {
			t.Fatalf("mkdir staged: %v", err)
		}
		if err := os.WriteFile(stagedPath, replBytes, 0o600); err != nil {
			t.Fatalf("write staged pdf: %v", err)
		}

		// Local DB has remote and paper without attachment (user deleted it locally).
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO remotes (id, kind, url, branch, options, enabled, created_at)
				VALUES ('rem-2', 'git', 'file:///tmp/rem-2', 'main', '{}', 1, ?)
			`, now); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
				VALUES (?, 1, 'ok', 'article', 'Attachment Delete vs Edit Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
			`, paperID, now, now+10)
			return err
		}); err != nil {
			t.Fatalf("seed local db: %v", err)
		}

		baseAtt := SyncAttachment{
			ID:          attID,
			Role:        "main",
			LinkMode:    model.LinkManaged,
			Path:        relPath,
			ContentType: "application/pdf",
			SHA256:      origSHA,
			Size:        int64(len(origBytes)),
			AddedAt:     now,
		}
		remoteAtt := baseAtt
		remoteAtt.SHA256 = replSHA
		remoteAtt.Size = int64(len(replBytes))

		baseTree := makeTree(t, paperID, []SyncAttachment{baseAtt}, now)
		localTree := makeTree(t, paperID, nil, now+10)
		remoteTree := makeTree(t, paperID, []SyncAttachment{remoteAtt}, now+20)

		mergeRes, err := ThreeWayMerge(baseTree, localTree, remoteTree, "dev-local", "dev-remote")
		if err != nil {
			t.Fatalf("ThreeWayMerge: %v", err)
		}

		bundle := mergeRes.Snapshot.Papers[paperID]
		if bundle == nil || len(bundle.Paper.Attachments) != 1 {
			t.Fatalf("expected 1 preserved remote attachment, got %+v", bundle)
		}
		if bundle.Paper.Attachments[0].ID != attID || bundle.Paper.Attachments[0].SHA256 != replSHA {
			t.Fatalf("unexpected merged attachment: %+v", bundle.Paper.Attachments[0])
		}
		var foundCopy bool
		for _, cp := range mergeRes.AttachmentCopies {
			if cp.AttachmentID == attID && cp.SourceSide == "remote" && cp.TargetPath == relPath {
				foundCopy = true
			}
		}
		if !foundCopy {
			t.Fatalf("expected AttachmentCopyInstruction from remote for %s, got %+v", attID, mergeRes.AttachmentCopies)
		}

		var foundConflict bool
		for _, c := range mergeRes.Conflicts {
			if c.Entity == "attachment" && c.EntityID == attID && c.Field == "deleted" && c.DiscardedFrom == "dev-local" {
				foundConflict = true
			}
		}
		if !foundConflict {
			t.Fatalf("expected attachment deleted conflict from dev-local, got %+v", mergeRes.Conflicts)
		}

		plan := MaterializationPlan{
			Revision: "rev-remote-survive",
			Copies: []MaterializationCopy{{
				TargetRel:      relPath,
				StagedRel:      relPath,
				ExpectedSHA256: replSHA,
			}},
		}
		if _, err := Import(ctx, db.Writer(), mergeRes.Snapshot, ImportOptions{
			LibraryDir:         libDir,
			RemoteID:           "rem-2",
			IncludePrivate:     true,
			Conflicts:          mergeRes.Conflicts,
			DeferDiskCleanup:   true,
			StagedManagedFiles: map[string]string{relPath: stagedPath},
			PostImportPlanTx: func(tx *sql.Tx, removedManaged []MaterializationRemoveFile, _ []string, _, _ map[string]bool) error {
				plan.RemoveFiles = DedupeRemoveFiles(removedManaged)
				return WriteMaterializationJournalTx(ctx, tx, "rem-2", stageDir, plan, now+30)
			},
		}); err != nil {
			t.Fatalf("Import: %v", err)
		}
		if err := ReplayMaterializationJournal(ctx, db, "rem-2", libDir); err != nil {
			t.Fatalf("ReplayMaterializationJournal: %v", err)
		}

		fullPath := filepath.Join(libDir, filepath.FromSlash(relPath))
		gotBytes, err := os.ReadFile(fullPath)
		if err != nil {
			t.Fatalf("remote replacement managed file missing from disk: %v", err)
		}
		if !bytes.Equal(gotBytes, replBytes) {
			t.Fatalf("materialized remote replacement content mismatch")
		}
	})

	t.Run("unmodified attachment deleted on one side is cleanly deleted without conflict", func(t *testing.T) {
		t.Parallel()
		paperID := newUUIDv7(t)
		attID := newUUIDv7(t)
		now := time.Now().UnixMilli()
		origBytes := []byte("%PDF-1.4\nunchanged\n%%EOF\n")
		baseAtt := SyncAttachment{
			ID:          attID,
			Role:        "main",
			LinkMode:    model.LinkManaged,
			Path:        path.Join(PaperRelDir(paperID), "paper.pdf"),
			ContentType: "application/pdf",
			SHA256:      shaHex(origBytes),
			Size:        int64(len(origBytes)),
			AddedAt:     now,
		}
		baseTree := makeTree(t, paperID, []SyncAttachment{baseAtt}, now)
		localTree := makeTree(t, paperID, []SyncAttachment{baseAtt}, now)
		remoteTree := makeTree(t, paperID, nil, now+10)

		mergeRes, err := ThreeWayMerge(baseTree, localTree, remoteTree, "dev-local", "dev-remote")
		if err != nil {
			t.Fatalf("ThreeWayMerge: %v", err)
		}
		if len(mergeRes.Snapshot.Papers[paperID].Paper.Attachments) != 0 {
			t.Fatalf("expected unmodified attachment to be deleted, got %+v", mergeRes.Snapshot.Papers[paperID].Paper.Attachments)
		}
		if len(mergeRes.Conflicts) != 0 {
			t.Fatalf("expected no conflicts for clean delete, got %+v", mergeRes.Conflicts)
		}
	})
}
