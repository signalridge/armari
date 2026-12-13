package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestThreeWayMerge_SameNameSameSHAAttachmentsGetDistinctPaths(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDir := openSyncTestDB(t)

	paperID := newUUIDv7(t)
	attLocalID := newUUIDv7(t)
	attRemoteID := newUUIDv7(t)
	now := time.Now().UnixMilli()

	pdfBytes := []byte("%PDF-1.4\nidentical-pdf-fetched-on-two-devices\n%%EOF\n")
	sum := sha256.Sum256(pdfBytes)
	shaHex := hex.EncodeToString(sum[:])

	relPath := path.Join(PaperRelDir(paperID), "paper.pdf")
	fullPath := filepath.Join(libDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir paper dir: %v", err)
	}
	if err := os.WriteFile(fullPath, pdfBytes, 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	makeTree := func(atts []SyncAttachment, updatedAt int64) *MapTreeReader {
		p := SyncPaper{
			ID:          paperID,
			Status:      model.StatusOK,
			Type:        "article",
			Title:       "Dual-Fetched Paper",
			ReadStatus:  model.ReadUnread,
			AddedAt:     now,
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

	baseTree := makeTree(nil, now)
	localTree := makeTree([]SyncAttachment{{
		ID:          attLocalID,
		Role:        "main",
		LinkMode:    model.LinkManaged,
		Path:        relPath,
		ContentType: "application/pdf",
		SHA256:      shaHex,
		Size:        int64(len(pdfBytes)),
		AddedAt:     now + 10,
	}}, now+10)
	remoteTree := makeTree([]SyncAttachment{{
		ID:          attRemoteID,
		Role:        "main",
		LinkMode:    model.LinkManaged,
		Path:        relPath,
		ContentType: "application/pdf",
		SHA256:      shaHex,
		Size:        int64(len(pdfBytes)),
		AddedAt:     now + 20,
	}}, now+20)

	mergeRes, err := ThreeWayMerge(baseTree, localTree, remoteTree, "dev-a", "dev-b")
	if err != nil {
		t.Fatalf("ThreeWayMerge: %v", err)
	}
	bundle := mergeRes.Snapshot.Papers[paperID]
	if bundle == nil || len(bundle.Paper.Attachments) != 2 {
		t.Fatalf("expected 2 merged attachments, got %+v", bundle)
	}
	p0 := bundle.Paper.Attachments[0].Path
	p1 := bundle.Paper.Attachments[1].Path
	if p0 == p1 {
		t.Fatalf("merged attachments collided on identical path %q", p0)
	}

	// Real SQLite Import must succeed without violating attachments_path UNIQUE index.
	if _, err := Import(ctx, db.Writer(), mergeRes.Snapshot, ImportOptions{
		LibraryDir:     libDir,
		IncludePrivate: true,
	}); err != nil {
		t.Fatalf("Import failed on merged same-name same-SHA attachments: %v", err)
	}

	var count int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE paper_id = ?`, paperID).Scan(&count); err != nil {
		t.Fatalf("count attachments: %v", err)
	}
	if count != 2 {
		t.Fatalf("imported attachment count = %d, want 2", count)
	}
}
