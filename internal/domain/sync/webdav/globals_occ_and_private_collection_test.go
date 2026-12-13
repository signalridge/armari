package webdav

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_RemoteCollectionDeletePreservesPrivateMemberships verifies that when
// a peer deletes a collection (including a parent of a nested collection),
// importCollections preserves the collection and its ancestors for local
// private=1 papers while still removing non-private memberships per §19.6.
func TestSync_RemoteCollectionDeletePreservesPrivateMemberships(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	devA := newTestDevice(t, "priv-col-A")
	devB := newTestDevice(t, "priv-col-B")
	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u", IncludePrivate: false},
	}, "p")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u", IncludePrivate: false},
	}, "p")

	t0 := time.Now().UTC().UnixMilli()
	pPub := synctest.NewUUIDv7(t)
	colParent := synctest.NewUUIDv7(t)
	colChild := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, pPub, "Public Paper", t0, false, []byte("%PDF-1.4\npub\n%%EOF\n"))
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, name, position) VALUES (?, 'Parent Folder', 0)`, colParent); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, parent_id, name, position) VALUES (?, ?, 'Child Folder', 0)`, colChild, colParent); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id, origin) VALUES (?, ?, 'user')`, colChild, pPub)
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

	// On Peer B, create a local private=1 paper and file it in colChild.
	pPriv := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devB, pPriv, "Local Private Paper", t0+1000, true, []byte("%PDF-1.4\npriv\n%%EOF\n"))
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id, origin) VALUES (?, ?, 'user')`, colChild, pPriv)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Peer A deletes colParent (cascading colChild) remotely and pushes.
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM collections WHERE id = ?`, colParent)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Peer B syncs: private paper's membership (and colChild + colParent) MUST
	// survive, while pPub's membership in colChild MUST be removed per §19.6.
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("devB Sync after remote collection delete: %v", err)
	}
	var privMembership, pubMembership int
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM collection_papers WHERE collection_id = ? AND paper_id = ?`, colChild, pPriv).Scan(&privMembership)
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM collection_papers WHERE collection_id = ? AND paper_id = ?`, colChild, pPub).Scan(&pubMembership)
	if privMembership != 1 {
		t.Fatalf("expected private paper membership in deleted collection to be preserved, got %d", privMembership)
	}
	if pubMembership != 0 {
		t.Fatalf("expected non-private paper membership in remotely deleted collection to be removed, got %d", pubMembership)
	}
}
