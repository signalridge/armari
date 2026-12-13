package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/gofrs/flock"
)

const (
	lockFileName       = "armari.lock"
	backupLockFileName = "backup.lock"
)

// ErrLockBusy is returned when a process lock (shared or exclusive) cannot be
// acquired because another process holds a conflicting lock.
var ErrLockBusy = errors.New("store: lock is held by another process")

type processLock struct {
	fl *flock.Flock
}

func newProcessLock(dataDir string) *processLock {
	return newProcessLockNamed(dataDir, lockFileName)
}

func newProcessLockNamed(dataDir, name string) *processLock {
	return &processLock{
		fl: flock.New(filepath.Join(dataDir, name)),
	}
}

func (l *processLock) tryShared() (bool, error) {
	return l.fl.TryRLock()
}

func (l *processLock) tryExclusive() (bool, error) {
	return l.fl.TryLock()
}

func (l *processLock) unlock() error {
	if l == nil || l.fl == nil {
		return nil
	}
	return l.fl.Unlock()
}

// Close releases the underlying file lock.
func (l *processLock) Close() error {
	return l.unlock()
}

// AcquireSharedLock acquires a non-blocking shared process lock on armari.lock
// in dataDir. Multiple processes may hold shared locks concurrently, but a
// shared lock is mutually exclusive with an exclusive lock.
func AcquireSharedLock(dataDir string) (io.Closer, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	l := newProcessLock(dataDir)
	ok, err := l.tryShared()
	if err != nil {
		return nil, fmt.Errorf("acquire shared lock: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("acquire shared lock on %s: %w", dataDir, ErrLockBusy)
	}
	return l, nil
}

// AcquireExclusiveLock acquires a non-blocking exclusive process lock on
// armari.lock in dataDir. It returns ErrLockBusy if any other process holds a
// shared or exclusive lock.
func AcquireExclusiveLock(dataDir string) (io.Closer, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	l := newProcessLock(dataDir)
	ok, err := l.tryExclusive()
	if err != nil {
		return nil, fmt.Errorf("acquire exclusive lock: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("acquire exclusive lock on %s: %w", dataDir, ErrLockBusy)
	}
	return l, nil
}

type dirBackupState struct {
	mu            sync.Mutex
	sharedCount   int
	sharedFlock   *flock.Flock
	exclusiveHeld bool
	exclFlock     *flock.Flock
	removed       bool
}

var (
	backupStatesMu sync.Mutex
	backupStates   = make(map[string]*dirBackupState)
)

// lockDirBackupState looks up or creates the dirBackupState for absDataDir and
// returns it with st.mu held, retrying if a concurrent idle release removed
// the entry before st.mu was acquired.
func lockDirBackupState(absDataDir string) *dirBackupState {
	key := filepath.Clean(absDataDir)
	for {
		backupStatesMu.Lock()
		st, ok := backupStates[key]
		if !ok {
			st = &dirBackupState{}
			backupStates[key] = st
		}
		backupStatesMu.Unlock()

		st.mu.Lock()
		if !st.removed {
			return st
		}
		st.mu.Unlock()
	}
}

func releaseDirBackupStateIfIdle(absDataDir string, st *dirBackupState) {
	key := filepath.Clean(absDataDir)
	backupStatesMu.Lock()
	defer backupStatesMu.Unlock()
	st.mu.Lock()
	idle := st.sharedCount == 0 && !st.exclusiveHeld
	if idle && backupStates[key] == st {
		st.removed = true
		delete(backupStates, key)
	}
	st.mu.Unlock()
}

type backupLease struct {
	dataDir string
	st      *dirBackupState
	once    sync.Once
}

func (l *backupLease) Close() error {
	var err error
	l.once.Do(func() {
		l.st.mu.Lock()
		if l.st.sharedCount > 0 {
			l.st.sharedCount--
		}
		if l.st.sharedCount == 0 && l.st.sharedFlock != nil {
			err = l.st.sharedFlock.Unlock()
			l.st.sharedFlock = nil
		}
		l.st.mu.Unlock()
		releaseDirBackupStateIfIdle(l.dataDir, l.st)
	})
	return err
}

type trashPurgeLease struct {
	dataDir string
	st      *dirBackupState
	once    sync.Once
}

func (l *trashPurgeLease) Close() error {
	var err error
	l.once.Do(func() {
		l.st.mu.Lock()
		if l.st.exclFlock != nil {
			err = l.st.exclFlock.Unlock()
			l.st.exclFlock = nil
		}
		l.st.exclusiveHeld = false
		l.st.mu.Unlock()
		releaseDirBackupStateIfIdle(l.dataDir, l.st)
	})
	return err
}

// AcquireBackupLock acquires a shared cross-process lock on <dataDir>/backup.lock
// so concurrent backups are allowed while trash purge / physical file deletion
// is excluded.
func (db *DB) AcquireBackupLock() (io.Closer, error) {
	if db == nil || db.dataDir == "" {
		return nil, errors.New("store: database is not open")
	}
	if err := os.MkdirAll(db.dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	st := lockDirBackupState(db.dataDir)
	acquired := false
	defer func() {
		st.mu.Unlock()
		if !acquired {
			releaseDirBackupStateIfIdle(db.dataDir, st)
		}
	}()

	if st.exclusiveHeld {
		return nil, fmt.Errorf("backup blocked by trash purge on %s: %w", db.dataDir, ErrLockBusy)
	}
	if st.sharedCount == 0 {
		fl := flock.New(filepath.Join(db.dataDir, backupLockFileName))
		ok, err := fl.TryRLock()
		if err != nil {
			return nil, fmt.Errorf("acquire shared backup lock: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("acquire shared backup lock on %s: %w", db.dataDir, ErrLockBusy)
		}
		st.sharedFlock = fl
	}
	st.sharedCount++
	acquired = true
	return &backupLease{dataDir: db.dataDir, st: st}, nil
}

// AcquireTrashPurgeLock acquires an exclusive cross-process lock on
// <dataDir>/backup.lock so physical file cleanup never runs concurrently with
// a desktop or CLI backup.
func (db *DB) AcquireTrashPurgeLock() (io.Closer, error) {
	if db == nil || db.dataDir == "" {
		return nil, errors.New("store: database is not open")
	}
	if err := os.MkdirAll(db.dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	st := lockDirBackupState(db.dataDir)
	acquired := false
	defer func() {
		st.mu.Unlock()
		if !acquired {
			releaseDirBackupStateIfIdle(db.dataDir, st)
		}
	}()

	if st.sharedCount > 0 || st.exclusiveHeld {
		return nil, fmt.Errorf("trash purge blocked by active operation on %s: %w", db.dataDir, ErrLockBusy)
	}
	fl := flock.New(filepath.Join(db.dataDir, backupLockFileName))
	ok, err := fl.TryLock()
	if err != nil {
		return nil, fmt.Errorf("acquire exclusive trash purge lock: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("acquire exclusive trash purge lock on %s: %w", db.dataDir, ErrLockBusy)
	}
	st.exclusiveHeld = true
	st.exclFlock = fl
	acquired = true
	return &trashPurgeLease{dataDir: db.dataDir, st: st}, nil
}

// IsBackupActive reports whether at least one in-process backup lock is held
// for this database's data directory.
func (db *DB) IsBackupActive() bool {
	if db == nil || db.dataDir == "" {
		return false
	}
	key := filepath.Clean(db.dataDir)
	backupStatesMu.Lock()
	st, ok := backupStates[key]
	backupStatesMu.Unlock()
	if !ok {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.sharedCount > 0
}

// RLockLibraryRoot marks the start of an operation that publishes managed files
// into the current library root (import). A library-root migration waits for
// every such operation to finish and blocks new ones until it is done, so a
// file can never land in a root that migration has already snapshotted. The
// returned func releases the hold.
func (db *DB) RLockLibraryRoot() func() {
	db.rootMu.RLock()
	return db.rootMu.RUnlock
}

// LockLibraryRoot is the exclusive counterpart of RLockLibraryRoot, held by a
// library-root migration or switch for its whole duration.
func (db *DB) LockLibraryRoot() func() {
	db.rootMu.Lock()
	return db.rootMu.Unlock
}
