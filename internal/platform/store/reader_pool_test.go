package store

import (
	"context"
	"runtime"
	"sync"
	"testing"
)

// TestReaderPoolBoundsMemory pins the idle-memory budget of the read pool:
// readers use a small private page cache and only a few stay parked once a
// burst of concurrent reads is over.
func TestReaderPoolBoundsMemory(t *testing.T) {
	db, err := Open(context.Background(), t.TempDir(), Options{MaxReadConns: 12})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var cacheSize int
	if err := db.Reader().QueryRow("PRAGMA cache_size").Scan(&cacheSize); err != nil {
		t.Fatal(err)
	}
	if want := -readerCacheKiB; cacheSize != want {
		t.Fatalf("reader cache_size = %d, want %d", cacheSize, want)
	}

	// Hold many connections at once, then release them all.
	var wg sync.WaitGroup
	start := make(chan struct{})
	hold := make(chan struct{})
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := db.Reader().Conn(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			<-start
			<-hold
		}()
	}
	close(start)
	for db.Reader().Stats().InUse < 12 {
		runtime.Gosched()
	}
	close(hold)
	wg.Wait()

	if idle := db.Reader().Stats().Idle; idle > readerMaxIdle {
		t.Fatalf("reader pool keeps %d idle connections, want at most %d", idle, readerMaxIdle)
	}
}
