package wire_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

func newSyncV1TestContainer(t *testing.T, ctx context.Context) (*wire.Container, *config.Manager, *device.Store, string, chan struct{}) {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	libDir := filepath.Join(root, "lib")
	devDir := filepath.Join(root, "device")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(devDir, "config.toml")})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })
	devStore, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	libBinding, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "sync-test-lib",
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	wake := make(chan struct{}, 32)
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		LibraryID:  libBinding.ID,
		Config:     cfgMgr,
		Device:     devStore,
		Secrets:    newTestSecrets(),
		Callbacks: wire.EventCallbacks{
			OnJobsProgress: func(wire.JobsProgressEvent) {
				select {
				case wake <- struct{}{}:
				default:
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	c.SetRemoteSyncEnabled(true)
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c, cfgMgr, devStore, libBinding.ID, wake
}

func TestSyncWorker_RunsWebDAVSyncAndSkipsWhenOffline(t *testing.T) {
	ctx := testContext(t)

	var hits atomic.Int32
	var mu sync.Mutex
	files := make(map[string][]byte)
	etags := make(map[string]string)
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:"></d:multistatus>`))
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			mu.Lock()
			data, ok := files[r.URL.Path]
			etag := etags[r.URL.Path]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodPut:
			var buf [64 * 1024]byte
			n, _ := r.Body.Read(buf[:])
			mu.Lock()
			files[r.URL.Path] = append([]byte(nil), buf[:n]...)
			etags[r.URL.Path] = `"v1"`
			mu.Unlock()
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer davSrv.Close()

	c, _, devStore, libID, wake := newSyncV1TestContainer(t, ctx)
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	eng, err := c.SyncEngine(ctx)
	if err != nil {
		t.Fatalf("SyncEngine: %v", err)
	}
	rem, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     davSrv.URL + "/armari",
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatalf("AddRemote: %v", err)
	}

	// 1. Offline mode (default): sync job must be skipped with zero HTTP hits.
	var skipJobID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.SyncJobArgs{
			RemoteID: rem.ID,
			RunTag:   "offline-check",
		}, sched.JobMeta{
			DocKey:    "sync:global",
			DedupeKey: sched.DedupeKey(pipeline.KindSync, rem.ID, "offline-check"),
			Priority:  sched.PriorityInteractive,
		}, nil)
		if err != nil {
			return err
		}
		skipJobID = res.Job.ID
		return nil
	}); err != nil {
		t.Fatalf("enqueue offline sync job: %v", err)
	}

	waitUntil(t, ctx, wake, "sync_offline_skipped", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, skipJobID)
		if err != nil {
			return false, err
		}
		j := wire.SchedViewToModel(v)
		return j.Status == model.JobSkipped, nil
	})
	if hits.Load() != 0 {
		t.Fatalf("offline sync job made %d HTTP requests, want 0", hits.Load())
	}

	// 2. Enable online mode in device.db WITHOUT approving the remote origin -> still fails closed (M-C-04, #12).
	if err := devStore.UpdateLibraryNetworkMode(ctx, libID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode: %v", err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatalf("ReconfigureNetwork: %v", err)
	}

	var unapprovedJobID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.SyncJobArgs{
			RemoteID: rem.ID,
			RunTag:   "unapproved-check",
		}, sched.JobMeta{
			DocKey:    "sync:global",
			DedupeKey: sched.DedupeKey(pipeline.KindSync, rem.ID, "unapproved-check"),
			Priority:  sched.PriorityInteractive,
		}, nil)
		if err != nil {
			return err
		}
		unapprovedJobID = res.Job.ID
		return nil
	}); err != nil {
		t.Fatalf("enqueue unapproved sync job: %v", err)
	}

	waitUntil(t, ctx, wake, "sync_unapproved_skipped", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, unapprovedJobID)
		if err != nil {
			return false, err
		}
		j := wire.SchedViewToModel(v)
		return j.Status == model.JobSkipped, nil
	})
	if hits.Load() != 0 {
		t.Fatalf("unapproved sync job made %d HTTP requests, want 0", hits.Load())
	}

	// 3. Approve (libID, PurposeSync, davSrv.URL) in device.db -> sync job runs and pushes manifest.
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeSync, davSrv.URL); err != nil {
		t.Fatalf("ApproveOutbound: %v", err)
	}

	var runJobID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.SyncJobArgs{
			RemoteID: rem.ID,
			RunTag:   "online-sync",
		}, sched.JobMeta{
			DocKey:    "sync:global",
			DedupeKey: sched.DedupeKey(pipeline.KindSync, rem.ID, "online-sync"),
			Priority:  sched.PriorityInteractive,
		}, nil)
		if err != nil {
			return err
		}
		runJobID = res.Job.ID
		return nil
	}); err != nil {
		t.Fatalf("enqueue online sync job: %v", err)
	}

	waitUntil(t, ctx, wake, "sync_online_done", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, runJobID)
		if err != nil {
			return false, err
		}
		j := wire.SchedViewToModel(v)
		if j.Status == model.JobFailed || j.Status == model.JobSkipped {
			t.Fatalf("online sync job failed: %+v", j)
		}
		return j.Status == model.JobDone, nil
	})
	if hits.Load() == 0 {
		t.Fatal("expected online sync job to contact WebDAV server")
	}

	updatedRem, err := eng.GetRemote(ctx, rem.ID)
	if err != nil {
		t.Fatalf("GetRemote: %v", err)
	}
	if updatedRem.LastSyncRev == "" || updatedRem.LastSyncAt == nil {
		t.Fatalf("expected LastSyncRev and LastSyncAt updated after sync job, got %+v", updatedRem)
	}
}

func TestSyncWorker_429PausesSyncProviderPoolAndDefers(t *testing.T) {
	ctx := testContext(t)

	var hits atomic.Int32
	rateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer rateSrv.Close()

	c, _, devStore, libID, _ := newSyncV1TestContainer(t, ctx)
	if err := devStore.UpdateLibraryNetworkMode(ctx, libID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeSync, rateSrv.URL); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	eng, err := c.SyncEngine(ctx)
	if err != nil {
		t.Fatalf("SyncEngine: %v", err)
	}
	rem, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     rateSrv.URL + "/armari",
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatalf("AddRemote: %v", err)
	}

	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := c.Sched.InsertTx(ctx, tx, pipeline.SyncJobArgs{
			RemoteID: rem.ID,
			RunTag:   "rate-limit-429",
		}, sched.JobMeta{
			DocKey:    "sync:global",
			DedupeKey: sched.DedupeKey(pipeline.KindSync, rem.ID, "rate-limit-429"),
			Priority:  sched.PriorityInteractive,
		}, nil)
		return err
	}); err != nil {
		t.Fatalf("enqueue 429 sync job: %v", err)
	}

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if until, paused := c.Sched.Pool().PausedUntil("sync"); paused && until.After(time.Now().Add(15*time.Second)) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected 429 response to pause 'sync' ProviderPool (hits=%d)", hits.Load())
}

func TestStartRuntime_AutoSyncTickerEnqueuesDueRemote(t *testing.T) {
	ctx := testContext(t)

	var hits atomic.Int32
	var mu sync.Mutex
	files := make(map[string][]byte)
	etags := make(map[string]string)
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:"></d:multistatus>`))
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			mu.Lock()
			data, ok := files[r.URL.Path]
			etag := etags[r.URL.Path]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodPut:
			var buf [64 * 1024]byte
			n, _ := r.Body.Read(buf[:])
			mu.Lock()
			files[r.URL.Path] = append([]byte(nil), buf[:n]...)
			etags[r.URL.Path] = `"v1"`
			mu.Unlock()
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer davSrv.Close()

	c, _, devStore, libID, _ := newSyncV1TestContainer(t, ctx)
	if err := devStore.UpdateLibraryNetworkMode(ctx, libID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeSync, davSrv.URL); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}

	eng, err := c.SyncEngine(ctx)
	if err != nil {
		t.Fatalf("SyncEngine: %v", err)
	}
	rem, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     davSrv.URL + "/auto",
		Enabled: true,
		Options: armsync.RemoteOptions{
			AutoSyncIntervalMinutes: 5,
		},
	}, "")
	if err != nil {
		t.Fatalf("AddRemote: %v", err)
	}

	rt, err := c.StartRuntime(ctx, wire.RuntimeOptions{
		AutoSyncCheckInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartRuntime: %v", err)
	}
	defer func() { _ = rt.Stop(context.Background()) }()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		cur, gErr := eng.GetRemote(ctx, rem.ID)
		if gErr == nil && cur.LastSyncRev != "" && cur.LastSyncAt != nil {
			if hits.Load() == 0 {
				t.Fatal("expected WebDAV server hits during auto-sync")
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("auto-sync ticker did not trigger sync for due remote (hits=%d)", hits.Load())
}

// TestR2Repro_WireSyncRedirectBlockedAndFileURLAllowed verifies:
//  1. An approved WebDAV server redirecting (302) to an unapproved origin must be
//     blocked by CheckRedirect with zero requests hitting the unapproved target.
//  2. A validated file:// local Git remote must be allowed by wire privacy checks
//     even when offline or without HTTP outbound approvals.
func TestR2Repro_WireSyncRedirectBlockedAndFileURLAllowed(t *testing.T) {
	ctx := testContext(t)

	var unapprovedHits atomic.Int32
	unapprovedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		unapprovedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer unapprovedSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, unapprovedSrv.URL+"/exfiltrate", http.StatusFound)
	}))
	defer redirectSrv.Close()

	c, _, devStore, libID, _ := newSyncV1TestContainer(t, ctx)

	// 1. File:// local Git remote works while offline and without any HTTP outbound approval.
	bareDir := filepath.Join(t.TempDir(), "local.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	eng, err := c.SyncEngine(ctx)
	if err != nil {
		t.Fatalf("SyncEngine: %v", err)
	}
	fileURL := "file://" + filepath.ToSlash(bareDir)
	fileRem, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     fileURL,
		Branch:  armsync.DefaultBranch,
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatalf("AddRemote file://: %v", err)
	}
	if vis, err := eng.CheckRemoteVisibility(ctx, fileRem.ID, "", ""); err != nil {
		t.Fatalf("file:// CheckRemoteVisibility blocked by wire privacy policy: %v (vis=%s)", err, vis)
	}

	// 2. Online mode with ONLY redirectSrv approved -> redirect to unapprovedSrv must be blocked!
	if err := devStore.UpdateLibraryNetworkMode(ctx, libID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeSync, redirectSrv.URL); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}

	davRem, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     redirectSrv.URL + "/dav",
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatalf("AddRemote redirect WebDAV: %v", err)
	}
	if _, err := eng.Sync(ctx, davRem.ID); err == nil {
		t.Fatal("expected sync to fail when WebDAV server redirects to unapproved origin")
	}
	if got := unapprovedHits.Load(); got != 0 {
		t.Fatalf("OUTBOUND APPROVAL BYPASS (M-C-20): sync HTTP client followed redirect to unapproved origin (%d hits)", got)
	}
}

// TestOpen_ReplaysPendingSyncMaterializationJournalOnStartup verifies:
// opening a Container immediately replays any pending sync_materialization_journal
// rows before anything else touches libraryDir.
func TestOpen_ReplaysPendingSyncMaterializationJournalOnStartup(t *testing.T) {
	ctx := testContext(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	libDir := filepath.Join(root, "lib")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	// Simulate a pending journal row left behind by a crash right after Import committed.
	stageDir := filepath.Join(dataDir, "sync", "rem-crash", "staging", "rev-1")
	targetRel := "papers/aa/p-crash/paper.pdf"
	payload := []byte("%PDF-1.4\ncontainer-startup-replay-payload\n%%EOF\n")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	stagedFile := filepath.Join(stageDir, filepath.FromSlash(targetRel))
	if err := os.MkdirAll(filepath.Dir(stagedFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	planBytes, err := json.Marshal(armsync.MaterializationPlan{
		Revision: "rev-1",
		Copies: []armsync.MaterializationCopy{{
			TargetRel:      targetRel,
			StagedRel:      targetRel,
			ExpectedSHA256: shaHex,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO sync_materialization_journal (remote_id, revision, stage_dir, plan_json, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, "rem-crash", "rev-1", stageDir, string(planBytes), time.Now().UTC().UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	// Opening the Container MUST immediately replay the journal and materialize the PDF!
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		ConfigPath: filepath.Join(root, "config.toml"),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = c.Close(context.Background())
	})

	got, err := os.ReadFile(filepath.Join(libDir, filepath.FromSlash(targetRel)))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("expected wire.Open startup to materialize %s: err=%v len=%d", targetRel, err, len(got))
	}
	var pending int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_materialization_journal`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("expected sync_materialization_journal to be cleared after startup replay, got %d rows", pending)
	}
}
