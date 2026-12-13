package webdav

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func buildFakeWebDAVFilePropfindXML(reqPath, etag string) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>`)
	_ = xml.EscapeText(&b, []byte(reqPath))
	b.WriteString(`</d:href><d:propstat><d:prop>`)
	if etag != "" {
		b.WriteString(`<d:getetag>`)
		_ = xml.EscapeText(&b, []byte(etag))
		b.WriteString(`</d:getetag>`)
	}
	b.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
	return b.Bytes()
}

// TestSync_WebDAVManifestPutWithoutETagPreservesConcurrentPeerChanges verifies
// that RFC 4918 WebDAV servers (Apache mod_dav, Nextcloud/SabreDAV, Nginx DAV)
// that omit ETag on 201 Created / 204 No Content PUT responses while returning
// ETag on GET/PROPFIND never cause publishRetainedFollowupManifest to issue an
// unconditional PUT .armari-manifest.json or overwrite concurrent peer commits,
// across both OnDemandPDF modes.
func TestSync_WebDAVManifestPutWithoutETagPreservesConcurrentPeerChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, onDemand := range []bool{false, true} {
		onDemand := onDemand
		name := fmt.Sprintf("ondemand_%v", onDemand)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dav := synctest.NewFakeWebDAVServer("u", "p")
			var unconditionalManifestOverwrites atomic.Int32

			wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rel := strings.Trim(r.URL.Path, "/")
				if rel == ManifestName && r.Method == http.MethodPut {
					if strings.TrimSpace(r.Header.Get("If-Match")) == "" && strings.TrimSpace(r.Header.Get("If-None-Match")) == "" {
						unconditionalManifestOverwrites.Add(1)
					}
					rec := httptest.NewRecorder()
					dav.ServeHTTP(rec, r)
					for k, vals := range rec.Header() {
						// Omit ETag on 201/204 PUT responses to simulate standard RFC 4918 servers.
						if strings.EqualFold(k, "ETag") && (rec.Code == http.StatusNoContent || rec.Code == http.StatusCreated) {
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
			srv := httptest.NewServer(wrapped)
			defer srv.Close()

			devA := newTestDevice(t, "dav-204-A")
			devB := newTestDevice(t, "dav-204-B")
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
			synctest.SeedPaperWithPDF(t, devA, pToRemove, "Paper To Remove", t0, false, []byte("%PDF-1.4\nremove-204\n%%EOF\n"))
			synctest.SeedPaperWithPDF(t, devA, pShared, "Initial Shared Title", t0+10, false, []byte("%PDF-1.4\nshared-204\n%%EOF\n"))

			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
				t.Fatal(err)
			}

			// Peer A deletes pToRemove and syncs M2.
			if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, pToRemove)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatal(err)
			}

			// Peer B adds pFromB locally so Step 4 publishes M2_B (receiving 204 without ETag).
			pFromB := synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devB, pFromB, "Paper From Peer B", t0+2000, false, []byte("%PDF-1.4\nfrom-b-204\n%%EOF\n"))

			pFromA := synctest.NewUUIDv7(t)
			peerAPushed := false
			devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
				if phase == "after_stage_before_import" && !peerAPushed {
					peerAPushed = true
					synctest.SeedPaperWithPDF(t, devA, pFromA, "Concurrent Paper From Peer A", t0+5000, false, []byte("%PDF-1.4\nfrom-a-204\n%%EOF\n"))
					if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Updated By Peer A', updated_at = ? WHERE id = ?`, t0+6000, pShared)
						return err
					}); err != nil {
						return err
					}
					_, err := devA.Engine.Sync(ctx, remA.ID)
					return err
				}
				return nil
			})

			if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
				t.Fatalf("devB Sync #1 failed: %v", err)
			}
			devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

			if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
				t.Fatalf("devB Sync #2 failed: %v", err)
			}
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatalf("devA Sync #3 failed: %v", err)
			}

			var bHasFromA, aHasFromA, bHasFromB, aHasFromB int
			var bTitle, aTitle string
			_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromA).Scan(&bHasFromA)
			_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromA).Scan(&aHasFromA)
			_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromB).Scan(&bHasFromB)
			_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromB).Scan(&aHasFromB)
			_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pShared).Scan(&bTitle)
			_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pShared).Scan(&aTitle)

			if unconditionalManifestOverwrites.Load() > 0 ||
				bHasFromA != 1 || aHasFromA != 1 ||
				bHasFromB != 1 || aHasFromB != 1 ||
				bTitle != "Updated By Peer A" || aTitle != "Updated By Peer A" {
				t.Fatalf("UNCONDITIONAL MANIFEST OVERWRITE / DATA LOSS (onDemand=%v): unconditionalPUTs=%d bHasFromA=%d aHasFromA=%d bHasFromB=%d aHasFromB=%d bTitle=%q aTitle=%q",
					onDemand, unconditionalManifestOverwrites.Load(), bHasFromA, aHasFromA, bHasFromB, aHasFromB, bTitle, aTitle)
			}
		})
	}
}

// TestSync_WebDAVManifestGetWithoutETagFallsBackToPropfindETag verifies that
// when a WebDAV server omits ETag on both PUT (201/204) and GET responses for
// .armari-manifest.json, getManifest falls back to PROPFIND Depth: 0
// (<d:getetag/>) so Sync, follow-up Retained trim, and PruneWebDAV all succeed
// using conditional If-Match headers with zero unconditional manifest PUTs.
func TestSync_WebDAVManifestGetWithoutETagFallsBackToPropfindETag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dav := synctest.NewFakeWebDAVServer("u", "p")
	var unconditionalManifestPuts atomic.Int32
	var propfindManifestCalls atomic.Int32

	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.Trim(r.URL.Path, "/")
		if rel == ManifestName {
			switch r.Method {
			case http.MethodPut:
				if strings.TrimSpace(r.Header.Get("If-Match")) == "" && strings.TrimSpace(r.Header.Get("If-None-Match")) == "" {
					unconditionalManifestPuts.Add(1)
				}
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
			case http.MethodGet:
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
			case "PROPFIND":
				propfindManifestCalls.Add(1)
				dav.Mu.Lock()
				etag, ok := dav.Etags[rel]
				dav.Mu.Unlock()
				if !ok {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/xml; charset=utf-8")
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = w.Write(buildFakeWebDAVFilePropfindXML(r.URL.Path, etag))
				return
			}
		}
		dav.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(wrapped)
	defer srv.Close()

	t0 := time.Now().UTC().Truncate(time.Second)
	var nowMS atomic.Int64
	nowMS.Store(t0.UnixMilli())
	clock := func() time.Time { return time.UnixMilli(nowMS.Load()).UTC() }

	devA := newTestDevice(t, "dav-pf-A")
	devA.Engine.SetClockForTest(clock)
	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u"},
	}, "p")
	if err != nil {
		t.Fatal(err)
	}

	p1 := synctest.NewUUIDv7(t)
	pdf1 := []byte("%PDF-1.4\npf-etag-1\n%%EOF\n")
	sum1 := sha256.Sum256(pdf1)
	sha1 := hex.EncodeToString(sum1[:])
	synctest.SeedPaperWithPDF(t, devA, p1, "Propfind Paper 1", t0.UnixMilli(), false, pdf1)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("initial Sync failed: %v", err)
	}

	// Delete p1 so Sync updates manifest (requiring ETag via PROPFIND) and records sha1 in gc_candidates.
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("delete Sync failed: %v", err)
	}

	// Advance past GC grace period and run PruneWebDAV (also requires PROPFIND ETag fallback).
	nowMS.Store(t0.Add(8 * 24 * time.Hour).UnixMilli())
	pruned, err := pruneWebDAV(ctx, devA, remA.ID)
	if err != nil {
		t.Fatalf("PruneWebDAV with PROPFIND ETag fallback failed: %v", err)
	}
	if pruned < 1 {
		t.Fatalf("expected at least 1 pruned object, got %d", pruned)
	}

	objPath, _ := webdavObjectPath(sha1)
	dav.Mu.Lock()
	_, stillExists := dav.Files[objPath]
	dav.Mu.Unlock()
	if stillExists {
		t.Fatalf("expected %s to be pruned", objPath)
	}
	if unconditionalManifestPuts.Load() != 0 {
		t.Fatalf("expected 0 unconditional manifest PUTs, got %d", unconditionalManifestPuts.Load())
	}
	if propfindManifestCalls.Load() < 2 {
		t.Fatalf("expected PROPFIND getetag fallback to run for Sync and PruneWebDAV, got %d calls", propfindManifestCalls.Load())
	}
}

// TestSync_WebDAVManifestPutRefusesUnconditionalOverwrite verifies the core
// invariant that no code path (direct helper, Step 4 manifest update, post-Import
// follow-up Retained trim, or PruneWebDAV GC) may ever transmit an unconditional
// PUT .armari-manifest.json lacking both If-Match and If-None-Match: *.
func TestSync_WebDAVManifestPutRefusesUnconditionalOverwrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("client_refuses_unconditional_manifest_put_before_network", func(t *testing.T) {
		t.Parallel()
		var serverHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serverHits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		client := newWebDAVClient(srv.URL, armsync.Credentials{}, srv.Client())
		if _, _, err := client.putManifest(ctx, []byte(`{}`), "", false); err == nil {
			t.Fatal("expected putManifest without precondition to return an error")
		}
		if _, _, err := client.putManifest(ctx, []byte(`{}`), "   ", false); err == nil {
			t.Fatal("expected putManifest with whitespace-only If-Match to return an error")
		}
		if _, _, err := client.putManifest(ctx, []byte(`{}`), `"etag"`, true); err == nil {
			t.Fatal("expected putManifest with both If-Match and If-None-Match to return an error")
		}
		if _, _, err := client.putBytes(ctx, ManifestName, []byte(`{}`), "", false); err == nil {
			t.Fatal("expected putBytes on manifest without precondition to return an error")
		}
		if serverHits.Load() != 0 {
			t.Fatalf("expected 0 HTTP requests for refused unconditional manifest PUT, got %d", serverHits.Load())
		}
	})

	t.Run("sync_and_prune_fail_closed_when_server_never_provides_manifest_etag", func(t *testing.T) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")
		var stripAllManifestETags atomic.Bool
		var unconditionalManifestPuts atomic.Int32

		wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(r.URL.Path, "/")
			if rel == ManifestName {
				if r.Method == http.MethodPut &&
					strings.TrimSpace(r.Header.Get("If-Match")) == "" &&
					strings.TrimSpace(r.Header.Get("If-None-Match")) == "" {
					unconditionalManifestPuts.Add(1)
				}
				if stripAllManifestETags.Load() {
					switch r.Method {
					case http.MethodGet, http.MethodPut:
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
					case "PROPFIND":
						dav.Mu.Lock()
						_, ok := dav.Files[rel]
						dav.Mu.Unlock()
						if !ok {
							http.NotFound(w, r)
							return
						}
						// Server answers 207 Multi-Status WITHOUT <d:getetag/>.
						w.Header().Set("Content-Type", "application/xml; charset=utf-8")
						w.WriteHeader(http.StatusMultiStatus)
						_, _ = w.Write(buildFakeWebDAVFilePropfindXML(r.URL.Path, ""))
						return
					}
				}
			}
			dav.ServeHTTP(w, r)
		})
		srv := httptest.NewServer(wrapped)
		defer srv.Close()

		t0 := time.Now().UTC().Truncate(time.Second)
		var nowMS atomic.Int64
		nowMS.Store(t0.UnixMilli())
		clock := func() time.Time { return time.UnixMilli(nowMS.Load()).UTC() }

		devA := newTestDevice(t, "dav-noetag-A")
		devA.Engine.SetClockForTest(clock)
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u"},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}

		p1 := synctest.NewUUIDv7(t)
		pdf1 := []byte("%PDF-1.4\nnoetag-1\n%%EOF\n")
		sum1 := sha256.Sum256(pdf1)
		sha1 := hex.EncodeToString(sum1[:])
		synctest.SeedPaperWithPDF(t, devA, p1, "Initial Paper", t0.UnixMilli(), false, pdf1)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("seed Sync failed: %v", err)
		}

		// Delete p1 so sha1 becomes a GC candidate while ETags still work.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p1)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("delete Sync failed: %v", err)
		}

		// Now strip ALL manifest ETags (GET, PUT, and PROPFIND).
		stripAllManifestETags.Store(true)

		// 1. Step 4 manifest overwrite must fail closed without issuing an unconditional PUT.
		p2 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p2, "Blocked Overwrite Paper", t0.UnixMilli()+1000, false, []byte("%PDF-1.4\nnoetag-2\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err == nil {
			t.Fatal("expected Sync to fail closed when server provides no manifest ETag")
		}

		// 2. PruneWebDAV must fail closed BEFORE deleting expired objects and without unconditional PUT.
		nowMS.Store(t0.Add(8 * 24 * time.Hour).UnixMilli())
		if _, err := pruneWebDAV(ctx, devA, remA.ID); err == nil {
			t.Fatal("expected PruneWebDAV to fail closed when server provides no manifest ETag")
		}
		objPath, _ := webdavObjectPath(sha1)
		dav.Mu.Lock()
		_, objStillPresent := dav.Files[objPath]
		dav.Mu.Unlock()
		if !objStillPresent {
			t.Fatalf("PruneWebDAV deleted %s even though manifest ETag was unavailable", objPath)
		}

		if unconditionalManifestPuts.Load() != 0 {
			t.Fatalf("expected 0 unconditional manifest PUTs, got %d", unconditionalManifestPuts.Load())
		}
	})

	t.Run("followup_manifest_fails_closed_when_reread_returns_no_etag", func(t *testing.T) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")
		var stripAfterStep4 atomic.Bool
		var unconditionalManifestPuts atomic.Int32

		wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(r.URL.Path, "/")
			if rel == ManifestName {
				if r.Method == http.MethodPut &&
					strings.TrimSpace(r.Header.Get("If-Match")) == "" &&
					strings.TrimSpace(r.Header.Get("If-None-Match")) == "" {
					unconditionalManifestPuts.Add(1)
				}
				if r.Method == http.MethodPut {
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
				if stripAfterStep4.Load() {
					switch r.Method {
					case http.MethodGet:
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
					case "PROPFIND":
						dav.Mu.Lock()
						_, ok := dav.Files[rel]
						dav.Mu.Unlock()
						if !ok {
							http.NotFound(w, r)
							return
						}
						w.Header().Set("Content-Type", "application/xml; charset=utf-8")
						w.WriteHeader(http.StatusMultiStatus)
						_, _ = w.Write(buildFakeWebDAVFilePropfindXML(r.URL.Path, ""))
						return
					}
				}
			}
			dav.ServeHTTP(w, r)
		})
		srv := httptest.NewServer(wrapped)
		defer srv.Close()

		devA := newTestDevice(t, "dav-fu-noetag-A")
		devB := newTestDevice(t, "dav-fu-noetag-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")

		t0 := time.Now().UTC().UnixMilli()
		pRemove := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pRemove, "To Remove", t0, false, []byte("%PDF-1.4\nfu-rem\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A deletes pRemove -> M2.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, pRemove)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Peer B adds a paper so Step 4 PUTs M2_B (no ETag on PUT); after Step 4,
		// server stops returning ETag on GET and PROPFIND so follow-up must fail closed.
		pB := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pB, "From B", t0+1000, false, []byte("%PDF-1.4\nfu-b\n%%EOF\n"))
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_stage_before_import" {
				stripAfterStep4.Store(true)
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); err == nil {
			t.Fatal("expected Sync to fail closed when follow-up manifest re-read has no ETag")
		}
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if unconditionalManifestPuts.Load() != 0 {
			t.Fatalf("expected 0 unconditional manifest PUTs, got %d", unconditionalManifestPuts.Load())
		}
	})
}

// TestSync_WebDAVManifest412ExhaustionReturnsErrRevisionConflict verifies that
// exhausting MaxPushRetries on HTTP 412 returns ErrRevisionConflict (not raw
// *HTTPStatusError{412}) in both Step 4 manifest commit and post-Import
// publishRetainedFollowupManifest, and that follow-up exhaustion recovers
// cleanly on the next Sync with zero ping-pong.
func TestSync_WebDAVManifest412ExhaustionReturnsErrRevisionConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("step4_manifest_commit_412_exhaustion", func(t *testing.T) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")
		var rejectManifest atomic.Bool
		wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(r.URL.Path, "/")
			if rejectManifest.Load() && rel == ManifestName && r.Method == http.MethodPut {
				http.Error(w, "permanent 412 conflict", http.StatusPreconditionFailed)
				return
			}
			dav.ServeHTTP(w, r)
		})
		srv := httptest.NewServer(wrapped)
		defer srv.Close()

		dev := newTestDevice(t, "dav-412-step4")
		rem, err := dev.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u"},
		}, "p")
		if err != nil {
			t.Fatal(err)
		}

		p1 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, dev, p1, "Step4 Conflict Paper", time.Now().UTC().UnixMilli(), false, []byte("%PDF-1.4\nstep4-412\n%%EOF\n"))
		rejectManifest.Store(true)
		_, err = dev.Engine.Sync(ctx, rem.ID)
		if !errors.Is(err, armsync.ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict on Step 4 412 exhaustion, got %T: %v", err, err)
		}
	})

	t.Run("followup_retained_412_exhaustion_and_clean_recovery", func(t *testing.T) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")
		var rejectFollowup atomic.Bool
		wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(r.URL.Path, "/")
			if rejectFollowup.Load() && rel == ManifestName && r.Method == http.MethodPut {
				dav.Mu.Lock()
				var m Manifest
				_ = json.Unmarshal(dav.Files[ManifestName], &m)
				m.PrevRevision = m.Revision
				m.Revision = synctest.NewUUIDv7(t)
				m.DeviceName = "concurrent-peer"
				raw, _ := armsync.MarshalDeterministicJSON(m)
				dav.Files[ManifestName] = raw
				dav.Seq++
				dav.Etags[ManifestName] = fmt.Sprintf(`"exhaust-%d"`, dav.Seq)
				dav.Mu.Unlock()
			}
			dav.ServeHTTP(w, r)
		})
		srv := httptest.NewServer(wrapped)
		defer srv.Close()

		devA := newTestDevice(t, "dav-exh-A")
		devB := newTestDevice(t, "dav-exh-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")

		t0 := time.Now().UTC().UnixMilli()
		pToRemove := synctest.NewUUIDv7(t)
		pStay := synctest.NewUUIDv7(t)
		pdfRemove := []byte("%PDF-1.4\nexh-remove\n%%EOF\n")
		sumRemove := sha256.Sum256(pdfRemove)
		shaRemove := hex.EncodeToString(sumRemove[:])

		synctest.SeedPaperWithPDF(t, devA, pToRemove, "Exh Remove", t0, false, pdfRemove)
		synctest.SeedPaperWithPDF(t, devA, pStay, "Exh Stay", t0+10, false, []byte("%PDF-1.4\nexh-stay\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, pToRemove)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		pFromA := synctest.NewUUIDv7(t)
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_stage_before_import" {
				synctest.SeedPaperWithPDF(t, devA, pFromA, "Added Before Exhaustion", t0+2000, false, []byte("%PDF-1.4\nexh-a\n%%EOF\n"))
				if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
					return err
				}
				rejectFollowup.Store(true)
			}
			return nil
		})
		_, err := devB.Engine.Sync(ctx, remB.ID)
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		rejectFollowup.Store(false)
		if !errors.Is(err, armsync.ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict when follow-up exhausts 412 retries, got %T: %v", err, err)
		}

		// Next Sync must recover cleanly, import pFromA, and trim shaRemove from Retained[devB].
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("recovery Sync failed: %v", err)
		}
		var hasFromA int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromA).Scan(&hasFromA)
		if hasFromA != 1 {
			t.Fatalf("expected pFromA after recovery Sync, got %d", hasFromA)
		}
		dav.Mu.Lock()
		var finalM Manifest
		_ = json.Unmarshal(dav.Files[ManifestName], &finalM)
		dav.Mu.Unlock()
		for _, s := range finalM.Retained[devB.Engine.DeviceID()] {
			if s == shaRemove {
				t.Fatalf("expected shaRemove trimmed from Retained[devB] on recovery Sync")
			}
		}

		idleB, err := devB.Engine.Sync(ctx, remB.ID)
		if err != nil || idleB.Pushed {
			t.Fatalf("expected idle Sync #3 to be no-op, got res=%+v err=%v", idleB, err)
		}
	})
}
