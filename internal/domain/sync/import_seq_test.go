package sync

import (
	"context"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestImportPaperSeqNotReusedAfterHardDelete(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	const (
		p1ID = "01900000-0000-7000-8000-000000000001"
		p2ID = "01900000-0000-7000-8000-000000000002"
		p3ID = "01900000-0000-7000-8000-000000000003"
	)

	makeBundle := func(id, title string) *SyncPaperBundle {
		return &SyncPaperBundle{
			Paper: SyncPaper{
				ID:         id,
				Status:     model.StatusOK,
				Type:       "article",
				Title:      title,
				ReadStatus: model.ReadUnread,
				AddedAt:    1000,
				UpdatedAt:  1000,
			},
		}
	}

	snap1 := &SyncDirSnapshot{
		Papers: map[string]*SyncPaperBundle{
			p1ID: makeBundle(p1ID, "Imported One"),
			p2ID: makeBundle(p2ID, "Imported Two"),
		},
	}
	if _, err := Import(ctx, db.Writer(), snap1, ImportOptions{LibraryDir: libDir, IncludePrivate: true}); err != nil {
		t.Fatalf("first Import: %v", err)
	}

	var p2Seq int64
	if err := db.Reader().QueryRowContext(ctx, `SELECT seq FROM papers WHERE id = ?`, p2ID).Scan(&p2Seq); err != nil {
		t.Fatalf("read p2 seq: %v", err)
	}

	// Hard-delete the highest-seq paper (simulating purge or merge).
	if _, err := db.Writer().ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p2ID); err != nil {
		t.Fatalf("hard-delete p2: %v", err)
	}

	snap2 := &SyncDirSnapshot{
		Papers: map[string]*SyncPaperBundle{
			p1ID: makeBundle(p1ID, "Imported One"),
			p3ID: makeBundle(p3ID, "Imported Three"),
		},
	}
	if _, err := Import(ctx, db.Writer(), snap2, ImportOptions{LibraryDir: libDir, IncludePrivate: true}); err != nil {
		t.Fatalf("second Import: %v", err)
	}

	var p3Seq int64
	if err := db.Reader().QueryRowContext(ctx, `SELECT seq FROM papers WHERE id = ?`, p3ID).Scan(&p3Seq); err != nil {
		t.Fatalf("read p3 seq: %v", err)
	}
	if p3Seq <= p2Seq {
		t.Fatalf("imported p3.seq = %d reused deleted p2.seq = %d; want > %d", p3Seq, p2Seq, p2Seq)
	}
}
