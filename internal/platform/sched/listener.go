package sched

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/riverqueue/river/riverdriver"
)

const eventListenerBatchSize = 256

type queuedNotification struct {
	id      int64
	payload string
	topic   string
}

// eventListener replaces riversqlite's fixed 50 ms river_notification polling loop
// with an event-driven wakeup channel (notified immediately on in-process
// enqueues, retries, cancellations, queue control writes, and DB commits) backed
// by a long fallback timer for hypothetical external writers.
type eventListener struct {
	sched            *Scheduler
	dbPool           *sql.DB
	wakeCh           <-chan struct{}
	fallbackInterval time.Duration
	schema           string

	mu          sync.Mutex
	isConnected bool
	lastID      int64
	pending     []queuedNotification
	topics      map[string]int64
}

func newEventListener(s *Scheduler, schema string) *eventListener {
	fallback := s.cfg.NotificationFallbackInterval
	if fallback <= 0 {
		fallback = DefaultNotificationFallbackInterval
	}
	return &eventListener{
		sched:            s,
		dbPool:           s.writer,
		wakeCh:           s.wakeCh,
		fallbackInterval: fallback,
		schema:           schema,
		topics:           make(map[string]int64),
	}
}

func (l *eventListener) Close(context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.isConnected = false
	l.pending = nil
	l.topics = nil
	return nil
}

func (l *eventListener) Connect(ctx context.Context) error {
	l.mu.Lock()
	if l.isConnected {
		l.mu.Unlock()
		return errors.New("connection already established")
	}
	dbPool := l.dbPool
	l.mu.Unlock()

	if dbPool == nil {
		return errors.New("database pool is nil")
	}

	lastID, err := queryNotificationLastID(ctx, dbPool)
	if err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.isConnected {
		return errors.New("connection already established")
	}
	l.isConnected = true
	l.lastID = lastID
	return nil
}

func (l *eventListener) Listen(ctx context.Context, topic string) error {
	l.mu.Lock()
	if !l.isConnected {
		l.mu.Unlock()
		return errors.New("listener is not connected")
	}
	if _, ok := l.topics[topic]; ok {
		l.mu.Unlock()
		return nil
	}
	dbPool := l.dbPool
	l.mu.Unlock()

	lastID, err := queryNotificationLastID(ctx, dbPool)
	if err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.isConnected {
		return errors.New("listener is not connected")
	}
	if l.topics == nil {
		l.topics = make(map[string]int64)
	}
	l.topics[topic] = max(l.lastID, lastID)
	return nil
}

func (l *eventListener) Ping(ctx context.Context) error {
	l.mu.Lock()
	ok := l.isConnected
	dbPool := l.dbPool
	l.mu.Unlock()
	if !ok {
		return errors.New("listener is not connected")
	}
	if dbPool == nil {
		return errors.New("database pool is nil")
	}
	return dbPool.PingContext(ctx)
}

func (l *eventListener) Schema() string {
	return l.schema
}

func (l *eventListener) SetAfterConnectExec(string) {}

func (l *eventListener) Unlisten(_ context.Context, topic string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.isConnected {
		return errors.New("listener is not connected")
	}
	delete(l.topics, topic)
	return nil
}

func (l *eventListener) WaitForNotification(ctx context.Context) (*riverdriver.Notification, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		n, found, err := l.fetchNext(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			if werr := l.waitForWakeup(ctx); werr != nil {
				return nil, werr
			}
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		if found {
			return n, nil
		}
	}
}

func (l *eventListener) waitForWakeup(ctx context.Context) error {
	timer := time.NewTimer(l.fallbackInterval)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-l.wakeCh:
		return nil
	case <-timer.C:
		return nil
	}
}

func (l *eventListener) fetchNext(ctx context.Context) (*riverdriver.Notification, bool, error) {
	l.mu.Lock()
	if !l.isConnected {
		l.mu.Unlock()
		return nil, false, errors.New("listener is not connected")
	}
	if l.dbPool == nil {
		l.mu.Unlock()
		return nil, false, errors.New("database pool is nil")
	}

	// Deliver in-process post-commit queue wakeups directly so back-to-back
	// inserts within River's insertNotifyLimiter cooldown never wait for
	// FetchPollInterval.
	if _, subscribed := l.topics["river_insert"]; subscribed && l.sched != nil {
		if q, ok := l.sched.popReadyQueue(); ok {
			l.mu.Unlock()
			payload, err := json.Marshal(struct {
				Queue string `json:"queue"`
			}{Queue: q})
			if err == nil {
				return &riverdriver.Notification{
					Topic:   "river_insert",
					Payload: string(payload),
				}, true, nil
			}
			return nil, false, err
		}
	}

	if len(l.pending) == 0 {
		if len(l.topics) == 0 {
			l.mu.Unlock()
			return nil, false, sql.ErrNoRows
		}
		topicNames := make([]string, 0, len(l.topics))
		for t := range l.topics {
			topicNames = append(topicNames, t)
		}
		sort.Strings(topicNames)
		afterID := l.lastID
		dbPool := l.dbPool
		l.mu.Unlock()

		topicsJSON, err := json.Marshal(topicNames)
		if err != nil {
			return nil, false, err
		}
		if l.sched != nil {
			l.sched.listenerPolls.Add(1)
		}
		rows, err := queryNotificationsAfter(ctx, dbPool, afterID, topicsJSON, eventListenerBatchSize)
		if err != nil {
			return nil, false, err
		}
		if len(rows) == 0 {
			return nil, false, sql.ErrNoRows
		}

		l.mu.Lock()
		if !l.isConnected {
			l.mu.Unlock()
			return nil, false, errors.New("listener is not connected")
		}
		l.pending = rows
		if last := rows[len(rows)-1].id; last > l.lastID {
			l.lastID = last
		}
	}

	defer l.mu.Unlock()
	for len(l.pending) > 0 {
		item := l.pending[0]
		l.pending = l.pending[1:]
		if startID, ok := l.topics[item.topic]; ok && item.id > startID {
			return &riverdriver.Notification{
				Payload: item.payload,
				Topic:   item.topic,
			}, true, nil
		}
	}
	return nil, false, nil
}

func queryNotificationLastID(ctx context.Context, db *sql.DB) (int64, error) {
	var lastID int64
	err := db.QueryRowContext(ctx, `SELECT CAST(COALESCE(MAX(id), 0) AS INTEGER) FROM river_notification`).Scan(&lastID)
	return lastID, err
}

func queryNotificationsAfter(ctx context.Context, db *sql.DB, afterID int64, topicsJSON []byte, limit int64) ([]queuedNotification, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, payload, topic
		FROM river_notification
		WHERE id > ?1
		  AND topic IN (SELECT value FROM json_each(CAST(?2 AS BLOB)))
		ORDER BY id ASC
		LIMIT ?3
	`, afterID, topicsJSON, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []queuedNotification
	for rows.Next() {
		var item queuedNotification
		if err := rows.Scan(&item.id, &item.payload, &item.topic); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func notifyQueueInsertTx(ctx context.Context, tx *sql.Tx, queue string) error {
	if queue == "" {
		return nil
	}
	payload, err := json.Marshal(struct {
		Queue string `json:"queue"`
	}{Queue: queue})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO river_notification (topic, payload) VALUES ('river_insert', ?)`,
		string(payload),
	)
	return err
}
