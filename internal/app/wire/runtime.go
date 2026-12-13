package wire

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/pipeline"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
)

// RuntimeOptions configures background services attached to a Container by
// both production composition roots (desktop and headless serve).
type RuntimeOptions struct {
	// OnConfigChanged is called whenever config.Manager.Generation() advances
	// after Container network/service reconfiguration has run.
	OnConfigChanged func(ctx context.Context)

	// BatteryInterval and OnBatteryTick optionally run a periodic battery policy
	// callback (used by desktop; nil in headless serve).
	BatteryInterval time.Duration
	OnBatteryTick   func(ctx context.Context)

	// WatchDBInterval overrides the PRAGMA data_version poll interval (default 2s).
	WatchDBInterval time.Duration

	// AutoSyncCheckInterval overrides how often StartRuntime checks for remotes
	// with AutoSyncIntervalMinutes > 0 that are due for a periodic sync (default 1m).
	AutoSyncCheckInterval time.Duration
}

// ContainerRuntime owns the live background execution of a Container:
// River scheduler, external service prober, DB external-write watcher,
// event.DomainConfig live-reload subscriber, and optional battery guard.
type ContainerRuntime struct {
	c         *Container
	cancel    context.CancelFunc
	autoBib   *AutoBibWatcher
	wg        sync.WaitGroup
	stopOnce  sync.Once
	stopError error
}

// StartRuntime starts the River job scheduler, external service prober,
// DB external-change watcher, and live event.DomainConfig reload subscriber.
// Both desktop and headless serve use this single routine so background work
// and live config reloads behave identically in both modes.
func (c *Container) StartRuntime(ctx context.Context, opts RuntimeOptions) (*ContainerRuntime, error) {
	if c == nil {
		return nil, errors.New("wire: container is nil")
	}
	if c.Sched == nil {
		return nil, errors.New("wire: scheduler is missing")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if err := c.StartSched(ctx); err != nil {
		return nil, err
	}
	if c.ServiceMgr != nil {
		c.ServiceMgr.Start(ctx)
	}

	watchCtx, cancel := context.WithCancel(context.Background())
	if c.Quota != nil {
		c.Quota.StartPeriodicFlush(watchCtx, 30*time.Second)
	}
	rt := &ContainerRuntime{
		c:      c,
		cancel: cancel,
	}

	watchInterval := opts.WatchDBInterval
	if watchInterval <= 0 {
		watchInterval = 30 * time.Second
	}
	if c.DB != nil && c.Events != nil {
		changesCh := c.DB.WatchChanges(watchCtx, watchInterval)
		lastWatermark, _ := c.publicWatermark(watchCtx)
		rt.wg.Add(1)
		go func() {
			defer rt.wg.Done()
			for {
				select {
				case <-watchCtx.Done():
					return
				case _, ok := <-changesCh:
					if !ok {
						return
					}
					if c.Sched != nil {
						c.Sched.NotifyWake()
					}
					// A polled database change cannot be attributed to public
					// data, so by default it is a local-only hint (M-R-09).
					// Remote clients still need to learn about external writes
					// that produce no attributed event, so an ID-less public
					// tick goes out when (and only when) the public watermark
					// moved; a private-only change leaves it unchanged.
					//
					// An unreadable watermark fails closed: the tick stays
					// local-only, because a public tick on every error would
					// let a slow or failing read turn every private-only write
					// into a remote signal. lastWatermark is not advanced, so
					// the first successful read afterwards still reports any
					// public change made in between.
					cur, err := c.publicWatermark(watchCtx)
					switch {
					case err != nil:
						slog.Warn("public watermark unreadable; database-change tick stays local-only", "err", err)
					case cur != lastWatermark:
						lastWatermark = cur
						c.Events.Publish(event.DomainPaper)
						c.Events.Publish(event.DomainJob)
						continue
					}
					c.Events.PublishPrivate(event.DomainPaper)
					c.Events.PublishPrivate(event.DomainJob)
				}
			}
		}()
	}

	if c.Events != nil && c.DB != nil && c.Device != nil && strings.TrimSpace(c.LibraryID) != "" {
		rt.autoBib = StartAutoBibWatcher(watchCtx, c.Events, c.DB, c.Device, c.LibraryID)
	}

	if opts.OnBatteryTick != nil {
		interval := opts.BatteryInterval
		if interval <= 0 {
			interval = 30 * time.Second
		}
		rt.wg.Add(1)
		go func() {
			defer rt.wg.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			opts.OnBatteryTick(watchCtx)
			for {
				select {
				case <-watchCtx.Done():
					return
				case <-ticker.C:
					opts.OnBatteryTick(watchCtx)
				}
			}
		}()
	}

	if c.Events != nil && c.Config != nil {
		sub := c.Events.Subscribe(16)
		rt.wg.Add(1)
		go func() {
			defer rt.wg.Done()
			defer sub.Close()
			lastGen := c.Config.Generation()
			// An approval grant or revoke changes the policy revision but not the
			// config generation, and it decides whether a remote parse service is
			// confirmed, so the watcher follows both.
			lastRev := c.devicePolicyRevision(watchCtx)
			for {
				select {
				case <-watchCtx.Done():
					return
				case ev, ok := <-sub.C():
					if !ok {
						return
					}
					if ev.Domain != event.DomainConfig {
						continue
					}
					gen := c.Config.Generation()
					rev := c.devicePolicyRevision(watchCtx)
					if gen == lastGen && rev == lastRev {
						continue
					}
					lastGen, lastRev = gen, rev
					_ = c.ReconfigureServices(watchCtx)
					if opts.OnConfigChanged != nil {
						opts.OnConfigChanged(watchCtx)
					}
				}
			}
		}()
	}

	autoSyncInterval := opts.AutoSyncCheckInterval
	if autoSyncInterval <= 0 {
		autoSyncInterval = time.Minute
	}
	if c.DB != nil && c.DB.Writer() != nil && c.Sched != nil {
		rt.wg.Add(1)
		go func() {
			defer rt.wg.Done()
			ticker := time.NewTicker(autoSyncInterval)
			defer ticker.Stop()
			for {
				select {
				case <-watchCtx.Done():
					return
				case <-ticker.C:
					c.enqueueDueAutoSyncs(watchCtx)
				}
			}
		}()
	}

	return rt, nil
}

// devicePolicyRevision returns the device store's outbound policy revision, or
// 0 when there is no device store.
func (c *Container) devicePolicyRevision(ctx context.Context) int64 {
	if c == nil || c.Device == nil {
		return 0
	}
	r, err := c.Device.PolicyRevision(ctx)
	if err != nil {
		return 0
	}
	return r
}

func (c *Container) enqueueDueAutoSyncs(ctx context.Context) {
	if c == nil || c.DB == nil || c.DB.Writer() == nil || c.Sched == nil || !c.RemoteSyncEnabled() {
		return
	}
	eng, err := c.SyncEngine(ctx)
	if err != nil {
		return
	}
	remotes, err := eng.ListRemotes(ctx)
	if err != nil {
		return
	}
	now := time.Now()
	for _, r := range remotes {
		mins := r.Options.AutoSyncIntervalMinutes
		if !r.Enabled || mins <= 0 {
			continue
		}
		if mins > armsync.MaxAutoSyncIntervalMinutes {
			mins = armsync.MaxAutoSyncIntervalMinutes
		}
		interval := time.Duration(mins) * time.Minute
		if r.LastSyncAt != nil && now.Sub(time.UnixMilli(*r.LastSyncAt)) < interval {
			continue
		}
		if err := c.checkSyncAllowed(ctx, r.URL); err != nil {
			continue
		}
		dedupeKey := sched.DedupeKey(pipeline.KindSync, r.ID, "auto")
		var active int
		if qErr := c.DB.Reader().QueryRowContext(ctx, `
			SELECT COUNT(1)
			FROM sched_jobs sj
			JOIN river_job rj ON rj.id = sj.river_job_id
			WHERE sj.dedupe_key = ?
			  AND rj.state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
		`, dedupeKey).Scan(&active); qErr == nil && active > 0 {
			continue
		}
		_ = c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
			args := pipeline.SyncJobArgs{RemoteID: r.ID}
			_, err := c.Sched.InsertTx(ctx, tx, args, sched.JobMeta{
				DocKey:    args.GetDocKey(),
				DedupeKey: dedupeKey,
				Priority:  sched.PriorityBackground,
			}, nil)
			return err
		})
	}
}

// Stop cancels watchers, stops the external service prober, and drains the
// River scheduler. Calling Stop multiple times is safe.
func (r *ContainerRuntime) Stop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.stopOnce.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
		r.wg.Wait()
		if r.autoBib != nil {
			r.autoBib.Stop()
		}
		if r.c != nil && r.c.ServiceMgr != nil {
			r.c.ServiceMgr.Stop()
		}
		if r.c != nil && r.c.Sched != nil {
			stopCtx := ctx
			if stopCtx == nil || stopCtx.Err() != nil {
				var cancel context.CancelFunc
				stopCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
			}
			r.stopError = r.c.Sched.Stop(stopCtx)
			if r.c.Quota != nil {
				if qerr := r.c.Quota.Stop(stopCtx); qerr != nil && r.stopError == nil {
					r.stopError = qerr
				}
			}
		} else if r.c != nil && r.c.Quota != nil {
			stopCtx := ctx
			if stopCtx == nil || stopCtx.Err() != nil {
				var cancel context.CancelFunc
				stopCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
			}
			r.stopError = r.c.Quota.Stop(stopCtx)
		}
	})
	return r.stopError
}
