package sync_test

import (
	"context"
	"database/sql"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestIncrementalExportAndCreatorOrderConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dev := newTestDevice(t, "inc-dev")

	t1 := int64(1700000000000)
	p1 := synctest.NewUUIDv7(t)
	p2 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, dev, p1, "Paper One", t1, false, []byte("%PDF-1.4\n1\n%%EOF\n"))
	synctest.SeedPaperWithPDF(t, dev, p2, "Paper Two", t1, false, []byte("%PDF-1.4\n2\n%%EOF\n"))

	rep1, err := armsync.Export(ctx, dev.DB.Writer(), armsync.ExportOptions{
		LibraryDir: dev.LibDir,
		Full:       true,
	})
	if err != nil {
		t.Fatalf("Export 1: %v", err)
	}
	if rep1.ExportedPapers != 2 {
		t.Fatalf("Export 1 ExportedPapers = %d, want 2", rep1.ExportedPapers)
	}

	// Modify only p2 after t1.
	t2 := t1 + 5000
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Paper Two Updated', updated_at = ? WHERE id = ?`, t2, p2)
		return err
	}); err != nil {
		t.Fatalf("update p2: %v", err)
	}

	rep2, err := armsync.Export(ctx, dev.DB.Writer(), armsync.ExportOptions{
		LibraryDir:     dev.LibDir,
		SinceUpdatedAt: t1 + 1,
	})
	if err != nil {
		t.Fatalf("Export 2: %v", err)
	}
	if rep2.ExportedPapers != 1 {
		t.Fatalf("incremental Export 2 ExportedPapers = %d, want 1", rep2.ExportedPapers)
	}

	// Verify 3-way creator order conflict when both sides reorder differently.
	basePaper := armsync.SyncPaper{
		ID: p1,
		Creators: []armsync.SyncCreator{
			{ID: "c1", Family: "A", Role: "author"},
			{ID: "c2", Family: "B", Role: "author"},
			{ID: "c3", Family: "C", Role: "author"},
		},
		UpdatedAt: t1,
	}
	localPaper := basePaper
	localPaper.Creators = []armsync.SyncCreator{
		{ID: "c2", Family: "B", Role: "author"},
		{ID: "c1", Family: "A", Role: "author"},
		{ID: "c3", Family: "C", Role: "author"},
	}
	localPaper.UpdatedAt = t1 + 1000

	remotePaper := basePaper
	remotePaper.Creators = []armsync.SyncCreator{
		{ID: "c3", Family: "C", Role: "author"},
		{ID: "c2", Family: "B", Role: "author"},
		{ID: "c1", Family: "A", Role: "author"},
	}
	remotePaper.UpdatedAt = t1 + 2000

	baseTree := &armsync.MapTreeReader{Files: map[string][]byte{
		armsync.PaperRelDir(p1) + "/paper.json": synctest.MustMarshalJSON(t, basePaper),
	}}
	localTree := &armsync.MapTreeReader{Files: map[string][]byte{
		armsync.PaperRelDir(p1) + "/paper.json": synctest.MustMarshalJSON(t, localPaper),
	}}
	remoteTree := &armsync.MapTreeReader{Files: map[string][]byte{
		armsync.PaperRelDir(p1) + "/paper.json": synctest.MustMarshalJSON(t, remotePaper),
	}}

	mergeRes, err := armsync.ThreeWayMerge(baseTree, localTree, remoteTree, "dev-a", "dev-b")
	if err != nil {
		t.Fatalf("ThreeWayMerge: %v", err)
	}
	mergedCreators := mergeRes.Snapshot.Papers[p1].Paper.Creators
	if len(mergedCreators) != 3 || mergedCreators[0].ID != "c3" || mergedCreators[1].ID != "c2" || mergedCreators[2].ID != "c1" {
		t.Fatalf("expected remote order (later updated_at) c3,c2,c1, got: %+v", mergedCreators)
	}
	if len(mergeRes.Conflicts) != 1 || mergeRes.Conflicts[0].Field != "creators_order_author" {
		t.Fatalf("expected creators_order_author conflict, got: %+v", mergeRes.Conflicts)
	}
}
