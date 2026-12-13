package webdav

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_WebDAVFollowupRetained412PreservesConcurrentPeerChanges verifies
// that when publishRetainedFollowupManifest hits HTTP 412 because a peer
// concurrently committed an unimported manifest M3:
//   - (a) on the re-based M4 PUT path (M4.PrevRevision == M3.Revision != M2.Revision), and
//   - (b) on the already-equal early-return path (even when M3.PrevRevision == M2.Revision),
//
// runWebDAVSync keeps committedManifest / sync_webdav_state / remotes.last_sync_rev
// at the imported M2 revision so the next Sync sees remoteChanged == true,
// 3-way merges M3 cleanly, and never wipes concurrent peer papers or updates.
func TestSync_WebDAVFollowupRetained412PreservesConcurrentPeerChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	run := func(t *testing.T, onDemand, earlyReturnEqual bool) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "dav-412-A")
		devB := newTestDevice(t, "dav-412-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u"},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: onDemand},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pToRemove := synctest.NewUUIDv7(t)
		pShared := synctest.NewUUIDv7(t)
		pdfStay := []byte("%PDF-1.4\nshared-stay\n%%EOF\n")
		sumStay := sha256.Sum256(pdfStay)
		shaStay := hex.EncodeToString(sumStay[:])
		synctest.SeedPaperWithPDF(t, devA, pToRemove, "Paper To Remove", t0, false, []byte("%PDF-1.4\nremove-me\n%%EOF\n"))
		synctest.SeedPaperWithPDF(t, devA, pShared, "Initial Shared Title", t0+10, false, pdfStay)

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A hard-deletes pToRemove and syncs M2.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, pToRemove)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		resA2, err := devA.Engine.Sync(ctx, remA.ID)
		if err != nil {
			t.Fatal(err)
		}

		// While Peer B is in flight pulling M2 (after_stage_before_import),
		// Peer A adds pFromA and edits pShared, committing M3 on WebDAV.
		pFromA := synctest.NewUUIDv7(t)
		peerAPushedConcurrently := false
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_stage_before_import" && !peerAPushedConcurrently {
				peerAPushedConcurrently = true
				synctest.SeedPaperWithPDF(t, devA, pFromA, "Concurrent Paper From Peer A", t0+5000, false, []byte("%PDF-1.4\nfrom-peer-a\n%%EOF\n"))
				if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Updated By Peer A', updated_at = ? WHERE id = ?`, t0+6000, pShared)
					return err
				}); err != nil {
					return err
				}
				if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
					return err
				}
				if earlyReturnEqual {
					// Adjust M3 on the server so M3.Retained[devB] already matches
					// devB's post-Import actualRetained ([shaStay]) while M3 still
					// has PrevRevision == M2.Revision and unimported M3.Files!
					// This forces publishRetainedFollowupManifest's 412 retry into
					// the "already equal" early-return path (didPut == false).
					dav.Mu.Lock()
					var m3 Manifest
					if err := json.Unmarshal(dav.Files[ManifestName], &m3); err != nil {
						dav.Mu.Unlock()
						return err
					}
					if m3.Retained == nil {
						m3.Retained = make(map[string][]string)
					}
					m3.Retained[devB.Engine.DeviceID()] = []string{shaStay}
					raw, err := armsync.MarshalDeterministicJSON(m3)
					if err != nil {
						dav.Mu.Unlock()
						return err
					}
					dav.Files[ManifestName] = raw
					dav.Seq++
					dav.Etags[ManifestName] = `"m3-early-return"`
					dav.Mu.Unlock()
				}
			}
			return nil
		})

		resB1, err := devB.Engine.Sync(ctx, remB.ID)
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if err != nil {
			t.Fatalf("devB Sync #1 failed: %v", err)
		}
		if !peerAPushedConcurrently {
			t.Fatal("expected concurrent Peer A push hook to run")
		}
		if earlyReturnEqual && resB1.Pushed {
			t.Fatalf("expected Pushed=false on early-return follow-up path")
		}
		if resB1.Revision != resA2.Revision {
			t.Fatalf("expected devB Sync #1 revision to stay at imported M2 (%s), got %s", resA2.Revision, resB1.Revision)
		}

		// Peer B Sync #2 and Peer A Sync #3 must converge with pFromA and pShared intact.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync #2 failed: %v", err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA Sync #3 failed: %v", err)
		}

		var bHasFromA, aHasFromA int
		var bTitle, aTitle string
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromA).Scan(&bHasFromA)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromA).Scan(&aHasFromA)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pShared).Scan(&bTitle)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pShared).Scan(&aTitle)

		if bHasFromA != 1 || aHasFromA != 1 {
			t.Fatalf("DATA LOSS (onDemand=%v earlyReturn=%v): pFromA wiped! bHasFromA=%d aHasFromA=%d",
				onDemand, earlyReturnEqual, bHasFromA, aHasFromA)
		}
		if bTitle != "Updated By Peer A" || aTitle != "Updated By Peer A" {
			t.Fatalf("LOST UPDATE (onDemand=%v earlyReturn=%v): pShared reverted! bTitle=%q aTitle=%q",
				onDemand, earlyReturnEqual, bTitle, aTitle)
		}
	}

	t.Run("rebased_followup_ondemand_false", func(t *testing.T) { run(t, false, false) })
	t.Run("rebased_followup_ondemand_true", func(t *testing.T) { run(t, true, false) })
	t.Run("early_return_already_equal_ondemand_false", func(t *testing.T) { run(t, false, true) })
	t.Run("early_return_already_equal_ondemand_true", func(t *testing.T) { run(t, true, true) })
}
