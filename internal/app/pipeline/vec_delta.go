package pipeline

import (
	"context"
	"database/sql"

	"github.com/signalridge/armari/internal/domain/vindex"
)

// VecDelta records the exact chunk IDs removed and vectors upserted inside a
// single SQLite write transaction so the resident Container.vecIndex cache can
// be updated atomically after commit. Stages must only record the exact chunk
// IDs mutated by that transaction (never blanket-evicting an entire paper).
type VecDelta struct {
	removed []int64
	upserts []reusedEmbedding
}

// AddRemoved records chunk IDs deleted by the transaction.
func (d *VecDelta) AddRemoved(ids ...int64) {
	if d == nil || len(ids) == 0 {
		return
	}
	d.removed = append(d.removed, ids...)
}

// AddUpsert records a vector written for chunkID under modelID.
func (d *VecDelta) AddUpsert(modelID string, chunkID int64, vec []int8) {
	if d == nil || modelID == "" || chunkID <= 0 || len(vec) == 0 {
		return
	}
	d.upserts = append(d.upserts, reusedEmbedding{
		modelID: modelID,
		chunkID: chunkID,
		vec:     vec,
	})
}

func (d *VecDelta) addUpserts(embs ...reusedEmbedding) {
	if d == nil || len(embs) == 0 {
		return
	}
	d.upserts = append(d.upserts, embs...)
}

// CollectRemovedTx records every chunk ID returned by query (one ID column) as removed.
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
		var cid int64
		if err := rows.Scan(&cid); err != nil {
			return err
		}
		d.removed = append(d.removed, cid)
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
		_ = vec.UpsertForModel(u.modelID, u.chunkID, u.vec)
	}
}
