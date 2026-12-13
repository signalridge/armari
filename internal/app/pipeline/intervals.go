package pipeline

import "time"

const (
	// PreprintRecheckInterval is how often the periodic preprint recheck sweep runs
	// and the minimum age before a paper is rechecked.
	PreprintRecheckInterval = 7 * 24 * time.Hour
	// RetractionRecheckInterval is the minimum age before a paper's retraction
	// status is looked up again; spec.md §6.2 ties it to the preprint recheck.
	RetractionRecheckInterval = PreprintRecheckInterval
	// RetractionSweepInterval is how often the retraction due-sweep runs. It is
	// much shorter than the per-paper interval so a large library is covered
	// in batches of retractionSweepBatch papers.
	RetractionSweepInterval = 3 * time.Hour
	// SubscriptionScheduleInterval is the period of the subscription due-sweep job.
	SubscriptionScheduleInterval = 1 * time.Minute

	preprintRecheckInterval = PreprintRecheckInterval
)
