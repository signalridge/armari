package sched

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signalridge/armari/internal/platform/event"
)

const (
	defaultMaxPendingEvents = 256
	defaultFlushBatchSize   = 64
)

// ProgressBatchEvent is a coalesced batch of job state transitions emitted to
// EventSink using internal/platform/event coalescing and an authoritative Stats snapshot.
type ProgressBatchEvent struct {
	Seq            uint64   `json:"seq"`
	Type           string   `json:"type"`
	PaperIDs       []string `json:"paperIds,omitempty"`
	JobIDs         []string `json:"jobIds,omitempty"`
	LatestJob      *JobView `json:"latestJob,omitempty"`
	StartedCount   int      `json:"startedCount"`
	CompletedCount int      `json:"completedCount"`
	FailedCount    int      `json:"failedCount"`
	SkippedCount   int      `json:"skippedCount"`
	CanceledCount  int      `json:"canceledCount"`
	SnoozedCount   int      `json:"snoozedCount"`
	RetriedCount   int      `json:"retriedCount,omitempty"`
	DroppedCount   int      `json:"droppedCount,omitempty"`
	Stats          Stats    `json:"stats"`
	TimestampMS    int64    `json:"timestampMs"`
}

// EventSink receives coalesced progress events.
type EventSink interface {
	PublishProgress(ev ProgressBatchEvent)
}

// EventSinkFunc adapts a function to EventSink.
type EventSinkFunc func(ev ProgressBatchEvent)

// PublishProgress calls f(ev).
func (f EventSinkFunc) PublishProgress(ev ProgressBatchEvent) {
	if f != nil {
		f(ev)
	}
}

type rawProgressEvent struct {
	kind    string // started | completed | failed | skipped | canceled | snoozed | retried | queue_paused | queue_resumed
	paperID string
	count   int
	job     *JobView
	// jobID names the job a job-less event (progress callbacks) is about, so
	// consumers can classify it by that job's privacy.
	jobID int64
	// jobIDs names every job a bulk transition (retry-by-status, requeue,
	// paper-level cancel) touched, so consumers can classify them by privacy
	// instead of falling back to an unattributed public tick. The coalescing bus
	// merges at most maxCoalescedIDs ids per envelope, so these are carried here,
	// not through the bus.
	jobIDs []int64
}

// ProgressCoalescer coalesces committed River job IDs via platform/event.Bus
// and reads a single authoritative Stats snapshot per drained batch (E-09).
type ProgressCoalescer struct {
	sink           EventSink
	bus            *event.Bus
	sub            *event.Subscription
	window         time.Duration
	fetchStats     func(ctx context.Context) (Stats, error)
	maxPending     int
	flushBatchSize int

	mu          sync.Mutex
	running     bool
	pending     []rawProgressEvent
	dropped     int
	seq         atomic.Uint64
	cachedStats Stats
	stopCh      chan struct{}
	doneCh      chan struct{}
}

// NewProgressCoalescer creates a bounded coalescing progress publisher backed by platform/event.Bus.
func NewProgressCoalescer(
	sink EventSink,
	window time.Duration,
	fetchStats func(ctx context.Context) (Stats, error),
) *ProgressCoalescer {
	if window <= 0 {
		window = DefaultCoalesceWindow
	}
	return &ProgressCoalescer{
		sink:           sink,
		bus:            event.NewBus(event.Options{}),
		window:         window,
		fetchStats:     fetchStats,
		maxPending:     defaultMaxPendingEvents,
		flushBatchSize: defaultFlushBatchSize,
	}
}

// Start begins the background coalescing loop.
func (c *ProgressCoalescer) Start(ctx context.Context) {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return
	}
	c.running = true
	c.sub = c.bus.Subscribe(defaultMaxPendingEvents)
	c.stopCh = make(chan struct{})
	c.doneCh = make(chan struct{})
	stopCh := c.stopCh
	doneCh := c.doneCh
	sub := c.sub
	c.mu.Unlock()

	go c.loop(ctx, sub, stopCh, doneCh)
}

// Stop flushes any remaining pending events and waits for the background loop to exit.
func (c *ProgressCoalescer) Stop() {
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return
	}
	stopCh := c.stopCh
	doneCh := c.doneCh
	sub := c.sub
	c.sub = nil
	c.running = false
	c.mu.Unlock()

	close(stopCh)
	<-doneCh
	if sub != nil {
		sub.Close()
	}
}

// Emit publishes a transition to platform/event.Bus without blocking or querying SQLite.
// The coalescer's bus must stay unscoped: a scoped bus carries a privacy
// classifier that reads the database on every Publish.
func (c *ProgressCoalescer) Emit(ev rawProgressEvent) {
	if c == nil || c.sink == nil {
		return
	}
	id := "queue"
	if ev.job != nil && ev.job.ID != 0 {
		id = "river:" + strconv.FormatInt(ev.job.ID, 10)
	} else if ev.jobID != 0 {
		id = "river:" + strconv.FormatInt(ev.jobID, 10)
	} else if len(ev.jobIDs) > 0 {
		id = "river:" + strconv.FormatInt(ev.jobIDs[0], 10)
	} else if ev.paperID != "" {
		id = "paper:" + ev.paperID
	}

	c.mu.Lock()
	if len(c.pending) >= c.maxPending {
		copy(c.pending, c.pending[1:])
		c.pending[len(c.pending)-1] = ev
		c.dropped++
	} else {
		c.pending = append(c.pending, ev)
	}
	c.mu.Unlock()

	c.bus.Publish(event.DomainJob, id)
}

func (c *ProgressCoalescer) loop(ctx context.Context, sub *event.Subscription, stopCh chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)

	var timer *time.Timer
	var timerC <-chan time.Time

	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
			timerC = nil
		}
	}
	defer stopTimer()

	// Envelopes received from sub.C() in this loop are no longer in the channel
	// for Drain, so they are carried into the next flush.
	var carried []event.Envelope

	for {
		select {
		case <-ctx.Done():
			c.flush(context.Background(), sub, &carried)
			return
		case <-stopCh:
			c.flush(context.Background(), sub, &carried)
			return
		case env, ok := <-sub.C():
			if ok {
				carried = append(carried, env)
			}
			c.mu.Lock()
			n := len(c.pending)
			c.mu.Unlock()
			if n >= c.flushBatchSize {
				stopTimer()
				c.flush(ctx, sub, &carried)
			} else if n > 0 && timer == nil {
				timer = time.NewTimer(c.window)
				timerC = timer.C
			}
		case <-timerC:
			timer = nil
			timerC = nil
			c.flush(ctx, sub, &carried)
		}
	}
}

func (c *ProgressCoalescer) flush(ctx context.Context, sub *event.Subscription, carried *[]event.Envelope) {
	var busEnvs []event.Envelope
	if carried != nil {
		busEnvs = *carried
		*carried = nil
	}
	if sub != nil {
		busEnvs = event.Coalesce(append(busEnvs, sub.Drain()...))
	}

	c.mu.Lock()
	batch := c.pending
	c.pending = nil
	dropped := c.dropped
	c.dropped = 0
	stats := c.cachedStats
	c.mu.Unlock()

	if len(batch) == 0 && len(busEnvs) == 0 {
		return
	}

	if c.fetchStats != nil {
		qCtx, cancel := context.WithTimeout(ctx, time.Second)
		fresh, err := c.fetchStats(qCtx)
		cancel()
		if err == nil {
			stats = fresh
			c.mu.Lock()
			c.cachedStats = fresh
			c.mu.Unlock()
		}
	}

	out := ProgressBatchEvent{
		Seq:          c.seq.Add(1),
		Type:         "batch",
		DroppedCount: dropped,
		Stats:        stats,
		TimestampMS:  time.Now().UnixMilli(),
	}
	seenJobs := make(map[string]struct{})
	for _, env := range busEnvs {
		for _, id := range env.IDs {
			if _, ok := seenJobs[id]; !ok {
				seenJobs[id] = struct{}{}
				out.JobIDs = append(out.JobIDs, id)
			}
		}
	}
	addJob := func(id int64) {
		if id == 0 {
			return
		}
		key := "river:" + strconv.FormatInt(id, 10)
		if _, ok := seenJobs[key]; !ok {
			seenJobs[key] = struct{}{}
			out.JobIDs = append(out.JobIDs, key)
		}
	}
	// The bus drops ids once an envelope would carry more than maxCoalescedIDs,
	// so job ids come from the raw events too. Events the pending buffer had to
	// drop cannot be attributed; "queue" marks them as unresolvable, which keeps
	// the resulting tick public rather than silently private.
	if dropped > 0 {
		if _, ok := seenJobs["queue"]; !ok {
			seenJobs["queue"] = struct{}{}
			out.JobIDs = append(out.JobIDs, "queue")
		}
	}
	seenPaper := make(map[string]struct{}, len(batch))
	for _, ev := range batch {
		addJob(ev.jobID)
		if ev.job != nil {
			addJob(ev.job.ID)
		}
		for _, id := range ev.jobIDs {
			addJob(id)
		}
		if ev.paperID != "" {
			if _, ok := seenPaper[ev.paperID]; !ok {
				seenPaper[ev.paperID] = struct{}{}
				out.PaperIDs = append(out.PaperIDs, ev.paperID)
			}
		}
		if ev.job != nil {
			jCopy := *ev.job
			out.LatestJob = &jCopy
		}
		switch ev.kind {
		case "started":
			out.StartedCount++
		case "completed":
			out.CompletedCount++
		case "failed":
			out.FailedCount++
		case "skipped":
			out.SkippedCount++
		case "canceled":
			out.CanceledCount++
		case "snoozed":
			out.SnoozedCount++
		case "retried":
			n := ev.count
			if n <= 0 {
				n = 1
			}
			out.RetriedCount += n
		case "queue_paused", "queue_resumed":
			if len(batch) == 1 {
				out.Type = ev.kind
			}
		}
	}

	if c.sink != nil {
		c.sink.PublishProgress(out)
	}
}
