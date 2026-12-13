package webdav

import (
	"context"
	"database/sql"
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

// TestSync_WebDAVManifestPropfindETagBracketPreventsTornRead verifies that when
// a WebDAV server omits ETag on GET (falling back to PROPFIND <d:getetag/>):
//   - Concurrent peer commits after the initial GET or between the bracketed
//     PROPFIND-GET-PROPFIND reads never pair a stale manifest body with a newer
//     ETag.
//   - Continuous ETag drift across PROPFIND brackets exhausts retries with
//     ErrRevisionConflict.
//   - A server that returns no ETag on GET or PROPFIND fails with a clear
//     "server does not support ETags; WebDAV sync requires them" error.
func TestSync_WebDAVManifestPropfindETagBracketPreventsTornRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runPropfindRace := func(t *testing.T, triggerPropfindNum int32) {
		t.Parallel()
		dav := synctest.NewFakeWebDAVServer("u", "p")

		var devA *testDevice
		var remA armsync.Remote
		var pFromA, pShared string
		var t0 int64
		var injectOnPropfind atomic.Bool
		var propfindCount atomic.Int32
		var injected atomic.Bool

		wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(r.URL.Path, "/")
			if rel == ManifestName {
				switch r.Method {
				case http.MethodPut, http.MethodGet:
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
					if injectOnPropfind.Load() {
						n := propfindCount.Add(1)
						if n == triggerPropfindNum && injected.CompareAndSwap(false, true) {
							// Temporarily disable injection during Peer A's sync so Peer A commits cleanly.
							injectOnPropfind.Store(false)
							synctest.SeedPaperWithPDF(t, devA, pFromA, "Concurrent Paper From Peer A", t0+5000, false, []byte("%PDF-1.4\npf-race-a\n%%EOF\n"))
							_ = devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
								_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Updated By Peer A', updated_at = ? WHERE id = ?`, t0+6000, pShared)
								return err
							})
							if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
								t.Errorf("concurrent devA Sync failed: %v", err)
							}
						}
					}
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

		devA = newTestDevice(t, fmt.Sprintf("pf-race-A-%d", triggerPropfindNum))
		devB := newTestDevice(t, fmt.Sprintf("pf-race-B-%d", triggerPropfindNum))
		var err error
		remA, err = devA.Engine.AddRemote(ctx, armsync.Remote{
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

		t0 = time.Now().UTC().UnixMilli()
		pShared = synctest.NewUUIDv7(t)
		pFromA = synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pShared, "Initial Shared Title", t0, false, []byte("%PDF-1.4\npf-race-shared\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		pFromB := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pFromB, "Paper From Peer B", t0+1000, false, []byte("%PDF-1.4\npf-race-b\n%%EOF\n"))
		injectOnPropfind.Store(true)

		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync #1: %v", err)
		}
		injectOnPropfind.Store(false)
		if !injected.Load() {
			t.Fatalf("expected concurrent Peer A commit to trigger on PROPFIND #%d", triggerPropfindNum)
		}

		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync #2: %v", err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA Sync #3: %v", err)
		}

		var aHasFromA, bHasFromA, aHasFromB, bHasFromB int
		var aTitle, bTitle string
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromA).Scan(&aHasFromA)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromA).Scan(&bHasFromA)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromB).Scan(&aHasFromB)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pFromB).Scan(&bHasFromB)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pShared).Scan(&aTitle)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, pShared).Scan(&bTitle)

		if aHasFromA != 1 || bHasFromA != 1 || aHasFromB != 1 || bHasFromB != 1 ||
			aTitle != "Updated By Peer A" || bTitle != "Updated By Peer A" {
			t.Fatalf("TORN GET+PROPFIND MANIFEST OVERWRITE (trigger=#%d): aHasFromA=%d bHasFromA=%d aHasFromB=%d bHasFromB=%d aTitle=%q bTitle=%q",
				triggerPropfindNum, aHasFromA, bHasFromA, aHasFromB, bHasFromB, aTitle, bTitle)
		}
	}

	t.Run("concurrent_peer_after_initial_get", func(t *testing.T) { runPropfindRace(t, 1) })
	t.Run("concurrent_peer_between_bracketed_get_and_closing_propfind", func(t *testing.T) { runPropfindRace(t, 2) })

	t.Run("continuous_propfind_etag_drift_returns_revision_conflict", func(t *testing.T) {
		t.Parallel()
		var seq atomic.Int32
		rawManifest, _ := armsync.MarshalDeterministicJSON(Manifest{
			FormatVersion: webdavManifestVersion,
			Revision:      synctest.NewUUIDv7(t),
			Files:         map[string]FileEntry{},
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(rawManifest)
			case "PROPFIND":
				n := seq.Add(1)
				w.Header().Set("Content-Type", "application/xml; charset=utf-8")
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = w.Write(buildFakeWebDAVFilePropfindXML(r.URL.Path, fmt.Sprintf(`"drift-%d"`, n)))
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		}))
		defer srv.Close()

		client := newWebDAVClient(srv.URL, armsync.Credentials{}, srv.Client())
		_, _, _, err := client.getManifest(ctx)
		if !errors.Is(err, armsync.ErrRevisionConflict) {
			t.Fatalf("expected ErrRevisionConflict on persistent PROPFIND ETag drift, got %T: %v", err, err)
		}
	})

	t.Run("server_without_any_etag_returns_clear_error", func(t *testing.T) {
		t.Parallel()
		rawManifest, _ := armsync.MarshalDeterministicJSON(Manifest{
			FormatVersion: webdavManifestVersion,
			Revision:      synctest.NewUUIDv7(t),
			Files:         map[string]FileEntry{},
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(rawManifest)
			case "PROPFIND":
				w.Header().Set("Content-Type", "application/xml; charset=utf-8")
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = w.Write(buildFakeWebDAVFilePropfindXML(r.URL.Path, ""))
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		}))
		defer srv.Close()

		client := newWebDAVClient(srv.URL, armsync.Credentials{}, srv.Client())
		_, _, _, err := client.getManifest(ctx)
		if err == nil || !strings.Contains(err.Error(), "server does not support ETags; WebDAV sync requires them") {
			t.Fatalf("expected clear unsupported-ETags error, got %v", err)
		}
	})
}
