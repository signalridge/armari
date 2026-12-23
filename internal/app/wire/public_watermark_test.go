package wire

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/event"
)

// The polled database-change tick reaches remote clients only when the public
// watermark moved: a write that touches private papers alone stays local-only,
// an external write to a public paper produces an ID-less public tick.
func TestPolledChangeTickIsPublicOnlyWhenPublicWatermarkMoves(t *testing.T) {
	ctx := context.Background()
	c, _, _ := openLocalTestContainer(t, nil)
	exec := func(q string, args ...any) {
		t.Helper()
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, q, args...)
			return err
		}); err != nil {
			t.Fatalf("exec: %v", err)
		}
	}
	for i, row := range []struct {
		id      string
		private int
	}{{"pub", 0}, {"priv", 1}} {
		exec(`INSERT INTO papers (id, seq, status, type, title, year, citation_key, private, added_at, updated_at)
			VALUES (?, ?, 'ok', 'article', 'T', 2024, ?, ?, 1000, 1000)`, row.id, i+1, "k"+row.id, row.private)
	}

	sub := c.Events.Subscribe(64)
	defer sub.Close()
	rt, err := c.StartRuntime(ctx, RuntimeOptions{WatchDBInterval: 25 * time.Millisecond})
	if err != nil {
		t.Fatalf("StartRuntime: %v", err)
	}
	defer func() { _ = rt.Stop(context.Background()) }()

	tick := newTickWatcher(t, sub)
	tick.settle(ctx, t, c)

	exec(`UPDATE papers SET title = 'edited', updated_at = 5000 WHERE id = 'priv'`)
	if private, ok := tick.next(10 * time.Second); !ok || !private {
		t.Fatalf("private-only change: got a tick (ok=%v private=%v), want a local-only tick", ok, private)
	}
	if pub := tick.publicWithin(300 * time.Millisecond); pub != 0 {
		t.Fatalf("private-only change was followed by %d public ticks", pub)
	}

	exec(`UPDATE papers SET title = 'edited', updated_at = 6000 WHERE id = 'pub'`)
	if !tick.nextPublic(10 * time.Second) {
		t.Fatal("public external change: got no public tick")
	}

	// A public paper turning private moves the watermark too (count changes).
	exec(`UPDATE papers SET private = 1 WHERE id = 'pub'`)
	if !tick.nextPublic(10 * time.Second) {
		t.Fatal("public->private change: got no public tick")
	}
}

// tickWatcher reads the polled database-change ticks (one DomainPaper envelope
// per poll) so a test can wait for them instead of sleeping.
type tickWatcher struct {
	sub *event.Subscription
}

func newTickWatcher(t *testing.T, sub *event.Subscription) *tickWatcher {
	t.Helper()
	return &tickWatcher{sub: sub}
}

// next waits for the next poll tick and reports whether it was local-only.
func (w *tickWatcher) next(timeout time.Duration) (private, ok bool) {
	deadline := time.After(timeout)
	for {
		select {
		case env := <-w.sub.C():
			if env.Domain == event.DomainPaper {
				return env.Private, true
			}
		case <-deadline:
			return false, false
		}
	}
}

// nextPublic waits for a public tick. It skips local-only ticks: the job
// scheduler's own housekeeping writes cause those at any time.
func (w *tickWatcher) nextPublic(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		private, ok := w.next(time.Until(deadline))
		if !ok {
			return false
		}
		if !private {
			return true
		}
	}
}

// publicWithin counts public ticks that arrive in the window. It is only used
// for a best-effort negative check after the awaited tick has been seen.
func (w *tickWatcher) publicWithin(window time.Duration) int {
	n := 0
	deadline := time.After(window)
	for {
		select {
		case env := <-w.sub.C():
			if env.Domain == event.DomainPaper && !env.Private {
				n++
			}
		case <-deadline:
			return n
		}
	}
}

// drain drops every tick that is already queued.
func (w *tickWatcher) drain() {
	for {
		select {
		case <-w.sub.C():
		default:
			return
		}
	}
}

// settle waits until the start-up work has finished moving the public
// watermark. The run-on-start periodic jobs are inserted a variable time after
// the scheduler starts (seconds on a loaded machine) and each insert moves the
// watermark once. It waits for both rows, then writes private-only changes
// until two consecutive polls report a local-only tick: the poller handles
// changes in order, so that tick proves it has seen the inserted jobs.
func (w *tickWatcher) settle(ctx context.Context, t *testing.T, c *Container) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		var n int
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind IN ('preprint_recheck', 'retraction_check')`).Scan(&n); err != nil {
			t.Fatalf("count periodic jobs: %v", err)
		}
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("run-on-start periodic jobs were not inserted within 60s")
		}
		time.Sleep(50 * time.Millisecond)
	}
	quiet := 0
	for i := 0; quiet < 2; i++ {
		if i > 50 {
			t.Fatal("poller never reported a local-only tick after the periodic jobs were inserted")
		}
		w.drain() // drop ticks queued before this barrier write
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET title = ?, updated_at = ? WHERE id = 'priv'`, "settle", 2000+i)
			return err
		}); err != nil {
			t.Fatalf("settle write: %v", err)
		}
		private, ok := w.next(10 * time.Second)
		if !ok {
			t.Fatal("no poll tick after the settle write")
		}
		if private {
			quiet++
		} else {
			quiet = 0
		}
	}
}

// An unreadable watermark fails closed: no public tick while reads fail, and
// the public change made meanwhile is reported by the first successful read.
func TestUnreadableWatermarkKeepsTickLocalAndRecovers(t *testing.T) {
	ctx := context.Background()
	c, _, _ := openLocalTestContainer(t, nil)
	exec := func(q string) {
		t.Helper()
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q); return err }); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO papers (id, seq, status, type, title, year, citation_key, private, added_at, updated_at)
		VALUES ('pub', 1, 'ok', 'article', 'T', 2024, 'kpub', 0, 1000, 1000),
		       ('priv', 2, 'ok', 'article', 'T', 2024, 'kpriv', 1, 1000, 1000)`)
	sub := c.Events.Subscribe(64)
	defer sub.Close()
	rt, err := c.StartRuntime(ctx, RuntimeOptions{WatchDBInterval: 25 * time.Millisecond})
	if err != nil {
		t.Fatalf("StartRuntime: %v", err)
	}
	defer func() { _ = rt.Stop(context.Background()) }()
	tick := newTickWatcher(t, sub)
	tick.settle(ctx, t, c)

	saved := publicWatermarkTimeoutNS.Load()
	defer publicWatermarkTimeoutNS.Store(saved)
	publicWatermarkTimeoutNS.Store(int64(time.Nanosecond)) // every read now times out
	exec(`UPDATE papers SET title = 'x', updated_at = 7000 WHERE id = 'pub'`)
	if private, ok := tick.next(10 * time.Second); !ok || !private {
		t.Fatalf("failing watermark: got a tick (ok=%v private=%v), want a local-only tick", ok, private)
	}
	if pub := tick.publicWithin(300 * time.Millisecond); pub != 0 {
		t.Fatalf("failing watermark was followed by %d public ticks", pub)
	}
	publicWatermarkTimeoutNS.Store(saved)
	exec(`UPDATE papers SET title = 'y' WHERE id = 'pub'`) // wakes the poller
	if !tick.nextPublic(10 * time.Second) {
		t.Fatal("recovered watermark did not report the public change made while reads failed")
	}
}
