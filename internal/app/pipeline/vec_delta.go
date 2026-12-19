package pipeline

import (
	"context"
	"database/sql"

	"github.com/signalridge/armari/internal/domain/vindex"
)

type paperVecUpsert struct {
	modelID  string
	paperSeq int64
	vec      []int8
}

// VecDelta records the exact paper seq IDs removed and paper-level vectors
// upserted inside a single SQLite write transaction so the resident
// Container.vecIndex cache can be updated atomically after commit.
type VecDelta struct {
	removed []int64
	upserts []paperVecUpsert
}

// AddRemoved records paper seq IDs deleted by the transaction.
func (d *VecDelta) AddRemoved(seqs ...int64) {
	if d == nil || len(seqs) == 0 {
		return
	}
	for _, seq := range seqs {
		if seq > 0 {
			d.removed = append(d.removed, seq)
		}
	}
}

// AddUpsert records a paper-level vector written for paperSeq under modelID.
func (d *VecDelta) AddUpsert(modelID string, paperSeq int64, vec []int8) {
	if d == nil || modelID == "" || paperSeq <= 0 || len(vec) == 0 {
		return
	}
	d.upserts = append(d.upserts, paperVecUpsert{
		modelID:  modelID,
		paperSeq: paperSeq,
		vec:      vec,
	})
}

// CollectRemovedTx records every int64 paper seq returned by query (one column) as removed.
func (d *VecDelta) CollectRemovedTx(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	if d == nil {
		return nil
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return err
		}
		if seq > 0 {
			d.removed = append(d.removed, seq)
		}
	}
	return rows.Err()
}

// Apply replays the recorded removals and upserts onto vec after the
// transaction committed. A nil receiver or nil vec is a no-op.
func (d *VecDelta) Apply(vec *vindex.Flat) {
	if d == nil || vec == nil {
		return
	}
	if len(d.removed) > 0 {
		vec.DeleteBatch(d.removed)
	}
	for _, u := range d.upserts {
		_ = vec.UpsertForModel(u.modelID, u.paperSeq, u.vec)
	}
}
