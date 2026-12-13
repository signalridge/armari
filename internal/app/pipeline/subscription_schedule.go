package pipeline

import (
	"context"
	"database/sql"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/sched"
)

func (d Deps) runSubscriptionScheduleSweep(ctx context.Context, job *river.Job[SubscriptionScheduleJobArgs]) error {
	if d.Subscriptions == nil || d.Sched == nil {
		return nil
	}
	if d.Privacy != nil {
		if err := d.Privacy.Check(privacy.RequestMeta{Kind: privacy.KindScrapeTitle}, nil); err != nil {
			return WrapStageWriteErr(CompleteTx(ctx, d.Sched, job, "", nil))
		}
	}
	subs, err := d.Subscriptions.List(ctx)
	if err != nil {
		return sched.TransientError(err)
	}
	nowMs := time.Now().UnixMilli()
	var due []subscription.Subscription
	for _, sub := range subs {
		if subscription.IsDue(sub, nowMs) {
			due = append(due, sub)
		}
	}
	if err := CompleteTx(ctx, d.Sched, job, "", func(tx *sql.Tx) error {
		for _, sub := range due {
			if active, _ := hasActiveSubscriptionRefreshTx(ctx, tx, sub.ID); active {
				continue
			}
			args := SubscriptionRefreshJobArgs{ID: sub.ID}
			if _, err := d.Sched.InsertTx(ctx, tx, args, sched.JobMeta{
				DocKey:   args.GetDocKey(),
				Priority: sched.PriorityBackground,
			}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return WrapStageWriteErr(err)
	}
	return nil
}

func hasActiveSubscriptionRefreshTx(ctx context.Context, tx *sql.Tx, subID string) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx, `
		SELECT count(*)
		FROM river_job
		WHERE kind = ? AND state IN ('available', 'pending', 'running', 'retryable', 'scheduled')
		  AND json_extract(args, '$.id') = ?
	`, KindSubscriptionRefresh, subID).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}
