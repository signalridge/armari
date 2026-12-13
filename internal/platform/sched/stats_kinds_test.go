package sched

import (
	"context"
	"testing"
	"time"

	"github.com/riverqueue/river"
)

// Stats restricted to a set of kinds count only those kinds, so the status bar can leave
// delayed maintenance sweeps out of its "processing" figure.
func TestStatsFilteredByKinds(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	s := newTestScheduler(t, db, nil)
	noop := func(context.Context, *river.Job[testJobArgs]) error { return nil }
	noop2 := func(context.Context, *river.Job[nextJobArgs]) error { return nil }
	if err := Register(s, river.WorkFunc(noop)); err != nil {
		t.Fatal(err)
	}
	if err := Register(s, river.WorkFunc(noop2)); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	later := &river.InsertOpts{ScheduledAt: time.Now().Add(time.Hour)}
	if _, err := Enqueue(ctx, s, testJobArgs{PaperID: "p1"}, JobMeta{PaperID: "p1"}, later); err != nil {
		t.Fatal(err)
	}
	if _, err := Enqueue(ctx, s, nextJobArgs{PaperID: "p2"}, JobMeta{PaperID: "p2"}, later); err != nil {
		t.Fatal(err)
	}
	all, err := s.StatsFiltered(ctx, StatsFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != 2 {
		t.Fatalf("total = %d, want 2", all.Total)
	}
	one, err := s.StatsFiltered(ctx, StatsFilter{Kinds: []string{"test_job"}})
	if err != nil {
		t.Fatal(err)
	}
	if one.Total != 1 || one.Scheduled != 1 {
		t.Fatalf("kind-filtered stats = %+v, want exactly the one test_job", one)
	}
}
