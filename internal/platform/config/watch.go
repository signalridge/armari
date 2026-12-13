package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// StartWatch starts watching config.toml's parent directory via fsnotify so
// hand edits (including atomic save-via-rename) reload automatically.
// It registers the directory watch before reconciling the file so edits between
// Open and StartWatch are not missed. If a prior watcher was canceled, StartWatch
// waits for it to exit before starting the replacement.
func (m *Manager) StartWatch(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		m.watchMu.Lock()
		if m.closed {
			m.watchMu.Unlock()
			return errors.New("config: manager is closed")
		}
		done := m.watchDone
		oldCtx := m.watchCtx
		if done == nil {
			break
		}
		if oldCtx != nil && oldCtx.Err() != nil {
			m.watchMu.Unlock()
			<-done
			continue
		}
		m.watchMu.Unlock()
		return nil
	}

	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		m.watchMu.Unlock()
		return fmt.Errorf("config: create watch directory %q: %w", dir, err)
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		m.watchMu.Unlock()
		return fmt.Errorf("config: create fsnotify watcher: %w", err)
	}
	if err := watcher.Add(dir); err != nil {
		_ = watcher.Close()
		m.watchMu.Unlock()
		return fmt.Errorf("config: watch directory %q: %w", dir, err)
	}

	watchCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	m.watchCtx = watchCtx
	m.watchCancel = cancel
	m.watchDone = done
	m.watchMu.Unlock()

	go m.watchLoop(watchCtx, watcher, done)

	// Reconcile any edit made between Open and StartWatch after the watch is active.
	_, _ = m.Reload(watchCtx)
	return nil
}

// StopWatch stops the active file watcher and waits for its goroutine to exit.
func (m *Manager) StopWatch() {
	m.watchMu.Lock()
	cancel := m.watchCancel
	done := m.watchDone
	m.watchCtx = nil
	m.watchCancel = nil
	m.watchDone = nil
	m.watchMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// Close stops watching config.toml and waits for background goroutines to finish.
func (m *Manager) Close() error {
	m.watchMu.Lock()
	m.closed = true
	m.watchMu.Unlock()
	m.StopWatch()
	return nil
}

func (m *Manager) watchLoop(ctx context.Context, watcher *fsnotify.Watcher, done chan struct{}) {
	defer func() {
		m.watchMu.Lock()
		if m.watchDone == done {
			m.watchCtx = nil
			m.watchDone = nil
			m.watchCancel = nil
		}
		m.watchMu.Unlock()
		close(done)
	}()
	defer func() { _ = watcher.Close() }()

	targetName := filepath.Base(m.path)
	var timer *time.Timer
	var timerC <-chan time.Time

	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timerC = nil
		}
	}
	defer stopTimer()

	scheduleReload := func() {
		if timer == nil {
			timer = time.NewTimer(m.debounce)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(m.debounce)
		}
		timerC = timer.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-watcher.Events:
			if !ok {
				return
			}
			if filepath.Base(ev.Name) != targetName {
				continue
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) != 0 {
				scheduleReload()
			}
		case watchErr, ok := <-watcher.Errors:
			if !ok {
				return
			}
			if watchErr != nil {
				m.mu.Lock()
				m.lastErr = fmt.Errorf("config: watch %q: %w", m.path, watchErr)
				m.gen++
				m.mu.Unlock()
				m.publishConfigEvent()
			}
		case <-timerC:
			timerC = nil
			_, _ = m.Reload(ctx)
		}
	}
}
