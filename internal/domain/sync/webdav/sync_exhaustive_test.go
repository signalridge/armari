package webdav

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestHuggingFaceURLNormalizationStorageStatsAnd429(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	gotURL, err := armsync.NormalizeHuggingFaceDatasetURL("alice", "my-papers.git")
	if err != nil {
		t.Fatalf("NormalizeHuggingFaceDatasetURL: %v", err)
	}
	if gotURL != "https://huggingface.co/datasets/alice/my-papers" {
		t.Fatalf("got %q", gotURL)
	}
	if !armsync.IsHuggingFaceURL(gotURL) || armsync.IsHuggingFaceURL("https://github.com/alice/repo") {
		t.Fatal("IsHuggingFaceURL mismatch")
	}
	if _, err := armsync.NormalizeHuggingFaceDatasetURL("alice/evil", "repo"); err == nil {
		t.Fatal("expected error for slash in username")
	}

	// Visibility 429 returns *HTTPStatusError with RetryAfter.
	rateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer rateSrv.Close()

	vc := &armsync.HTTPVisibilityChecker{
		Client:          rateSrv.Client(),
		GitHubAPIBase:   rateSrv.URL,
		HuggingFaceBase: rateSrv.URL,
	}
	for _, target := range []string{"https://github.com/a/b", "https://huggingface.co/datasets/a/b"} {
		_, err := vc.Check(ctx, target, "")
		var httpErr *armsync.HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests || httpErr.RetryAfter != 42*time.Second {
			t.Fatalf("Check(%q) err = %v, want HTTPStatusError(429, 42s)", target, err)
		}
	}

	// WebDAV 429 returns *HTTPStatusError with RetryAfter.
	dev := newTestDevice(t, "stats-dev")
	pID := synctest.NewUUIDv7(t)
	pdf := []byte("%PDF-1.4\nstats-bytes\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, dev, pID, "Stats Paper", time.Now().UTC().UnixMilli(), false, pdf)

	stats, err := dev.Engine.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats: %v", err)
	}
	if stats.PaperCount != 1 || stats.UsedBytes != int64(len(pdf)) || stats.RecommendedMaxFiles != armsync.RecommendedMaxFiles || stats.HFQuotaBytes != armsync.HuggingFaceFreeQuotaBytes || stats.NearFileLimit {
		t.Fatalf("unexpected StorageStats: %+v", stats)
	}

	rem429, _ := dev.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: rateSrv.URL + "/dav", Enabled: true}, "")
	_, err = dev.Engine.Sync(ctx, rem429.ID)
	var davErr *armsync.HTTPStatusError
	if !errors.As(err, &davErr) || davErr.StatusCode != http.StatusTooManyRequests || davErr.RetryAfter != 42*time.Second {
		t.Fatalf("WebDAV 429 err = %v, want HTTPStatusError(429, 42s)", err)
	}

	// Remote CRUD helpers.
	branch := "sync-branch"
	enabled := false
	updated, err := dev.Engine.UpdateRemote(ctx, rem429.ID, armsync.RemoteUpdatePatch{Branch: &branch, Enabled: &enabled})
	if err != nil || updated.Branch != "sync-branch" || updated.Enabled {
		t.Fatalf("UpdateRemote = %+v, err=%v", updated, err)
	}
	if err := dev.Engine.SetRemoteToken(rem429.ID, "tok-123"); err != nil {
		t.Fatalf("SetRemoteToken: %v", err)
	}
	if st, err := dev.Engine.RemoteTokenStatus(rem429.ID); err != nil || st != armsync.TokenStatusConfigured {
		t.Fatalf("RemoteTokenStatus = (%q, %v), want (%q, nil)", st, err, armsync.TokenStatusConfigured)
	}
	if err := dev.Engine.ClearRemoteToken(rem429.ID); err != nil {
		t.Fatalf("ClearRemoteToken: %v", err)
	}
	if st, err := dev.Engine.RemoteTokenStatus(rem429.ID); err != nil || st != armsync.TokenStatusAbsent {
		t.Fatalf("RemoteTokenStatus after clear = (%q, %v), want (%q, nil)", st, err, armsync.TokenStatusAbsent)
	}
	if err := dev.Engine.DeleteRemote(ctx, rem429.ID); err != nil {
		t.Fatalf("DeleteRemote: %v", err)
	}
	if _, err := dev.Engine.GetRemote(ctx, rem429.ID); !errors.Is(err, armsync.ErrRemoteNotFound) {
		t.Fatalf("expected ErrRemoteNotFound after delete, got %v", err)
	}
}

func TestWebDAVFailedPushDoesNotCommitLocalImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("u", "tok")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	devA := newTestDevice(t, "atom-a")
	devB := newTestDevice(t, "atom-b")
	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL + "/atom", Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "tok")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL + "/atom", Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "tok")

	t1 := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, p1, "Original", t1, false, []byte("%PDF-1.4\natom\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Both edit title differently; A pushes first; B's edit is later so B must push merged manifest.
	_ = devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'From A', venue = 'SOSP', updated_at = ? WHERE id = ?`, t1+1000, p1)
		return err
	})
	_ = devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'From B', updated_at = ? WHERE id = ?`, t1+5000, p1)
		return err
	})
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Force permanent 412 on every manifest PUT by mutating ETag inside a wrapper handler.
	alwaysFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+ManifestName) {
			http.Error(w, "permanent conflict", http.StatusPreconditionFailed)
			return
		}
		dav.ServeHTTP(w, r)
	}))
	defer alwaysFailSrv.Close()

	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE remotes SET url = ? WHERE id = ?`, alwaysFailSrv.URL+"/atom", remB.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := devB.Engine.Sync(ctx, remB.ID); err == nil {
		t.Fatal("expected sync to fail after exhausting 412 retries")
	}

	// Because manifest PUT failed, Device B's DB must still have its untouched local title and 0 conflicts.
	var titleB string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT title FROM papers WHERE id = ?`, p1).Scan(&titleB); err != nil {
		t.Fatal(err)
	}
	if titleB != "From B" {
		t.Fatalf("failed push partially mutated B title to %q, want 'From B'", titleB)
	}
	conflicts, _ := devB.Engine.ListConflicts(ctx, remB.ID, true)
	if len(conflicts) != 0 {
		t.Fatalf("failed push left %d orphaned conflicts in B DB", len(conflicts))
	}
}

func TestSyncInProgressRejectsConcurrentSync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	dev := newTestDevice(t, "conc-dev")
	rem, err := dev.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL + "/dav", Enabled: true}, "")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = dev.Engine.Sync(ctx, rem.ID)
	}()

	<-started
	_, err = dev.Engine.Sync(ctx, rem.ID)
	close(release)
	wg.Wait()

	if !errors.Is(err, armsync.ErrSyncInProgress) {
		t.Fatalf("concurrent Sync err = %v, want ErrSyncInProgress", err)
	}
	_ = sha256.Sum256(nil)
	_ = hex.EncodeToString(nil)
}
