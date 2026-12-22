package wire_test

import (
	"context"
	"database/sql"
	"encoding/json"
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
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

func refreshSubForTest(ctx context.Context, db *store.DB, st *subscription.Store, id string) (subscription.RefreshSummary, error) {
	sub, err := st.Get(ctx, id)
	if err != nil {
		return subscription.RefreshSummary{}, err
	}
	prep := st.PrepareRefresh(ctx, sub)
	if prep.FetchErr != nil {
		sum := subscription.RefreshSummary{SubscriptionID: sub.ID, Error: prep.FetchErr.Error()}
		_ = db.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := subscription.ApplyRefreshTx(ctx, tx, prep)
			return err
		})
		return sum, prep.FetchErr
	}
	var sum subscription.RefreshSummary
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		sum, txErr = subscription.ApplyRefreshTx(ctx, tx, prep)
		return txErr
	})
	if err != nil {
		return subscription.RefreshSummary{SubscriptionID: sub.ID}, err
	}
	return sum, nil
}

func newApprovedTestContainer(t *testing.T) (*wire.Container, *device.Store, string, <-chan struct{}) {
	t.Helper()
	ctx := testContext(t)
	dataDir := t.TempDir()
	libDir := t.TempDir()

	devStore, err := device.Open(ctx, t.TempDir(), device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	binding, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "Test Lib",
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}

	wake := newJobWakeHook()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
		Config:     cfgMgr,
		Device:     devStore,
		LibraryID:  binding.ID,
		Callbacks:  wire.EventCallbacks{OnJobsProgress: wake.Callback},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = c.Close(context.Background())
	})
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	return c, devStore, binding.ID, wake.ch
}

func TestSubscription_SubscriptionOutboundApprovalRedirectAndSharedRateLimit(t *testing.T) {
	ctx := testContext(t)

	var redirTargetHits atomic.Int32
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirTargetHits.Add(1)
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Redirected Feed</title>
  <entry>
    <id>tag:redir:1</id>
    <title>Redirected Entry</title>
    <link href="https://example.org/r1"/>
    <published>2026-02-01T00:00:00Z</published>
  </entry>
</feed>`))
	}))
	defer redirSrv.Close()

	var feedHits atomic.Int32
	var force429 atomic.Bool
	var forceRedirect atomic.Bool
	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feedHits.Add(1)
		if force429.Load() {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if forceRedirect.Load() {
			http.Redirect(w, r, redirSrv.URL+"/moved.xml", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Primary Feed</title>
  <entry>
    <id>tag:pri:1</id>
    <title>Primary Entry</title>
    <link href="https://example.org/p1"/>
    <published>2026-01-15T00:00:00Z</published>
  </entry>
</feed>`))
	}))
	defer rssSrv.Close()

	c, devStore, libID, _ := newApprovedTestContainer(t)

	// 1. Unapproved feed origin is denied fail-closed before any HTTP request is made.
	sub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name:    "Needs Approval",
		Kind:    subscription.KindRSS,
		FeedURL: rssSrv.URL + "/feed.xml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreshSubForTest(ctx, c.DB, c.Subscriptions, sub.ID); !errors.Is(err, subscription.ErrOutboundDenied) {
		t.Fatalf("expected ErrOutboundDenied without approval, got %v", err)
	}
	if feedHits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests without approval, got %d", feedHits.Load())
	}

	// 2. Approve primary RSS origin -> refresh succeeds.
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeFeed, rssSrv.URL); err != nil {
		t.Fatal(err)
	}
	sum, err := refreshSubForTest(ctx, c.DB, c.Subscriptions, sub.ID)
	if err != nil {
		t.Fatalf("Refresh after approval: %v", err)
	}
	if sum.Inserted != 1 || feedHits.Load() != 1 {
		t.Fatalf("unexpected initial refresh summary=%+v hits=%d", sum, feedHits.Load())
	}

	// 3. Redirect to an unapproved host is blocked fail-closed!
	forceRedirect.Store(true)
	if _, err := refreshSubForTest(ctx, c.DB, c.Subscriptions, sub.ID); !errors.Is(err, subscription.ErrOutboundDenied) {
		t.Fatalf("expected ErrOutboundDenied on unapproved redirect target, got %v", err)
	}
	if redirTargetHits.Load() != 0 {
		t.Fatalf("expected 0 hits on unapproved redirect target, got %d", redirTargetHits.Load())
	}

	// 4. Approve redirect target -> refresh completes cleanly.
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeFeed, redirSrv.URL); err != nil {
		t.Fatal(err)
	}
	sum2, err := refreshSubForTest(ctx, c.DB, c.Subscriptions, sub.ID)
	if err != nil || sum2.Inserted != 1 || redirTargetHits.Load() != 1 {
		t.Fatalf("expected redirect success after target approval, sum=%+v hits=%d err=%v", sum2, redirTargetHits.Load(), err)
	}

	// 5. Query subscription enforces PurposeDiscover outbound approval and honors source overrides.
	var arxivQueryHits atomic.Int32
	arxivQSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arxivQueryHits.Add(1)
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>http://arxiv.org/abs/2503.00001v1</id>
    <title>Query Subscription Paper</title>
    <summary>Abstract</summary>
    <author><name>Grace Hopper</name></author>
    <published>2025-03-01T00:00:00Z</published>
  </entry>
</feed>`))
	}))
	defer arxivQSrv.Close()

	c.DiscoverBaseURLOverride = func(cfg *discover.AllSourcesConfig) {
		cfg.ArXiv.BaseURL = arxivQSrv.URL
		cfg.ArXiv.DisableRateLimit = true
	}

	qSub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name:    "Query Approval Watch",
		Kind:    subscription.KindQuery,
		Query:   "graph neural networks",
		Sources: []string{model.DiscoverSourceArXiv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreshSubForTest(ctx, c.DB, c.Subscriptions, qSub.ID); !errors.Is(err, subscription.ErrOutboundDenied) {
		t.Fatalf("expected ErrOutboundDenied for unapproved discover query origin, got %v", err)
	}
	if arxivQueryHits.Load() != 0 {
		t.Fatalf("expected 0 query HTTP hits before PurposeDiscover approval, got %d", arxivQueryHits.Load())
	}
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeDiscover, arxivQSrv.URL); err != nil {
		t.Fatal(err)
	}
	qSum, err := refreshSubForTest(ctx, c.DB, c.Subscriptions, qSub.ID)
	if err != nil || qSum.Inserted != 1 || arxivQueryHits.Load() != 1 {
		t.Fatalf("expected approved query refresh to insert 1 entry, sum=%+v hits=%d err=%v", qSum, arxivQueryHits.Load(), err)
	}

	// 6. Pool pause on 429: RSS 429 inside River worker pauses the "scrape" pool only.
	forceRedirect.Store(false)
	force429.Store(true)
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	var jobID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.SubscriptionRefreshJobArgs{ID: sub.ID}, sched.JobMeta{DocKey: "sub:" + sub.ID}, nil)
		if err != nil {
			return err
		}
		jobID = res.Job.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	waitDeadline := time.Now().Add(waitBudget(5 * time.Second))
	for time.Now().Before(waitDeadline) {
		if pausedUntil, paused := c.Sched.Pool().PausedUntil("scrape"); paused && pausedUntil.After(time.Now()) {
			break
		}
		v, gErr := c.Sched.GetJob(ctx, jobID)
		if gErr == nil && v.State == "retryable" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, paused := c.Sched.Pool().PausedUntil("scrape"); !paused {
		t.Fatalf("expected shared 'scrape' pool paused after 429 in subscription_refresh")
	}

	// Discover uses per-source pool keys, so the scrape pause must not block it.
	if _, paused := c.Sched.Pool().PausedUntil("discover:" + model.DiscoverSourceArXiv); paused {
		t.Fatalf("discover pool key paused by a scrape 429")
	}
}

func TestSubscription_SubscriptionScheduleRespectsIntervalMinutes(t *testing.T) {
	ctx := testContext(t)
	var dueHits, freshHits, disabledHits atomic.Int32

	makeSrv := func(hits *atomic.Int32, id string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>` + id + `</title>
  <entry>
    <id>tag:` + id + `:1</id>
    <title>Paper ` + id + `</title>
    <published>2026-01-01T00:00:00Z</published>
  </entry>
</feed>`))
		}))
	}
	dueSrv := makeSrv(&dueHits, "due")
	defer dueSrv.Close()
	freshSrv := makeSrv(&freshHits, "fresh")
	defer freshSrv.Close()
	disabledSrv := makeSrv(&disabledHits, "disabled")
	defer disabledSrv.Close()

	c, devStore, libID, wake := newApprovedTestContainer(t)
	for _, u := range []string{dueSrv.URL, freshSrv.URL, disabledSrv.URL} {
		if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeFeed, u); err != nil {
			t.Fatal(err)
		}
	}

	dueSub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name:            "Due Sub",
		Kind:            subscription.KindRSS,
		FeedURL:         dueSrv.URL + "/a.xml",
		IntervalMinutes: 15,
	})
	if err != nil {
		t.Fatal(err)
	}
	freshSub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name:            "Fresh Sub",
		Kind:            subscription.KindRSS,
		FeedURL:         freshSrv.URL + "/b.xml",
		IntervalMinutes: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	disBool := false
	if _, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name:    "Disabled Sub",
		Kind:    subscription.KindRSS,
		FeedURL: disabledSrv.URL + "/c.xml",
		Enabled: &disBool,
	}); err != nil {
		t.Fatal(err)
	}

	// Mark freshSub as recently fetched 5 minutes ago so it is NOT due yet.
	fiveMinAgo := time.Now().Add(-5 * time.Minute).UnixMilli()
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE subscriptions SET last_fetched_at = ? WHERE id = ?`, fiveMinAgo, freshSub.ID); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	var sweepID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.SubscriptionScheduleJobArgs{}, sched.JobMeta{DocKey: "maintenance:subscription_schedule"}, nil)
		if err != nil {
			return err
		}
		sweepID = res.Job.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, ctx, wake, "subscription_schedule", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, sweepID)
		if err != nil {
			return false, err
		}
		return wire.SchedViewToModel(v).Status == model.JobDone, nil
	})

	waitUntil(t, ctx, wake, "due subscription refreshed", func() (bool, error) {
		got, err := c.Subscriptions.Get(ctx, dueSub.ID)
		if err != nil {
			return false, err
		}
		return got.LastFetchedAt != nil && dueHits.Load() == 1, nil
	})

	if freshHits.Load() != 0 {
		t.Fatalf("expected non-due subscription to be skipped, got %d hits", freshHits.Load())
	}
	if disabledHits.Load() != 0 {
		t.Fatalf("expected disabled subscription to be skipped, got %d hits", disabledHits.Load())
	}
}

type fakeScraper struct {
	name  string
	sends scrape.QueryKind
	fn    func(context.Context, scrape.Draft) ([]scrape.Patch, error)
}

func (f fakeScraper) Name() string            { return f.name }
func (f fakeScraper) Sends() scrape.QueryKind { return f.sends }
func (f fakeScraper) Applies(d scrape.Draft) bool {
	return d.DOI != "" || d.ArXivID != "" || d.Title != ""
}
func (f fakeScraper) Scrape(ctx context.Context, d scrape.Draft) (scrape.Patch, error) {
	ps, err := f.ScrapeCandidates(ctx, d)
	if err != nil {
		return scrape.Patch{}, err
	}
	return ps[0], nil
}
func (f fakeScraper) ScrapeCandidates(ctx context.Context, d scrape.Draft) ([]scrape.Patch, error) {
	return f.fn(ctx, d)
}

func TestSubscription_WeeklyPreprintRecheckPreservesKeyAndUserFields(t *testing.T) {
	ctx := testContext(t)
	c, _, _, wake := newApprovedTestContainer(t)

	// 1. Seed three preprints:
	// - pStillPreprint: upstream only returns arXiv preprint -> must NOT change type or metadata.
	// - pPublished: upstream returns Crossref conference record -> must promote to conference,
	//   update DOI/Year while KEEPING citation_key and user-edited Venue ("My Workshop").
	// - pPrivate: private=1 -> must be skipped completely (0 upstream queries).
	yr2024 := 2024
	pStill := model.Paper{
		Status:      model.StatusOK,
		Type:        "preprint",
		Title:       "Only On ArXiv Preprint Paper",
		Year:        &yr2024,
		Venue:       "arXiv preprint",
		ArXivID:     "2401.10001",
		CitationKey: "KeepPreKey2024",
	}
	if err := c.Library.CreatePaper(ctx, &pStill); err != nil {
		t.Fatal(err)
	}

	pPub := model.Paper{
		Status:      model.StatusOK,
		Type:        "preprint",
		Title:       "Promoted Conference Preprint Paper",
		Year:        &yr2024,
		Venue:       "My Custom Venue",
		ArXivID:     "2401.20002",
		CitationKey: "UserCustomCitKey99",
	}
	if err := c.Library.CreatePaper(ctx, &pPub); err != nil {
		t.Fatal(err)
	}
	// Mark Venue as user-edited (`field_sources["venue"] = "user"`).
	userVenue := "My Custom Venue"
	if _, err := c.Library.UpdatePaper(ctx, pPub.ID, library.PaperUpdate{
		Venue: &userVenue,
	}); err != nil {
		t.Fatal(err)
	}

	pPriv := model.Paper{
		Status:      model.StatusOK,
		Type:        "preprint",
		Title:       "Secret Private Preprint Paper",
		ArXivID:     "2401.30003",
		Private:     true,
		CitationKey: "PrivateKey2024",
	}
	if err := c.Library.CreatePaper(ctx, &pPriv); err != nil {
		t.Fatal(err)
	}

	var queriedArXiv atomic.Int32
	var queriedPrivate atomic.Bool
	c.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{
			fakeScraper{
				name:  scrape.SourceCrossref,
				sends: scrape.QueryIdentifier,
				fn: func(_ context.Context, d scrape.Draft) ([]scrape.Patch, error) {
					if d.ArXivID == pPriv.ArXivID || strings.Contains(d.Title, "Secret Private") {
						queriedPrivate.Store(true)
					}
					if d.ArXivID == pPub.ArXivID {
						yr := 2025
						return []scrape.Patch{{
							Source:     scrape.SourceCrossref,
							Type:       "conference",
							Title:      "Promoted Conference Preprint Paper",
							Year:       &yr,
							Venue:      "NeurIPS",
							VenueShort: "NeurIPS",
							DOI:        "10.5555/neurips.2025.20002",
							IsPreprint: false,
						}}, nil
					}
					return nil, scrape.ErrNotFound
				},
			},
			fakeScraper{
				name:  scrape.SourceArXiv,
				sends: scrape.QueryIdentifier,
				fn: func(_ context.Context, d scrape.Draft) ([]scrape.Patch, error) {
					if d.ArXivID == pPriv.ArXivID {
						queriedPrivate.Store(true)
					}
					queriedArXiv.Add(1)
					if d.ArXivID == pStill.ArXivID {
						yr := 2024
						return []scrape.Patch{{
							Source:     scrape.SourceArXiv,
							Type:       "preprint",
							Title:      "Only On ArXiv Preprint Paper",
							Year:       &yr,
							Venue:      "arXiv preprint",
							ArXivID:    pStill.ArXivID,
							IsPreprint: true,
						}}, nil
					}
					return nil, scrape.ErrNotFound
				},
			},
		}
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	enqueueSweep := func(force bool) int64 {
		var id int64
		if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
			res, err := c.Sched.InsertTx(ctx, tx, pipeline.PreprintRecheckJobArgs{Force: force}, sched.JobMeta{DocKey: "maintenance:preprint_recheck"}, nil)
			if err != nil {
				return err
			}
			id = res.Job.ID
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}

	jobID := enqueueSweep(false)
	waitUntil(t, ctx, wake, "preprint_recheck sweep", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, jobID)
		if err != nil {
			return false, err
		}
		return wire.SchedViewToModel(v).Status == model.JobDone, nil
	})
	waitUntil(t, ctx, wake, "all preprint_recheck jobs terminal", func() (bool, error) {
		var active int
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM river_job WHERE kind = 'preprint_recheck' AND state IN ('available','pending','running','retryable','scheduled')`).Scan(&active)
		return active == 0, err
	})

	if queriedPrivate.Load() {
		t.Fatalf("private preprint must never be queried externally")
	}

	// Verify pStill stayed a preprint with unchanged fields + rechecked watermark in preprint_rechecks.
	gotStill, err := c.Library.GetPaper(ctx, pStill.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotStill.Type != "preprint" || gotStill.DOI != "" || gotStill.CitationKey != "KeepPreKey2024" {
		t.Fatalf("expected pStill unchanged as preprint, got %+v", gotStill)
	}
	if _, ok, err := c.LastPreprintRecheckAt(ctx, pStill.ID); err != nil || !ok {
		t.Fatalf("expected preprint_rechecks watermark recorded for pStill, ok=%v err=%v", ok, err)
	}

	// Verify pPub promoted to conference, updated DOI/Year, preserved ArXivID, CitationKey, AND user-edited Venue!
	gotPub, err := c.Library.GetPaper(ctx, pPub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotPub.Type != "conference" {
		t.Fatalf("expected pPub promoted to type=conference, got %q", gotPub.Type)
	}
	if gotPub.DOI != "10.5555/neurips.2025.20002" {
		t.Fatalf("expected formal DOI applied, got %q", gotPub.DOI)
	}
	if gotPub.Year == nil || *gotPub.Year != 2025 {
		t.Fatalf("expected year=2025 applied, got %v", gotPub.Year)
	}
	if gotPub.ArXivID != "2401.20002" {
		t.Fatalf("expected arXiv ID preserved, got %q", gotPub.ArXivID)
	}
	if gotPub.CitationKey != "UserCustomCitKey99" {
		t.Fatalf("expected citation key strictly preserved, got %q", gotPub.CitationKey)
	}
	if gotPub.Venue != "My Custom Venue" || gotPub.FieldSources["venue"] != "user" {
		t.Fatalf("expected user-edited venue preserved, got venue=%q fs=%v", gotPub.Venue, gotPub.FieldSources)
	}
	rawJSON, _ := json.Marshal(gotPub)
	if !strings.Contains(string(rawJSON), "preprint_promoted_at") {
		t.Fatalf("expected preprint_promoted_at recorded in Extra: %s", string(rawJSON))
	}

	// 2. Subsequent weekly sweep within <7 days (Force=false) must NOT re-hit upstream for pStill.
	hitsBeforeSecondSweep := queriedArXiv.Load()
	jobID2 := enqueueSweep(false)
	waitUntil(t, ctx, wake, "second weekly sweep", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, jobID2)
		if err != nil {
			return false, err
		}
		return wire.SchedViewToModel(v).Status == model.JobDone, nil
	})
	if queriedArXiv.Load() != hitsBeforeSecondSweep {
		t.Fatalf("expected second sweep within 7 days to skip recently checked preprint, hits went %d -> %d", hitsBeforeSecondSweep, queriedArXiv.Load())
	}
}

type recordedFixture struct {
	URL         string `json:"url"`
	StatusCode  int    `json:"statusCode"`
	ContentType string `json:"contentType"`
	Body        string `json:"body"`
}

func loadRecordedMetadataBody(t *testing.T, name string) (string, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "metadata", "responses", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	var rf recordedFixture
	if err := json.Unmarshal(raw, &rf); err != nil {
		t.Fatalf("decode fixture %s: %v", name, err)
	}
	return rf.ContentType, rf.Body
}

func TestRealS2FixtureDoesNotPromoteUnpublishedPreprint(t *testing.T) {
	ctx := testContext(t)
	arxivCT, arxivBody := loadRecordedMetadataBody(t, "a80edf7cbbe362ba400a61145b7d1038f094a799a8800173434e44286da32e92.json")
	s2CT, s2Body := loadRecordedMetadataBody(t, "f08aed669f979d7f6f84752c924f985a9ca648c339ee88a6adb8d29a211c0654.json")

	arxivSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", arxivCT)
		_, _ = w.Write([]byte(arxivBody))
	}))
	defer arxivSrv.Close()

	s2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", s2CT)
		if r.URL.Path == "/paper/search" {
			_, _ = w.Write([]byte(`{"total":1,"offset":0,"data":[` + s2Body + `]}`))
			return
		}
		_, _ = w.Write([]byte(s2Body))
	}))
	defer s2Srv.Close()

	s2Disc := discover.NewSemanticScholarProvider(discover.SourceConfig{
		Enabled:          true,
		BaseURL:          s2Srv.URL,
		DisableRateLimit: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
	})
	discRes, err := s2Disc.Search(ctx, discover.Query{Keywords: "Mistral 7B", Limit: 5})
	if err != nil || len(discRes) != 1 {
		t.Fatalf("discover S2 search: res=%+v err=%v", discRes, err)
	}
	if discRes[0].Type != "preprint" || !discRes[0].IsPreprint {
		t.Fatalf("expected discover S2 Mistral 7B classified as preprint, got Type=%q IsPreprint=%v Venue=%q DOI=%q",
			discRes[0].Type, discRes[0].IsPreprint, discRes[0].Venue, discRes[0].DOI)
	}

	c, _, _, wake := newApprovedTestContainer(t)
	c.ScrapersOverride = func(cfg scrape.AllSourcesConfig) []scrape.Scraper {
		axID, _ := scrape.NewArXivScrapers(scrape.SourceConfig{
			Enabled: true, BaseURL: arxivSrv.URL, DisableRateLimit: true, Privacy: cfg.Privacy,
		})
		s2ID, _ := scrape.NewSemanticScholarScrapers(scrape.SourceConfig{
			Enabled: true, BaseURL: s2Srv.URL, DisableRateLimit: true, Privacy: cfg.Privacy,
		})
		return []scrape.Scraper{axID, s2ID}
	}

	yr2023 := 2023
	p := model.Paper{
		Status:      model.StatusOK,
		Type:        "preprint",
		Title:       "Mistral 7B",
		Year:        &yr2023,
		Venue:       "arXiv",
		ArXivID:     "2310.06825",
		CitationKey: "jiang2023mistral",
	}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	var jobID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.PreprintRecheckJobArgs{PaperID: p.ID, Force: true}, sched.JobMeta{PaperID: p.ID, DocKey: "net:" + p.ID}, nil)
		if err == nil {
			jobID = res.Job.ID
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "preprint_recheck mistral", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, jobID)
		if err != nil {
			return false, err
		}
		return wire.SchedViewToModel(v).Status == model.JobDone, nil
	})

	got, err := c.Library.GetPaper(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != "preprint" || got.Extra["preprint_promoted_at"] != nil {
		t.Fatalf("unpublished arXiv preprint was falsely promoted: Type=%q Venue=%q Volume=%q DOI=%q promotedAt=%v",
			got.Type, got.Venue, got.Volume, got.DOI, got.Extra["preprint_promoted_at"])
	}
}

func TestUserLockedTypeAllowsFormalFields(t *testing.T) {
	ctx := testContext(t)
	c, _, _, wake := newApprovedTestContainer(t)

	yr2024 := 2024
	p := model.Paper{
		Status:      model.StatusOK,
		Type:        "preprint",
		Title:       "Locked Type Preprint",
		Year:        &yr2024,
		ArXivID:     "2405.12345",
		CitationKey: "keepkey2024",
	}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	userType := "preprint"
	if _, err := c.Library.UpdatePaper(ctx, p.ID, library.PaperUpdate{Type: &userType}); err != nil {
		t.Fatal(err)
	}

	c.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{
			fakeScraper{
				name:  scrape.SourceCrossref,
				sends: scrape.QueryIdentifier,
				fn: func(_ context.Context, _ scrape.Draft) ([]scrape.Patch, error) {
					yr2025 := 2025
					return []scrape.Patch{{
						Source:     scrape.SourceCrossref,
						Type:       "conference",
						Title:      "Locked Type Preprint",
						Year:       &yr2025,
						Venue:      "NeurIPS",
						DOI:        "10.5555/neurips.2025.99",
						IsPreprint: false,
					}}, nil
				},
			},
		}
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	var jobID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.PreprintRecheckJobArgs{PaperID: p.ID, Force: true}, sched.JobMeta{PaperID: p.ID, DocKey: "net:" + p.ID}, nil)
		if err == nil {
			jobID = res.Job.ID
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "preprint_recheck locked type", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, jobID)
		if err != nil {
			return false, err
		}
		return wire.SchedViewToModel(v).Status == model.JobDone, nil
	})

	got, err := c.Library.GetPaper(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != "preprint" || got.DOI != "10.5555/neurips.2025.99" || got.Venue != "NeurIPS" {
		t.Fatalf("expected user-locked type preserved and formal fields applied: Type=%q DOI=%q Venue=%q", got.Type, got.DOI, got.Venue)
	}
}

func TestPerPaperSweepIsolationAndNoopPreservesRevision(t *testing.T) {
	ctx := testContext(t)
	c, _, _, wake := newApprovedTestContainer(t)

	yr := 2024
	noopPaper := model.Paper{
		Status:      model.StatusOK,
		Type:        "preprint",
		Title:       "Unchanged ArXiv Preprint",
		Year:        &yr,
		ArXivID:     "2401.00001",
		CitationKey: "noop2024",
	}
	if err := c.Library.CreatePaper(ctx, &noopPaper); err != nil {
		t.Fatal(err)
	}
	oldTime := int64(1_700_000_000_000)
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, oldTime, noopPaper.ID); err != nil {
		t.Fatal(err)
	}
	var beforeRev int64
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT revision FROM papers WHERE id = ?`, noopPaper.ID).Scan(&beforeRev)

	c.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{
			fakeScraper{
				name:  scrape.SourceArXiv,
				sends: scrape.QueryIdentifier,
				fn: func(_ context.Context, d scrape.Draft) ([]scrape.Patch, error) {
					if d.ArXivID == "2401.99999" {
						return nil, &scrape.ScrapeError{
							Class:   model.ErrNeedsUser,
							Source:  scrape.SourceDBLP,
							Code:    http.StatusForbidden,
							Message: "Anubis anti-bot challenge",
						}
					}
					return []scrape.Patch{{
						Source:     scrape.SourceArXiv,
						Type:       "preprint",
						IsPreprint: true,
						Title:      d.Title,
						ArXivID:    d.ArXivID,
					}}, nil
				},
			},
			fakeScraper{
				name:  scrape.SourceCrossref,
				sends: scrape.QueryIdentifier,
				fn: func(_ context.Context, d scrape.Draft) ([]scrape.Patch, error) {
					if d.ArXivID == "2401.77777" {
						yr25 := 2025
						return []scrape.Patch{{
							Source: scrape.SourceCrossref,
							Type:   "conference",
							Title:  "Second Good Preprint",
							Year:   &yr25,
							Venue:  "ICML",
							DOI:    "10.5555/icml.2025.77",
						}}, nil
					}
					return nil, scrape.ErrNotFound
				},
			},
		}
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	var noopJobID int64
	_ = c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.PreprintRecheckJobArgs{PaperID: noopPaper.ID}, sched.JobMeta{PaperID: noopPaper.ID, DocKey: "net:" + noopPaper.ID}, nil)
		if err == nil {
			noopJobID = res.Job.ID
		}
		return err
	})
	waitUntil(t, ctx, wake, "noop preprint job", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, noopJobID)
		if err != nil {
			return false, err
		}
		return v.State == "completed" || v.State == "cancelled" || v.State == "discarded", nil
	})

	var gotRev, gotUpd int64
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT revision, updated_at FROM papers WHERE id = ?`, noopPaper.ID).Scan(&gotRev, &gotUpd)
	if gotRev != beforeRev || gotUpd != oldTime {
		t.Fatalf("no-op preprint recheck mutated paper revision=%d (want %d) updated_at=%d (want %d)", gotRev, beforeRev, gotUpd, oldTime)
	}

	badPaper := model.Paper{Status: model.StatusOK, Type: "preprint", Title: "First Failing Preprint", ArXivID: "2401.99999", CitationKey: "bad2024"}
	goodPaper := model.Paper{Status: model.StatusOK, Type: "preprint", Title: "Second Good Preprint", ArXivID: "2401.77777", CitationKey: "good2024"}
	if err := c.Library.CreatePaper(ctx, &badPaper); err != nil {
		t.Fatal(err)
	}
	if err := c.Library.CreatePaper(ctx, &goodPaper); err != nil {
		t.Fatal(err)
	}
	_, _ = c.DB.Writer().ExecContext(ctx, `UPDATE papers SET updated_at = 100 WHERE id = ?`, badPaper.ID)
	_, _ = c.DB.Writer().ExecContext(ctx, `UPDATE papers SET updated_at = 200 WHERE id = ?`, goodPaper.ID)

	var sweepID int64
	_ = c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.PreprintRecheckJobArgs{}, sched.JobMeta{DocKey: "maintenance:preprint_recheck"}, nil)
		if err == nil {
			sweepID = res.Job.ID
		}
		return err
	})
	waitUntil(t, ctx, wake, "sweep done", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, sweepID)
		if err != nil {
			return false, err
		}
		return v.State == "completed" || v.State == "cancelled" || v.State == "discarded", nil
	})
	waitUntil(t, ctx, wake, "all per-paper preprint jobs terminal", func() (bool, error) {
		var active int
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM river_job WHERE kind = 'preprint_recheck' AND state IN ('available','pending','running','retryable','scheduled')`).Scan(&active)
		return active == 0, err
	})

	afterGood, _ := c.Library.GetPaper(ctx, goodPaper.ID)
	if afterGood.DOI != "10.5555/icml.2025.77" || afterGood.Type != "conference" {
		t.Fatalf("first preprint failure affected second preprint: DOI=%q Type=%q", afterGood.DOI, afterGood.Type)
	}
}

func TestSubscriptionScheduleDoesNotRepeatOnFailureAnd404Permanent(t *testing.T) {
	ctx := testContext(t)
	var badFeedHits, notFoundHits atomic.Int32
	badFeedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		badFeedHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html>maintenance html, not rss/atom</html>`))
	}))
	defer badFeedSrv.Close()

	notFoundSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		notFoundHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer notFoundSrv.Close()

	unapprovedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer unapprovedSrv.Close()

	c, devStore, libID, wake := newApprovedTestContainer(t)
	for _, u := range []string{badFeedSrv.URL, notFoundSrv.URL} {
		if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeFeed, u); err != nil {
			t.Fatal(err)
		}
	}

	unapprovedSub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name: "Unapproved 24h Sub", Kind: subscription.KindRSS, FeedURL: unapprovedSrv.URL + "/rss.xml", IntervalMinutes: 1440,
	})
	if err != nil {
		t.Fatal(err)
	}
	failingSub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name: "Broken XML 24h Sub", Kind: subscription.KindRSS, FeedURL: badFeedSrv.URL + "/rss.xml", IntervalMinutes: 1440,
	})
	if err != nil {
		t.Fatal(err)
	}
	notFoundSub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name: "Gone 404 24h Sub", Kind: subscription.KindRSS, FeedURL: notFoundSrv.URL + "/404.xml", IntervalMinutes: 1440,
	})
	if err != nil {
		t.Fatal(err)
	}
	twentyFiveHoursAgo := time.Now().Add(-25 * time.Hour).UnixMilli()
	_, _ = c.DB.Writer().ExecContext(ctx, `UPDATE subscriptions SET last_fetched_at = ? WHERE id IN (?, ?)`, twentyFiveHoursAgo, failingSub.ID, notFoundSub.ID)

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	runSweepAndDrain := func() {
		var sweepID int64
		if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
			res, err := c.Sched.InsertTx(ctx, tx, pipeline.SubscriptionScheduleJobArgs{}, sched.JobMeta{DocKey: "maintenance:subscription_schedule"}, nil)
			if err == nil {
				sweepID = res.Job.ID
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, ctx, wake, "sweep done", func() (bool, error) {
			v, err := c.Sched.GetJob(ctx, sweepID)
			if err != nil {
				return false, err
			}
			return wire.SchedViewToModel(v).Status == model.JobDone, nil
		})
		waitUntil(t, ctx, wake, "all subscription_refresh terminal", func() (bool, error) {
			var active int
			err := c.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM river_job WHERE kind = 'subscription_refresh' AND state IN ('available','pending','running','retryable','scheduled')`).Scan(&active)
			return active == 0, err
		})
	}

	runSweepAndDrain()
	runSweepAndDrain()

	var unapprovedJobs, failingJobs, notFoundJobs int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM river_job WHERE kind = 'subscription_refresh' AND json_extract(args, '$.id') = ?`, unapprovedSub.ID).Scan(&unapprovedJobs)
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM river_job WHERE kind = 'subscription_refresh' AND json_extract(args, '$.id') = ?`, failingSub.ID).Scan(&failingJobs)
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM river_job WHERE kind = 'subscription_refresh' AND json_extract(args, '$.id') = ?`, notFoundSub.ID).Scan(&notFoundJobs)

	if unapprovedJobs != 1 || failingJobs != 1 || notFoundJobs != 1 {
		t.Fatalf("expected 1 job per failing 24h subscription across 2 sweeps, got unapproved=%d failing=%d 404=%d", unapprovedJobs, failingJobs, notFoundJobs)
	}
	if badFeedHits.Load() != 1 || notFoundHits.Load() != 1 {
		t.Fatalf("expected 1 HTTP hit each (404/bad XML permanent, no retry storm), got badXML=%d 404=%d", badFeedHits.Load(), notFoundHits.Load())
	}
}

func TestOutboundFailClosed_DiscoverApproval_AndRefreshAllFailure(t *testing.T) {
	ctx := testContext(t)

	var unapprovedFeedHits, unapprovedDiscoverHits atomic.Int32
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		unapprovedFeedHits.Add(1)
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><title>F</title></feed>`))
	}))
	defer feedSrv.Close()

	discSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		unapprovedDiscoverHits.Add(1)
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"></feed>`))
	}))
	defer discSrv.Close()

	// 1. Container missing Device / LibraryID binding must fail CLOSED.
	cDefault, _, _, _ := newTestContainer(t)
	setTestNetworkMode(t, ctx, cDefault, device.NetworkIdentifiersAndTitle)
	cDefault.LibraryID = ""
	subDef, err := cDefault.Subscriptions.Create(ctx, subscription.CreateInput{
		Name: "Unapproved Default", Kind: subscription.KindRSS, FeedURL: feedSrv.URL + "/a.xml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, defErr := refreshSubForTest(ctx, cDefault.DB, cDefault.Subscriptions, subDef.ID); !errors.Is(defErr, subscription.ErrOutboundDenied) {
		t.Fatalf("expected ErrOutboundDenied when LibraryID unset, got %v", defErr)
	}
	if unapprovedFeedHits.Load() != 0 {
		t.Fatalf("container without LibraryID failed open and sent %d HTTP requests", unapprovedFeedHits.Load())
	}

	// 2. Approved container WITH OutboundApprover set, zero PurposeDiscover grants:
	c, devStore, libID, _ := newApprovedTestContainer(t)
	c.DiscoverBaseURLOverride = func(cfg *discover.AllSourcesConfig) {
		cfg.ArXiv.BaseURL = discSrv.URL
		cfg.ArXiv.DisableRateLimit = true
	}
	if _, discErr := c.NewDiscoverBackend().Search(ctx, discover.Query{Keywords: "attention", Limit: 5}, []string{model.DiscoverSourceArXiv}); !errors.Is(discErr, subscription.ErrOutboundDenied) {
		t.Fatalf("expected ErrOutboundDenied without PurposeDiscover grant, got %v", discErr)
	}
	if unapprovedDiscoverHits.Load() != 0 {
		t.Fatalf("NewDiscoverBackend.Search bypassed OutboundApprover and sent %d HTTP requests", unapprovedDiscoverHits.Load())
	}
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeDiscover, discSrv.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewDiscoverBackend().Search(ctx, discover.Query{Keywords: "attention", Limit: 5}, []string{model.DiscoverSourceArXiv}); err != nil {
		t.Fatalf("expected discover search to succeed after PurposeDiscover grant, got %v", err)
	}
	if unapprovedDiscoverHits.Load() != 1 {
		t.Fatalf("expected 1 discover hit after PurposeDiscover grant, got %d", unapprovedDiscoverHits.Load())
	}

	// 3. subscription.refresh {} when 100% of subscriptions fail with ErrOutboundDenied must fail, not succeed!
	if _, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name: "Denied Sub", Kind: subscription.KindRSS, FeedURL: feedSrv.URL + "/denied.xml",
	}); err != nil {
		t.Fatal(err)
	}
	bus := event.NewBus(event.Options{})
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	reg := op.NewRegistry()
	if err := ops.RegisterSubscription(reg, ops.SubscriptionDeps{
		Subscriptions: c.Subscriptions,
		Jobs:          &ops.SchedJobBackend{Sched: c.Sched},
		PaperAdder:    c.NewFeedPaperAdder(),
		DB:            c.DB,
		Bus:           bus,
		ShortWait:     30 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeWrite, op.ScopeOnline),
		AllowPrivate: true,
	}
	if resAll, allErr := reg.Invoke(ctx, caller, "subscription.refresh", []byte(`{"requestId":"ref-all-denied"}`)); allErr == nil {
		t.Fatalf("subscription.refresh {} succeeded with nil error when 100%% of subscriptions failed with ErrOutboundDenied: %s", string(resAll.JSON))
	}
}

func TestWire_FeedPaperAdderAndSharedDiscoverService(t *testing.T) {
	ctx := testContext(t)

	var crossrefHits atomic.Int32
	var crossrefMailto atomic.Value
	crossrefSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossrefMailto.Store(r.URL.Query().Get("mailto"))
		if crossrefHits.Add(1) == 1 {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"items":[]}}`))
	}))
	defer crossrefSrv.Close()

	var arxivCalls atomic.Int32
	arxivSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arxivCalls.Add(1)
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>http://arxiv.org/abs/2503.00001v1</id>
    <published>2025-03-01T00:00:00Z</published>
    <title>Shared Limiter Preprint</title>
    <summary>Preprint abstract</summary>
    <author><name>Ada Lovelace</name></author>
    <link rel="alternate" type="text/html" href="https://arxiv.org/abs/2503.00001"/>
  </entry>
</feed>`))
	}))
	defer arxivSrv.Close()

	unusedSrv := httptest.NewServer(http.NotFoundHandler())
	defer unusedSrv.Close()

	c, devStore, libID, _ := newApprovedTestContainer(t)
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if _, err := c.Config.Apply(ctx, map[string]any{
		"privacy.crossref_mailto": "polite@example.org",
	}, c.Config.Snapshot().Revision); err != nil {
		t.Fatalf("apply crossref_mailto: %v", err)
	}
	c.DiscoverBaseURLOverride = func(cfg *discover.AllSourcesConfig) {
		cfg.ArXiv.BaseURL = arxivSrv.URL
		cfg.ArXiv.DisableRateLimit = true
		cfg.Crossref.BaseURL = crossrefSrv.URL
		cfg.Crossref.DisableRateLimit = true
		cfg.OpenAlex.BaseURL = unusedSrv.URL
		cfg.OpenReview.BaseURL = unusedSrv.URL
	}
	for _, u := range []string{arxivSrv.URL, crossrefSrv.URL} {
		if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeDiscover, u); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Crossref query subscription receives 429; shared discover.Service cooldown blocks immediate discover.search without second HTTP hit.
	qSub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name: "Crossref 429", Kind: subscription.KindQuery, Query: "shared limiter", Sources: []string{model.DiscoverSourceCrossref},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreshSubForTest(ctx, c.DB, c.Subscriptions, qSub.ID); err == nil {
		t.Fatalf("expected 429 refresh error on crossref")
	}
	if got, _ := crossrefMailto.Load().(string); got != "polite@example.org" {
		t.Fatalf("CrossrefMailto = %q, want %q from config.toml", got, "polite@example.org")
	}
	resp, err := c.NewDiscoverBackend().Search(ctx, discover.Query{Keywords: "shared limiter", Limit: 5}, []string{model.DiscoverSourceCrossref})
	if err != nil {
		t.Fatalf("discover.search after 429: %v", err)
	}
	if crossrefHits.Load() != 1 {
		t.Fatalf("expected shared discover.Service cooldown to suppress second Crossref HTTP call, got hits=%d", crossrefHits.Load())
	}
	var crossrefSt model.DiscoverProviderStatus
	for _, st := range resp.Providers {
		if st.Source == model.DiscoverSourceCrossref {
			crossrefSt = st
			break
		}
	}
	if crossrefSt.Status != model.ProviderStatusRateLimited {
		t.Fatalf("expected RateLimited provider status on crossref from shared discover.Service cooldown, got %+v", resp.Providers)
	}

	// 2. ArXiv query subscription -> feed.list -> feed.add through Container.NewFeedPaperAdder() creates paper with citation key, OAEvidence, and Date.
	aSub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name: "ArXiv Watch", Kind: subscription.KindQuery, Query: "shared limiter preprint", Sources: []string{model.DiscoverSourceArXiv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreshSubForTest(ctx, c.DB, c.Subscriptions, aSub.ID); err != nil {
		t.Fatalf("refresh arxiv query sub: %v", err)
	}

	bus := event.NewBus(event.Options{})
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	reg := op.NewRegistry()
	if err := ops.RegisterDiscover(reg, ops.DiscoverDeps{
		Discover: c.NewDiscoverBackend(),
		DB:       c.DB,
		Cache:    ops.NewDiscoverCache(ops.DefaultDiscoverCacheMaxBytes, ops.DefaultDiscoverCacheTTL),
	}); err != nil {
		t.Fatal(err)
	}
	if err := ops.RegisterSubscription(reg, ops.SubscriptionDeps{
		Subscriptions: c.Subscriptions,
		Jobs:          &ops.SchedJobBackend{Sched: c.Sched},
		PaperAdder:    c.NewFeedPaperAdder(),
		DB:            c.DB,
		Bus:           bus,
		ShortWait:     30 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}

	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    libID,
		Principal:    "owner",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeWrite, op.ScopeOnline),
		AllowPrivate: true,
	}
	listPayload, _ := json.Marshal(ops.FeedListIn{SubscriptionID: aSub.ID})
	listRes, err := reg.Invoke(ctx, caller, "feed.list", listPayload)
	if err != nil {
		t.Fatalf("feed.list: %v", err)
	}
	var listOut ops.FeedListOut
	if err := json.Unmarshal(listRes.JSON, &listOut); err != nil {
		t.Fatal(err)
	}
	if len(listOut.Data) != 1 {
		t.Fatalf("expected 1 feed entry, got %d", len(listOut.Data))
	}
	addPayload, _ := json.Marshal(ops.FeedAddIn{
		WriteMeta: op.WriteMeta{RequestID: "wire-feed-add-1"},
		EntryID:   listOut.Data[0].ID,
	})
	addRes, err := reg.Invoke(ctx, caller, "feed.add", addPayload)
	if err != nil {
		t.Fatalf("feed.add: %v", err)
	}
	var addOut ops.FeedAddOut
	if err := json.Unmarshal(addRes.JSON, &addOut); err != nil {
		t.Fatal(err)
	}
	p, err := c.Library.GetPaper(ctx, addOut.PaperID)
	if err != nil {
		t.Fatalf("GetPaper: %v", err)
	}
	if p.Type != "preprint" || p.CitationKey == "" || p.Date == "" {
		t.Fatalf("unexpected paper from Container.NewFeedPaperAdder: type=%q key=%q date=%q", p.Type, p.CitationKey, p.Date)
	}
	if ev, ok := model.ParseOpenAccessEvidence(p.Extra); !ok || ev.Criterion != model.OAEvidenceArXiv {
		t.Fatalf("expected arXiv OA evidence on feed-added paper, got extra=%v", p.Extra)
	}

	// 3. BuildOpsDeps fails closed if Library or Subscriptions is missing.
	partialLib := &wire.Container{DB: c.DB, Subscriptions: c.Subscriptions}
	if _, err := partialLib.BuildOpsDeps(ctx, wire.OpsDepsOptions{}); err == nil {
		t.Fatalf("expected BuildOpsDeps with nil Library to fail closed")
	}
	partialSub := &wire.Container{DB: c.DB, Library: c.Library}
	if _, err := partialSub.BuildOpsDeps(ctx, wire.OpsDepsOptions{}); err == nil {
		t.Fatalf("expected BuildOpsDeps with nil Subscriptions to fail closed")
	}
}

func TestDiscoverCrossOriginRedirectScrubsCredentials(t *testing.T) {
	ctx := testContext(t)
	c, devStore, libID, _ := newApprovedTestContainer(t)
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)

	var targetQuery, targetAuth, targetAPIKey, targetCookie string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetQuery = r.URL.RawQuery
		targetAuth = r.Header.Get("Authorization")
		targetAPIKey = r.Header.Get("x-api-key")
		targetCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"id":"https://openalex.org/W42","title":"Redirected Paper","publication_year":2025}]}`))
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/works?api_key=oa-secret&mailto=u@example.org&search=attention", http.StatusFound)
	}))
	defer originSrv.Close()

	if err := c.Secrets.Set(ctx, secret.SlotOpenAlexAPIKey, "oa-secret"); err != nil {
		t.Fatal(err)
	}
	c.DiscoverBaseURLOverride = func(cfg *discover.AllSourcesConfig) {
		cfg.OpenAlex.BaseURL = originSrv.URL
		cfg.OpenAlex.DisableRateLimit = true
	}
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeDiscover, originSrv.URL); err != nil {
		t.Fatal(err)
	}

	if _, err := c.NewDiscoverBackend().Search(ctx, discover.Query{Keywords: "attention", Limit: 5}, []string{model.DiscoverSourceOpenAlex}); err != nil {
		t.Fatalf("discover.search with cross-origin redirect: %v", err)
	}
	if strings.Contains(targetQuery, "api_key") || strings.Contains(targetQuery, "mailto") || !strings.Contains(targetQuery, "search=attention") {
		t.Fatalf("discover cross-origin redirect query = %q, want api_key/mailto stripped and search preserved", targetQuery)
	}
	if targetAuth != "" || targetAPIKey != "" || targetCookie != "" {
		t.Fatalf("discover cross-origin redirect leaked headers: auth=%q api-key=%q cookie=%q", targetAuth, targetAPIKey, targetCookie)
	}
}
