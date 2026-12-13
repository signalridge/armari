package store

import (
	"context"
	"database/sql"
	"time"
)

const defaultWatchInterval = 500 * time.Millisecond

// WatchChanges opens a dedicated SQLite connection and polls PRAGMA data_version
// at the given interval, emitting on the returned channel whenever another
// connection commits a change to the database.
//
// The returned channel is closed when ctx is canceled or db is closed.
func (db *DB) WatchChanges(ctx context.Context, interval time.Duration) <-chan struct{} {
	if interval <= 0 {
		interval = defaultWatchInterval
	}

	db.mu.Lock()
	if db.closed || ctx.Err() != nil {
		db.mu.Unlock()
		ch := make(chan struct{})
		close(ch)
		return ch
	}

	watchDB, err := sql.Open("sqlite", buildDSN(db.dbPath, dsnModeReadOnlyQuery))
	if err != nil {
		db.mu.Unlock()
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	watchDB.SetMaxOpenConns(1)
	watchDB.SetMaxIdleConns(1)

	conn, err := watchDB.Conn(ctx)
	if err != nil {
		_ = watchDB.Close()
		db.mu.Unlock()
		ch := make(chan struct{})
		close(ch)
		return ch
	}

	var lastVersion int64
	if err := conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&lastVersion); err != nil {
		_ = conn.Close()
		_ = watchDB.Close()
		db.mu.Unlock()
		ch := make(chan struct{})
		close(ch)
		return ch
	}

	ch := make(chan struct{}, 1)
	db.watchWg.Add(1)
	db.mu.Unlock()

	go func() {
		defer db.watchWg.Done()
		defer close(ch)
		defer conn.Close()
		defer watchDB.Close()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-db.closeCh:
				return
			case <-ticker.C:
				var ver int64
				if err := conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&ver); err != nil {
					continue
				}
				if ver != lastVersion {
					lastVersion = ver
					select {
					case ch <- struct{}{}:
					default:
					}
				}
			}
		}
	}()

	return ch
}
