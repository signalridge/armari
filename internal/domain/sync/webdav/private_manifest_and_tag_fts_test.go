package webdav

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_WebDAVUnchangedRemoteWithToggledIncludePrivatePreservesRemotePrivatePaper
// verifies that when a user previously synced a private paper with
// IncludePrivate=true and then toggles both IncludePrivate=false on the remote
// and private=0 locally with no remote revision change (!remoteChanged), WebDAV
// treats the remote private paper via FindOpaqueRemotePrivatePaperIDs (matching
// Git) instead of populating transitionedRemotePrivateIDs while mergeRes==nil
// and corrupting the remote manifest by dropping the paper's PDF and flipping
// remote paper.json to private=false.
func TestSync_WebDAVUnchangedRemoteWithToggledIncludePrivatePreservesRemotePrivatePaper(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	dev := newTestDevice(t, "dav-toggle-priv")
	rem, err := dev.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u", IncludePrivate: true},
	}, "p")
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().UnixMilli()
	pPriv := synctest.NewUUIDv7(t)
	pPub := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, dev, pPriv, "Originally Private Paper", t0, true, []byte("%PDF-1.4\ntoggle-priv-pdf\n%%EOF\n"))
	synctest.SeedPaperWithPDF(t, dev, pPub, "Public Paper", t0+10, false, []byte("%PDF-1.4\ntoggle-pub-pdf\n%%EOF\n"))

	// Sync #1 with IncludePrivate=true pushes pPriv (private=true + PDF) and pPub.
	if _, err := dev.Engine.Sync(ctx, rem.ID); err != nil {
		t.Fatalf("Sync #1 (IncludePrivate=true): %v", err)
	}

	var privPDFRel, privPDFSHA string
	if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT path, sha256 FROM attachments WHERE paper_id = ?`, pPriv).Scan(&privPDFRel, &privPDFSHA); err != nil {
		t.Fatalf("query pPriv attachment path: %v", err)
	}
	privPaperJSONRel := path.Join(armsync.PaperRelDir(pPriv), "paper.json")

	// Toggle IncludePrivate=false on the remote AND flip pPriv locally to private=0,
	// with zero remote changes (!remoteChanged).
	includePriv := false
	if _, err := dev.Engine.UpdateRemote(ctx, rem.ID, armsync.RemoteUpdatePatch{IncludePrivate: &includePriv}); err != nil {
		t.Fatalf("UpdateRemote IncludePrivate=false: %v", err)
	}
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 0, updated_at = ? WHERE id = ?`, t0+2000, pPriv)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Sync #2 with !remoteChanged must preserve pPriv's remote private=true metadata
	// and PDF entry verbatim in the manifest (matching git_sync.go).
	if _, err := dev.Engine.Sync(ctx, rem.ID); err != nil {
		t.Fatalf("Sync #2 (!remoteChanged, IncludePrivate=false): %v", err)
	}

	dav.Mu.Lock()
	manifestBytes := append([]byte(nil), dav.Files[ManifestName]...)
	dav.Mu.Unlock()
	var m Manifest
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		t.Fatalf("unmarshal remote manifest: %v", err)
	}
	pdfEntry, hasPDF := m.Files[privPDFRel]
	if !hasPDF || strings.TrimSpace(pdfEntry.SHA256) == "" {
		t.Fatalf("remote manifest dropped private paper PDF %q on !remoteChanged sync; files=%v", privPDFRel, armsync.SortedMapKeys(m.Files))
	}
	pjEntry, hasPJ := m.Files[privPaperJSONRel]
	if !hasPJ || strings.TrimSpace(pjEntry.SHA256) == "" {
		t.Fatalf("remote manifest missing %q", privPaperJSONRel)
	}
	objPath, err := webdavObjectPath(pjEntry.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	dav.Mu.Lock()
	pjBytes := append([]byte(nil), dav.Files[objPath]...)
	dav.Mu.Unlock()
	var remotePaper armsync.SyncPaper
	if err := json.Unmarshal(pjBytes, &remotePaper); err != nil {
		t.Fatalf("unmarshal remote paper.json: %v", err)
	}
	if !remotePaper.Private {
		t.Fatalf("remote paper.json flipped private=false on !remoteChanged sync (expected private=true preserved verbatim)")
	}
	if _, inGC := m.GCCandidates[strings.ToLower(strings.TrimSpace(privPDFSHA))]; inGC {
		t.Fatalf("remote private paper PDF %s was erroneously armed in gc_candidates", privPDFSHA)
	}
}

// TestSync_WebDAVFollowupManifestMissing404FailsClosed verifies that if
// .armari-manifest.json unexpectedly disappears (HTTP 404) under an active
// syncLock during post-Import publishRetainedFollowupManifest reconciliation
// (either on a 412 retry or on an empty-ETag initial re-read), Sync fails
// closed with an error instead of returning nil and advancing last_sync_rev.
func TestSync_WebDAVFollowupManifestMissing404FailsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runSubtest := func(t *testing.T, omitPutETag bool) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")
		var handler http.Handler = dav
		if omitPutETag {
			handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rel := strings.Trim(r.URL.Path, "/")
				if rel == ManifestName && r.Method == http.MethodPut {
					rec := httptest.NewRecorder()
					dav.ServeHTTP(rec, r)
					for k, vals := range rec.Header() {
						if strings.EqualFold(k, "ETag") {
							continue
						}
						for _, v := range vals {
							w.Header().Add(k, v)
						}
					}
					w.WriteHeader(rec.Code)
					_, _ = w.Write(rec.Body.Bytes())
					return
				}
				dav.ServeHTTP(w, r)
			})
		}
		srv := httptest.NewServer(handler)
		defer srv.Close()

		devA := newTestDevice(t, "dav-404-followup-A")
		devB := newTestDevice(t, "dav-404-followup-B")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u"},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u"},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pDrop := synctest.NewUUIDv7(t)
		pKeep := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pDrop, "Paper To Drop", t0, false, []byte("%PDF-1.4\ndrop-404\n%%EOF\n"))
		synctest.SeedPaperWithPDF(t, devA, pKeep, "Paper To Keep", t0+10, false, []byte("%PDF-1.4\nkeep-404\n%%EOF\n"))

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		resB1, err := devB.Engine.Sync(ctx, remB.ID)
		if err != nil {
			t.Fatal(err)
		}

		// Peer A deletes pDrop and publishes M2.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, pDrop)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// When testing the empty-ETag initial re-read path, add a local paper on B
		// so Step 4 publishes a new manifest (and gets a 204 without ETag).
		if omitPutETag {
			pLocalB := synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devB, pLocalB, "Local Paper B", t0+1000, false, []byte("%PDF-1.4\nlocal-b-404\n%%EOF\n"))
		}

		// Right before Peer B's Step 6 Import commits (and right before post-Import
		// publishRetainedFollowupManifest runs), remove .armari-manifest.json from the
		// server so the follow-up reconciliation sees 404 (!exists).
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_stage_before_import" {
				dav.Mu.Lock()
				delete(dav.Files, ManifestName)
				delete(dav.Etags, ManifestName)
				dav.Mu.Unlock()
			}
			return nil
		})

		_, syncErr := devB.Engine.Sync(ctx, remB.ID)
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if syncErr == nil {
			t.Fatalf("expected Sync to fail closed when %s disappears (404) during post-Import retained reconciliation, got nil", ManifestName)
		}

		// remotes.last_sync_rev must remain at resB1.Revision (not advanced on failure).
		var gotRev sql.NullString
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT last_sync_rev FROM remotes WHERE id = ?`, remB.ID).Scan(&gotRev); err != nil {
			t.Fatal(err)
		}
		if gotRev.String != resB1.Revision {
			t.Fatalf("remotes.last_sync_rev = %q after failed follow-up reconciliation, want unchanged %q", gotRev.String, resB1.Revision)
		}
	}

	t.Run("after_412_retry", func(t *testing.T) { runSubtest(t, false) })
	t.Run("on_empty_etag_initial_reread", func(t *testing.T) { runSubtest(t, true) })
}

// TestSync_WebDAVInitializedRemoteMissingManifest404FailsClosed verifies that
// Step 2 client.getManifest in runWebDAVSync fails closed when
// .armari-manifest.json returns HTTP 404 on an already-initialized WebDAV
// remote (both during a Step 4 412 retry under the same active syncLock and on
// a subsequent Sync when last_sync_rev / sync_webdav_state is already set),
// never re-bootstrapping with If-None-Match: * and wiping peer state.
func TestSync_WebDAVInitializedRemoteMissingManifest404FailsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("during_step4_412_retry_under_active_synclock", func(t *testing.T) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")
		var inject412AndDelete atomic.Bool
		var ifNoneMatchCreates atomic.Int32

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(r.URL.Path, "/")
			if rel == ManifestName && r.Method == http.MethodPut {
				if inject412AndDelete.CompareAndSwap(true, false) {
					dav.Mu.Lock()
					delete(dav.Files, ManifestName)
					delete(dav.Etags, ManifestName)
					dav.Mu.Unlock()
					http.Error(w, "precondition failed", http.StatusPreconditionFailed)
					return
				}
				if r.Header.Get("If-None-Match") == "*" {
					ifNoneMatchCreates.Add(1)
				}
			}
			dav.ServeHTTP(w, r)
		})
		srv := httptest.NewServer(handler)
		defer srv.Close()

		devA := newTestDevice(t, "dav-404-step2-412-A")
		devB := newTestDevice(t, "dav-404-step2-412-B")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u", IncludePrivate: true},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u", IncludePrivate: false},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pPeerPriv := synctest.NewUUIDv7(t)
		pShared := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pPeerPriv, "Peer A Private Paper", t0, true, []byte("%PDF-1.4\npeer-priv-404\n%%EOF\n"))
		synctest.SeedPaperWithPDF(t, devA, pShared, "Shared Paper", t0+10, false, []byte("%PDF-1.4\nshared-404\n%%EOF\n"))

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Peer B has never synced before (last_sync_rev == ""), sees M1 on attempt=0,
		// adds a local paper so Step 4 attempts PUT, gets 412 while manifest disappears,
		// and attempt=1 sees 404 under the SAME active syncLock -> MUST fail closed.
		pLocalB := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pLocalB, "Peer B Local Paper", t0+500, false, []byte("%PDF-1.4\nlocal-b-step2\n%%EOF\n"))
		ifNoneMatchCreates.Store(0)
		inject412AndDelete.Store(true)

		_, syncErr := devB.Engine.Sync(ctx, remB.ID)
		if syncErr == nil {
			t.Fatalf("expected Sync to fail closed when %s returns 404 on Step 4 412 retry under active syncLock, got nil", ManifestName)
		}
		if got := ifNoneMatchCreates.Load(); got != 0 {
			t.Fatalf("Sync issued %d If-None-Match:* manifest bootstrap PUT(s) after unexpected 404, want 0", got)
		}
	})

	t.Run("on_retry_sync_when_last_sync_rev_already_set", func(t *testing.T) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")
		var ifNoneMatchCreates atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(r.URL.Path, "/")
			if rel == ManifestName && r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" {
				ifNoneMatchCreates.Add(1)
			}
			dav.ServeHTTP(w, r)
		})
		srv := httptest.NewServer(handler)
		defer srv.Close()

		devA := newTestDevice(t, "dav-404-step2-init-A")
		devB := newTestDevice(t, "dav-404-step2-init-B")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u", IncludePrivate: true},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u", IncludePrivate: false},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pPeerPriv := synctest.NewUUIDv7(t)
		pShared := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pPeerPriv, "Peer A Private Paper", t0, true, []byte("%PDF-1.4\npeer-priv-init\n%%EOF\n"))
		synctest.SeedPaperWithPDF(t, devA, pShared, "Shared Paper", t0+10, false, []byte("%PDF-1.4\nshared-init\n%%EOF\n"))

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Manifest vanishes on the server while Peer B already has last_sync_rev / sync_webdav_state.
		dav.Mu.Lock()
		delete(dav.Files, ManifestName)
		delete(dav.Etags, ManifestName)
		dav.Mu.Unlock()
		ifNoneMatchCreates.Store(0)

		_, syncErr := devB.Engine.Sync(ctx, remB.ID)
		if syncErr == nil {
			t.Fatalf("expected Sync to fail closed when %s returns 404 on already-initialized remote, got nil", ManifestName)
		}
		if got := ifNoneMatchCreates.Load(); got != 0 {
			t.Fatalf("Sync issued %d If-None-Match:* manifest bootstrap PUT(s) on initialized remote, want 0", got)
		}
	})
}

// TestSync_ResolveTagDeletedConflictRefreshesPaperFTS verifies that resolving a
// {entity: "tag", field: "deleted"} conflict with "discarded" (which executes
// DELETE FROM tags in applyTagConflictTx) refreshes paper_fts for all active
// papers that referenced the deleted tag.
func TestSync_ResolveTagDeletedConflictRefreshesPaperFTS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	devA := newTestDevice(t, "resolve-tag-del-fts-A")
	devB := newTestDevice(t, "resolve-tag-del-fts-B")
	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u"},
	}, "p")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u"},
	}, "p")
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().UnixMilli()
	pID := synctest.NewUUIDv7(t)
	tagID := synctest.NewUUIDv7(t)
	const origTag = "obsidiantagorig"
	const renamedTag = "obsidiantagrenamed"

	synctest.SeedPaperWithPDF(t, devA, pID, "Conflict Tag Paper", t0, false, []byte("%PDF-1.4\ntag-conflict-fts\n%%EOF\n"))
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES (?, ?)`, tagID, origTag)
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

	// Offline: Peer A renames tagID and attaches it to pID while Peer B deletes
	// tagID -> modify wins and records {entity: "tag", entity_id: tagID, field: "deleted", discarded: "\"deleted\""}.
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tags SET name = ? WHERE id = ?`, renamedTag, tagID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, 'user', 'user')`, pID, tagID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = ?`, tagID)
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
	var tagDelConflictID int64
	for _, c := range conflicts {
		if c.Entity == "tag" && c.EntityID == tagID && c.Field == "deleted" {
			tagDelConflictID = c.ID
			break
		}
	}
	if tagDelConflictID == 0 {
		t.Fatalf("expected tag deleted conflict for %s, got conflicts=%+v", tagID, conflicts)
	}

	var beforeHits int
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_fts WHERE paper_fts MATCH ?`, renamedTag).Scan(&beforeHits); err != nil {
		t.Fatal(err)
	}
	if beforeHits != 1 {
		t.Fatalf("before ResolveConflict: paper_fts MATCH %q = %d, want 1", renamedTag, beforeHits)
	}

	// Resolve with "discarded" to apply the tag deletion.
	if err := devB.Engine.ResolveConflict(ctx, tagDelConflictID, "discarded"); err != nil {
		t.Fatalf("ResolveConflict(discarded): %v", err)
	}

	var afterHits, titleHits int
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_fts WHERE paper_fts MATCH ?`, renamedTag).Scan(&afterHits); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_fts WHERE paper_fts MATCH 'Conflict'`).Scan(&titleHits); err != nil {
		t.Fatal(err)
	}
	if afterHits != 0 || titleHits != 1 {
		t.Fatalf("stale paper_fts after ResolveConflict(discarded) deleted tag %s: tagHits=%d (want 0), titleHits=%d (want 1)", tagID, afterHits, titleHits)
	}
}
