package files

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A concurrent DeleteManagedFile prunes empty shard directories; the import's
// MkdirAll+CreateTemp must survive losing that race.
func TestCreateTempInPaperDirSurvivesConcurrentPrune(t *testing.T) {
	dirAbs := filepath.Join(t.TempDir(), "papers", "ab", "paper")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				// One prune per round, as one concurrent delete does; Remove
				// fails harmlessly on non-empty dirs.
				time.Sleep(2 * time.Millisecond)
				for d := dirAbs; d != filepath.Dir(filepath.Dir(dirAbs)); d = filepath.Dir(d) {
					if os.Remove(d) != nil {
						break
					}
				}
			}
		}
	}()
	defer func() { close(stop); wg.Wait() }()
	for i := 0; i < 300; i++ {
		tmp, err := createTempInPaperDir(dirAbs)
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}
}
