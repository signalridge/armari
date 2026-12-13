package ops_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/testkit"
)

func TestSchedJobOpsRetryConflict(t *testing.T) {
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)
	s, jb := newTestSchedBackend(t, seeded.DB, false)
	lib, err := library.New(seeded.DB)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}

	r := op.NewRegistry()
	if err := ops.RegisterJobs(r, ops.JobDeps{
		Jobs: jb,
		DB:   seeded.DB,
	}); err != nil {
		t.Fatalf("RegisterJobs: %v", err)
	}

	pubPaper := seeded.Papers[0].Paper
	var idPub, idPubSibling int64
	if err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		r1, err := s.InsertTx(ctx, tx, pipeline.IdentifyJobArgs{PaperID: pubPaper.ID, RunTag: "op-parent"}, sched.JobMeta{
			PaperID: pubPaper.ID,
			DocKey:  pubPaper.ID,
		}, nil)
		if err != nil {
			return err
		}
		idPub = r1.Job.ID

		r3, err := s.InsertTx(ctx, tx, pipeline.EmbedJobArgs{PaperID: pubPaper.ID, ModelID: "op-sib"}, sched.JobMeta{
			PaperID: pubPaper.ID,
			DocKey:  pubPaper.ID,
		}, nil)
		if err != nil {
			return err
		}
		idPubSibling = r3.Job.ID
		return nil
	}); err != nil {
		t.Fatalf("insert test jobs: %v", err)
	}
	_ = lib

	owner := localOwnerCaller()
	jobStr := fmt.Sprintf("river:%d", idPub)

	if _, err := r.Invoke(ctx, owner, "job.get", mustMarshal(t, ops.JobGetIn{ID: jobStr})); err != nil {
		t.Fatalf("job.get: %v", err)
	}
	if _, err := r.Invoke(ctx, owner, "job.cancel", mustMarshal(t, ops.JobCancelIn{ID: jobStr})); err != nil {
		t.Fatalf("job.cancel: %v", err)
	}
	sibView, _ := s.GetJob(ctx, idPubSibling)
	if sibView.State == "cancelled" {
		t.Fatalf("single-job cancel must NOT cancel independent sibling on same paper")
	}

	// Retrying a canceled job whose dedupe_key now has an active job must fail with CodeConflict (#10).
	var idCanceled, idActive int64
	if err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		r1, err := s.InsertTx(ctx, tx, pipeline.ScrapeJobArgs{PaperID: pubPaper.ID, RunTag: "c1"}, sched.JobMeta{
			PaperID:   pubPaper.ID,
			DocKey:    "net:" + pubPaper.ID,
			DedupeKey: "op-dup-retry",
		}, nil)
		if err != nil {
			return err
		}
		idCanceled = r1.Job.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelJob(ctx, idCanceled); err != nil {
		t.Fatal(err)
	}
	if err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		r2, err := s.InsertTx(ctx, tx, pipeline.ScrapeJobArgs{PaperID: pubPaper.ID, RunTag: "c2"}, sched.JobMeta{
			PaperID:   pubPaper.ID,
			DocKey:    "net:" + pubPaper.ID,
			DedupeKey: "op-dup-retry",
		}, nil)
		if err != nil {
			return err
		}
		idActive = r2.Job.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Invoke(ctx, owner, "job.retry", mustMarshal(t, ops.JobRetryIn{ID: fmt.Sprintf("river:%d", idCanceled)})); !errors.Is(err, errs.New(errs.CodeConflict, "")) {
		t.Fatalf("expected CodeConflict retrying job with active duplicate, got %v", err)
	}
	_ = idActive
}
