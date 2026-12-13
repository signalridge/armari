// Package sched implements armari's River-backed background task scheduler
// over SQLite (riverdriver/riversqlite + modernc.org/sqlite).
//
// It provides a thin coordination layer on top of River with:
//   - Attempt-number fencing inside business write transactions (M-A-17)
//   - Same-transaction stage chaining and periodic stale-row sweeps
//   - Final per-paper cancellation whose results never land
//   - Per-document execution serialization
//   - Retry, defer (snooze), permanent, needs-user, and skipped failure classes
//   - Provider-level concurrency limiters with interactive priority and 429 pool pausing
//   - Bounded coalescing progress event emission without per-event DB queries (E-09)
package sched
