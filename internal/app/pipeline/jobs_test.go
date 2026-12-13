package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/testkit"
)

func TestBuildJobArgsRejectsWrongPayloadFieldType(t *testing.T) {
	if _, _, err := BuildJobArgs(EnqueueInput{
		Kind:    KindScrape,
		Payload: []byte(`{"paperId": 5}`),
	}); !errors.Is(err, sched.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for wrong field type, got %v", err)
	}
}

func TestPreprintRecheckSweepIgnoresCanceledPaper(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	lib := testkit.NewLibrary(t, testkit.LibraryConfig{})
	pCanceled := model.Paper{Status: model.StatusOK, Type: "preprint", Title: "Canceled Preprint"}
	if err := lib.Library.CreatePaper(ctx, &pCanceled); err != nil {
		t.Fatal(err)
	}
	pActive := model.Paper{Status: model.StatusOK, Type: "preprint", Title: "Active Preprint"}
	if err := lib.Library.CreatePaper(ctx, &pActive); err != nil {
		t.Fatal(err)
	}

	s, err := sched.Open(ctx, sched.Config{
		Writer: lib.DB.Writer(),
		Reader: lib.DB.Reader(),
		WithTx: lib.DB.WithTx,
		Queues: map[string]river.QueueConfig{
			sched.QueueDefault: {MaxWorkers: 1},
		},
	})
	if err != nil {
		t.Fatalf("sched.Open: %v", err)
	}
	defer func() { _ = s.Stop(context.Background()) }()

	d := Deps{
		DB:      lib.DB,
		Library: lib.Library,
		Sched:   s,
		Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Host:    fakeHost{libDir: lib.LibraryDir},
	}
	// Register a worker only for PreprintRecheckJobArgs; intercept per-paper jobs before external scrape.
	childSeen := make(chan string, 4)
	if err := sched.Register(s, river.WorkFunc(func(ctx context.Context, job *river.Job[PreprintRecheckJobArgs]) error {
		if job.Args.PaperID != "" {
			childSeen <- job.Args.PaperID
			return sched.CompleteTx(ctx, s, job, job.Args.PaperID, nil)
		}
		return d.runPreprintRecheckStage(ctx, job)
	})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.CancelByPaper(ctx, pCanceled.ID); err != nil {
		t.Fatalf("CancelByPaper: %v", err)
	}

	sweep, err := sched.Enqueue(ctx, s, PreprintRecheckJobArgs{}, sched.JobMeta{
		DocKey: "maintenance:preprint_recheck",
	}, nil)
	if err != nil {
		t.Fatalf("Enqueue sweep: %v", err)
	}

	// Wait for sweep job to finalize.
	deadline := time.Now().Add(5 * time.Second)
	var sweepView sched.JobView
	for time.Now().Before(deadline) {
		v, err := s.GetJob(ctx, sweep.Job.ID)
		if err == nil && (v.State == "completed" || v.State == "cancelled" || v.State == "discarded") {
			sweepView = v
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if sweepView.State != "completed" {
		t.Fatalf("sweep job state = %q (errClass=%q lastErr=%q), want completed", sweepView.State, sweepView.ErrorClass, sweepView.LastError)
	}

	select {
	case gotID := <-childSeen:
		if gotID != pActive.ID {
			t.Fatalf("unexpected child paperID %q, want %q", gotID, pActive.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for active preprint child job to be enqueued")
	}
}
