package ops

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestBulkOpsExceedingSQLiteBindVariableLimit(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	const total = 33000 // Exceeds modernc SQLite MAX_VARIABLE_NUMBER (32766).
	const colID = "01900000-0000-7000-7000-000000000001"
	ids := make([]string, total)

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO collections (id, name, position, default_private, revision)
			VALUES (?, 'BulkCol', 0, 0, 1)
		`, colID); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO papers (
				id, seq, status, type, title, abstract, venue, venue_short,
				rating, flagged, private, read_status, extra, field_sources,
				added_at, updated_at, deleted_at
			) VALUES (?, ?, 'ok', 'article', ?, '', '', '', 0, 0, 0, 'unread', '{}', '{}', 1000, 1000, NULL)
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := range total {
			id := fmt.Sprintf("01900000-0000-7000-8000-%012d", i+1)
			ids[i] = id
			if _, err := stmt.ExecContext(ctx, id, i+1, fmt.Sprintf("Paper %d", i+1)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed %d papers: %v", total, err)
	}

	// 1. loadPaperPlanTargetsTx on >32766 IDs.
	targets, err := withReadTx(ctx, db.Reader(), func(tx *sql.Tx) ([]paperPlanTarget, error) {
		return loadPaperPlanTargetsTx(ctx, tx, ids)
	})
	if err != nil {
		t.Fatalf("loadPaperPlanTargetsTx(%d): %v", total, err)
	}
	if len(targets) != total {
		t.Fatalf("loadPaperPlanTargetsTx count = %d, want %d", len(targets), total)
	}

	// 2. computeNetCollectionMembershipIDsTx on >32766 IDs.
	var netIDs []string
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var cerr error
		netIDs, cerr = computeNetCollectionMembershipIDsTx(ctx, tx, colID, ids, true)
		return cerr
	}); err != nil {
		t.Fatalf("computeNetCollectionMembershipIDsTx(%d): %v", total, err)
	}
	if len(netIDs) != total {
		t.Fatalf("netIDs = %d, want %d", len(netIDs), total)
	}

	// 3. handleComparisonGet with scope {All: true} over >32766 papers.
	owner := op.Caller{
		Transport: op.TransportDesktop,
		Locality:  op.LocalityLocal,
		Principal: "local",
		Scopes: map[op.AuthScope]bool{
			op.ScopeRead:    true,
			op.ScopeWrite:   true,
			op.ScopeContent: true,
		},
		AllowPrivate: true,
		AllowTrash:   true,
	}
	extSvc, err := extract.NewService(db, extract.ServiceConfig{})
	if err != nil {
		t.Fatalf("extract.NewService: %v", err)
	}
	if err := extSvc.EnsureBuiltinSchemas(ctx); err != nil {
		t.Fatalf("EnsureBuiltinSchemas: %v", err)
	}
	cmpOut, err := handleComparisonGet(ctx, ExtractDeps{
		DB:      db,
		Extract: extSvc,
	}, owner, ComparisonGetIn{
		Scope: op.Scope{All: true},
		Page:  op.Page{Limit: 10},
	})
	if err != nil {
		t.Fatalf("handleComparisonGet(%d papers): %v", total, err)
	}
	if cmpOut.Total != total || len(cmpOut.Data) != 10 {
		t.Fatalf("handleComparisonGet got total=%d data=%d, want total=%d data=10", cmpOut.Total, len(cmpOut.Data), total)
	}

	// 4. Mark all 33000 papers trashed and run paper.purge dry-run + execute.
	if _, err := db.Writer().ExecContext(ctx, `UPDATE papers SET deleted_at = 2000`); err != nil {
		t.Fatalf("trash all papers: %v", err)
	}
	var evictedSeqs []int64
	pDeps := PaperDeps{
		CommonDeps: CommonDeps{
			DB: db,
			DeleteVectors: func(chunkIDs []int64) {
				evictedSeqs = append(evictedSeqs, chunkIDs...)
			},
		},
		DB: db,
	}
	dryOut, err := handlePaperPurge(ctx, pDeps, owner, PaperPurgeIn{
		EmptyTrash: true,
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("handlePaperPurge dry-run(%d papers): %v", total, err)
	}
	if dryOut.PlanToken == "" {
		t.Fatalf("handlePaperPurge dry-run returned empty PlanToken")
	}
	execOut, err := handlePaperPurge(ctx, pDeps, owner, PaperPurgeIn{
		EmptyTrash: true,
		PlanToken:  dryOut.PlanToken,
	})
	if err != nil {
		t.Fatalf("handlePaperPurge execute(%d papers): %v", total, err)
	}
	if len(execOut.PurgedPaperIDs) != total {
		t.Fatalf("handlePaperPurge PurgedPaperIDs = %d, want %d", len(execOut.PurgedPaperIDs), total)
	}
	if len(evictedSeqs) != total {
		t.Fatalf("handlePaperPurge evicted vector seqs = %d, want %d", len(evictedSeqs), total)
	}
}

type countingRowQueryer struct {
	inner   rowQueryer
	queries int
}

func (c *countingRowQueryer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.queries++
	return c.inner.QueryContext(ctx, query, args...)
}

func (c *countingRowQueryer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.queries++
	return c.inner.QueryRowContext(ctx, query, args...)
}

func TestLoadCiteEntriesBatchLoadsAndPreservesOrderAndExtra(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	const n = 20
	ids := make([]string, n)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO creators (id, family, given) VALUES ('c1', 'Turing', 'Alan')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES ('t1', 'ml')`); err != nil {
			return err
		}
		for i := range n {
			id := fmt.Sprintf("01900000-0000-7000-6000-%012d", i+1)
			ids[i] = id
			pType := "article"
			extra := `{}`
			if i == 0 {
				pType = "other"
				extra = `{"bib_type":"webpage"}`
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers (
					id, seq, status, type, title, abstract, venue, venue_short,
					rating, flagged, private, read_status, extra, field_sources,
					added_at, updated_at
				) VALUES (?, ?, 'ok', ?, ?, '', '', '', 0, 0, 0, 'unread', ?, '{}', 1000, 1000)
			`, id, i+1, pType, fmt.Sprintf("Cite Paper %d", i+1), extra); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, 'c1', 'author', 0)
			`, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO paper_tags (paper_id, tag_id, source) VALUES (?, 't1', 'user')
			`, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed cite papers: %v", err)
	}

	// Pass IDs in reversed order to verify caller order is preserved.
	reversed := make([]string, n)
	for i := range n {
		reversed[i] = ids[n-1-i]
	}

	var cq *countingRowQueryer
	entries, err := withReadTx(ctx, db.Reader(), func(tx *sql.Tx) ([]cite.Entry, error) {
		cq = &countingRowQueryer{inner: tx}
		return loadCiteEntriesForIDsTx(ctx, cq, reversed)
	})
	if err != nil {
		t.Fatalf("loadCiteEntriesForIDsTx: %v", err)
	}
	if len(entries) != n {
		t.Fatalf("len(entries) = %d, want %d", len(entries), n)
	}
	for i := range n {
		if entries[i].ID != reversed[i] {
			t.Fatalf("entry[%d].ID = %s, want %s", i, entries[i].ID, reversed[i])
		}
		if len(entries[i].Creators) != 1 || entries[i].Creators[0].Family != "Turing" {
			t.Fatalf("entry[%d] creators = %+v, want Turing", i, entries[i].Creators)
		}
		if len(entries[i].Keywords) != 1 || entries[i].Keywords[0] != "ml" {
			t.Fatalf("entry[%d] keywords = %+v, want [ml]", i, entries[i].Keywords)
		}
	}
	// Last element in reversed is ids[0], which has extra.bib_type="webpage".
	if entries[n-1].Type != cite.TypeWebpage {
		t.Fatalf("entries[%d].Type = %q, want %q", n-1, entries[n-1].Type, cite.TypeWebpage)
	}
	// Batch loading 20 papers must issue O(1) queries (3: papers, creators, tags), not 6*N=120.
	if cq.queries > 5 {
		t.Fatalf("loadCiteEntriesForIDsTx issued %d queries for %d papers, want <= 5 (batch load)", cq.queries, n)
	}
}
