package ops_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/sched"
)

// A rate-limited per-source Discover call pauses only that source's pool key:
// other sources and the background "scrape" pool keep working.
func TestDiscoverAdapter_RateLimitPausesOnlyThatSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	pool := sched.NewProviderPool(3, 30*time.Second)
	adapter := &ops.DiscoverServiceAdapter{
		ConfigFunc: func(_ context.Context) (discover.AllSourcesConfig, map[string]bool) {
			cfg := discover.DefaultAllSourcesConfig(privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)))
			cfg.SemanticScholar.BaseURL = srv.URL
			cfg.SemanticScholar.DisableRateLimit = true
			return cfg, nil
		},
		AcquirePool: func(ctx context.Context, key string) (func(), error) {
			return pool.Acquire(ctx, key, sched.PriorityInteractive)
		},
		OnRateLimit: func(_ context.Context, key string, d time.Duration) {
			pool.Pause(key, d)
		},
	}
	ctx := context.Background()
	if _, err := adapter.Search(ctx, discover.Query{Keywords: "transformers", Limit: 1}, []string{model.DiscoverSourceSemanticScholar}); err != nil {
		t.Fatalf("search: %v", err)
	}
	if _, paused := pool.PausedUntil("discover:" + model.DiscoverSourceSemanticScholar); !paused {
		t.Fatalf("rate-limited source key was not paused")
	}
	for _, key := range []string{"scrape", "discover:" + model.DiscoverSourceArXiv, "discover:" + model.DiscoverSourceCrossref} {
		if _, paused := pool.PausedUntil(key); paused {
			t.Fatalf("pool %q paused by another source's 429", key)
		}
		release, err := pool.Acquire(ctx, key, sched.PriorityInteractive)
		if err != nil {
			t.Fatalf("pool %q unavailable: %v", key, err)
		}
		release()
	}
}

// Cancelling a per-source Discover call frees its discover:<source> pool slot
// promptly, both while the HTTP call is in flight and while the call is still
// queued for the slot.
func TestDiscoverAdapter_CancelFreesPoolSlot(t *testing.T) {
	started := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer srv.Close()

	pool := sched.NewProviderPool(1, 30*time.Second)
	adapter := &ops.DiscoverServiceAdapter{
		ConfigFunc: func(_ context.Context) (discover.AllSourcesConfig, map[string]bool) {
			cfg := discover.DefaultAllSourcesConfig(privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)))
			cfg.SemanticScholar.BaseURL = srv.URL
			cfg.SemanticScholar.DisableRateLimit = true
			return cfg, nil
		},
		AcquirePool: func(ctx context.Context, key string) (func(), error) {
			return pool.Acquire(ctx, key, sched.PriorityInteractive)
		},
	}
	key := "discover:" + model.DiscoverSourceSemanticScholar
	search := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := adapter.Search(ctx, discover.Query{Keywords: "transformers", Limit: 1}, []string{model.DiscoverSourceSemanticScholar})
			done <- err
		}()
		return done
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := search(ctx1)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first search never reached the server")
	}

	// A second call queues behind the held slot; cancelling it must return promptly.
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := search(ctx2)
	// The pool exposes no waiter count, so this settle time is best effort: if the call is not
	// queued yet, it still exercises the already-cancelled path of Acquire.
	time.Sleep(50 * time.Millisecond)
	cancel2()
	select {
	case <-done2:
	case <-time.After(time.Second):
		t.Fatal("queued search did not return after cancel")
	}

	cancel1()
	select {
	case <-done1:
	case <-time.After(time.Second):
		t.Fatal("in-flight search did not return after cancel")
	}
	acq, cancelAcq := context.WithTimeout(context.Background(), time.Second)
	defer cancelAcq()
	release, err := pool.Acquire(acq, key, sched.PriorityInteractive)
	if err != nil {
		t.Fatalf("slot %q not freed within 1s of cancel: %v", key, err)
	}
	release()
}
