package wire_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape/sites"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/testkit"
)

func TestDeviceSiteOutboundGateAndAutoBibWatcher(t *testing.T) {
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)

	devStore, err := device.Open(ctx, t.TempDir(), device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer devStore.Close()

	libBind, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		DBPath:        seeded.DB.DBPath(),
		AttachmentDir: seeded.LibraryDir,
		NetworkMode:   device.NetworkIdentifiersAndTitle,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	gate := &wire.DeviceSiteOutboundGate{
		Privacy:   privMgr,
		Device:    devStore,
		LibraryID: libBind.ID,
	}

	target := "https://aclanthology.org/N19-1423/"

	// 1. Unapproved host returns CodeConfirmationRequired.
	if err := gate.AuthorizeSite(ctx, target, false); !errors.Is(err, errs.New(errs.CodeConfirmationRequired, "")) {
		t.Fatalf("expected CodeConfirmationRequired before approval, got %v", err)
	}

	// 2. Approve for PurposeSiteScrape -> allowed.
	if _, err := devStore.ApproveOutbound(ctx, libBind.ID, device.PurposeSiteScrape, target); err != nil {
		t.Fatalf("ApproveOutbound: %v", err)
	}
	if err := gate.AuthorizeSite(ctx, target, false); err != nil {
		t.Fatalf("expected approved site allowed, got %v", err)
	}

	// 3. Private paper and offline/no_upstream modes are denied, whereas identifiers_only allows approved URL scrapes.
	if err := gate.AuthorizeSite(ctx, target, true); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied for private paper, got %v", err)
	}
	privMgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	if err := gate.AuthorizeSite(ctx, target, false); err != nil {
		t.Fatalf("expected approved URL scrape allowed in identifiers_only mode, got %v", err)
	}
	privMgr.SetPolicy(privacy.Policy{
		Mode:          privacy.ModeIdentifiersAndTitle,
		DisabledKinds: map[privacy.RequestKind]bool{privacy.KindScrapeIdentifier: true},
	})
	if err := gate.AuthorizeSite(ctx, target, false); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied when KindScrapeIdentifier disabled, got %v", err)
	}
	privMgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeOffline))
	if err := gate.AuthorizeSite(ctx, target, false); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied in offline mode, got %v", err)
	}
	privMgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	// 4. Revocation takes effect immediately.
	if _, err := devStore.RevokeOutboundByTarget(ctx, libBind.ID, device.PurposeSiteScrape, target); err != nil {
		t.Fatalf("RevokeOutboundByTarget: %v", err)
	}
	if err := gate.AuthorizeSite(ctx, target, false); !errors.Is(err, errs.New(errs.CodeConfirmationRequired, "")) {
		t.Fatalf("expected CodeConfirmationRequired after revocation, got %v", err)
	}

	// 5. AutoBibWatcher reacts to event.DomainPaper and rewrites bound .bib.
	col, err := seeded.Library.CreateCollection(ctx, "", "Watched Folder", 0)
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	pub := seeded.Papers[0].Paper
	if err := seeded.Library.AddPapersToCollection(ctx, col.ID, []string{pub.ID}); err != nil {
		t.Fatalf("AddPapersToCollection: %v", err)
	}

	bibPath := filepath.Join(t.TempDir(), "watched.bib")
	if _, err := devStore.UpsertCollectionBib(ctx, device.UpsertCollectionBibInput{
		LibraryID:    libBind.ID,
		CollectionID: col.ID,
		TargetPath:   bibPath,
	}); err != nil {
		t.Fatalf("UpsertCollectionBib: %v", err)
	}

	bus := event.NewBus(event.Options{})
	watcher := wire.StartAutoBibWatcher(ctx, bus, seeded.DB, devStore, libBind.ID)
	defer watcher.Stop()

	newTitle := "Updated Watched Paper Title 2026"
	if _, err := seeded.Library.UpdatePaper(ctx, pub.ID, library.PaperUpdate{
		Title: &newTitle,
	}); err != nil {
		t.Fatalf("UpdatePaper: %v", err)
	}
	bus.Publish(event.DomainPaper, pub.ID)

	deadline := time.Now().Add(waitBudget(3 * time.Second))
	for time.Now().Before(deadline) {
		b, rerr := os.ReadFile(bibPath)
		if rerr == nil && strings.Contains(string(b), newTitle) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	finalBytes, _ := os.ReadFile(bibPath)
	t.Fatalf("AutoBibWatcher did not update %s with %q; content=%q", bibPath, newTitle, string(finalBytes))
	_ = model.StatusOK
}

func TestNewSiteRegistrySharesProviderPoolPauseOn429(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	pool := sched.NewProviderPool(1, 50*time.Millisecond)
	reg := wire.NewSiteRegistry(privMgr, pool, srv.Client())

	_, err := reg.FetchSite(ctx, srv.URL+"/paper", sites.SiteFetchOptions{})
	if err == nil {
		t.Fatal("expected error from 429 response")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit before pool pause, got %d", hits.Load())
	}

	until, paused := pool.PausedUntil("site:generic")
	if !paused || time.Until(until) <= 0 {
		t.Fatalf("expected shared ProviderPool for site:generic to be paused after 429, paused=%v until=%v", paused, until)
	}

	// Second request immediately fails at ProviderPool without issuing another HTTP request.
	if _, err := reg.FetchSite(ctx, srv.URL+"/paper2", sites.SiteFetchOptions{}); err == nil {
		t.Fatal("expected PoolPaused error on immediate retry")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected paused ProviderPool to block second HTTP hit, got %d hits", hits.Load())
	}
}

func TestBuildOpsDepsNilDeviceFailsClosedAndStartRuntimeRunsAutoBibWatcher(t *testing.T) {
	ctx := context.Background()
	bareSeeded := testkit.VisibilityFixture(t)
	tmp := t.TempDir()
	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(tmp, "config.toml"), EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer cfgMgr.Close()
	secStore := secret.NewStore(secret.NewMemoryBackend())

	// 1. Nil Device in Container must produce true nil interfaces (no typed-nil panic) and fail closed.
	bareContainer, err := wire.Open(ctx, bareSeeded.DB, wire.ContainerOptions{
		LibraryDir: bareSeeded.LibraryDir,
		AppVersion: "1.0.0-test",
		Config:     cfgMgr,
		Secrets:    secStore,
		Events:     bus,
	})
	if err != nil {
		t.Fatalf("Open(bare): %v", err)
	}
	origDev := bareContainer.Device
	bareContainer.Device = nil
	defer func() {
		bareContainer.Device = origDev
		_ = bareContainer.Close(context.Background())
	}()

	bareDeps, err := bareContainer.BuildOpsDeps(ctx, wire.OpsDepsOptions{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("BuildOpsDeps(bare): %v", err)
	}
	if bareDeps.Collections.BibStore != nil {
		t.Fatalf("expected nil Collections.BibStore when Container.Device is nil (got non-nil %T)", bareDeps.Collections.BibStore)
	}
	if err := bareDeps.Scrape.OutboundGate.AuthorizeSite(ctx, "https://aclanthology.org/N19-1423/", false); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied when Device is nil, got %v", err)
	}
	bareReg := op.NewRegistry()
	if err := ops.RegisterAll(bareReg, bareDeps); err != nil {
		t.Fatalf("ops.RegisterAll(bare): %v", err)
	}
	if _, err := bareReg.Invoke(ctx, op.Caller{
		Transport: op.TransportCLI,
		Locality:  op.LocalityLocal,
		Principal: "owner",
		Scopes:    op.NewScopes(op.ScopeRead),
	}, "collection-bib.list", []byte(`{}`)); !errors.Is(err, errs.New(errs.CodeUnavailable, "")) {
		t.Fatalf("expected CodeUnavailable from collection-bib.list when Device is nil, got %v", err)
	}

	// 2. StartRuntime starts AutoBibWatcher and Stop tears it down cleanly.
	seeded := testkit.VisibilityFixture(t)
	devStore, err := device.Open(ctx, tmp, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer devStore.Close()

	c, err := wire.Open(ctx, seeded.DB, wire.ContainerOptions{
		LibraryDir: seeded.LibraryDir,
		AppVersion: "1.0.0-test",
		Config:     cfgMgr,
		Device:     devStore,
		Secrets:    secStore,
		Events:     bus,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	col, err := seeded.Library.CreateCollection(ctx, "", "Runtime Watched Folder", 0)
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	pub := seeded.Papers[0].Paper
	if err := seeded.Library.AddPapersToCollection(ctx, col.ID, []string{pub.ID}); err != nil {
		t.Fatalf("AddPapersToCollection: %v", err)
	}
	bibPath := filepath.Join(tmp, "runtime-watched.bib")
	if _, err := devStore.UpsertCollectionBib(ctx, device.UpsertCollectionBibInput{
		LibraryID:    c.LibraryID,
		CollectionID: col.ID,
		TargetPath:   bibPath,
	}); err != nil {
		t.Fatalf("UpsertCollectionBib: %v", err)
	}

	rt, err := c.StartRuntime(ctx, wire.RuntimeOptions{})
	if err != nil {
		t.Fatalf("StartRuntime: %v", err)
	}
	defer func() { _ = rt.Stop(context.Background()) }()

	updatedTitle := "Runtime autobib paper title 2026"
	if _, err := seeded.Library.UpdatePaper(ctx, pub.ID, library.PaperUpdate{Title: &updatedTitle}); err != nil {
		t.Fatalf("UpdatePaper: %v", err)
	}
	bus.Publish(event.DomainPaper, pub.ID)

	deadline := time.Now().Add(waitBudget(3 * time.Second))
	for time.Now().Before(deadline) {
		b, rerr := os.ReadFile(bibPath)
		if rerr == nil && strings.Contains(string(b), updatedTitle) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	finalBytes, _ := os.ReadFile(bibPath)
	t.Fatalf("StartRuntime AutoBibWatcher did not update %s with %q; content=%q", bibPath, updatedTitle, string(finalBytes))
}
