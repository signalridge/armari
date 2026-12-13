package pipeline

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/sched"
)

// Remote jobs must really run side by side: the per-provider slot limit (1 by
// default) would otherwise serialise them behind the wide remote lane.
func TestRemoteParseJobsRunConcurrently(t *testing.T) {
	d := laneDeps(t, parse.ServiceConfig{Service: parse.ServicePaddleOCR, Mode: parse.ServiceModeCloud})
	d.ParseRemoteConcurrency = 4
	pool := sched.NewProviderPool(1, time.Minute)

	const jobs = 4
	var running, peak atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	release := make(chan struct{})
	for i := 0; i < jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := acquireParseSlot(context.Background(), pool, "parse:paddleocr", d.parseSlotLimit(parse.ServicePaddleOCR), 0)
			if err != nil {
				t.Errorf("acquire: %v", err)
				return
			}
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			<-start
			<-release
			running.Add(-1)
			rel()
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for running.Load() < jobs && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	got := running.Load()
	close(start)
	close(release)
	wg.Wait()
	if got != jobs || peak.Load() != jobs {
		t.Fatalf("running at once = %d (peak %d), want %d remote jobs in flight", got, peak.Load(), jobs)
	}
}

func TestLocalParseProviderStaysSerial(t *testing.T) {
	d := laneDeps(t, parse.ServiceConfig{Service: parse.ServiceDocling, URL: "http://127.0.0.1:5001"})
	d.ParseRemoteConcurrency = 4
	if got := d.parseSlotLimit(parse.ServiceDocling); got != 1 {
		t.Fatalf("local slot limit = %d, want 1", got)
	}
}

// A job that cannot get its slot gives the lane worker back after a short wait
// instead of running its (35 minute) deadline down in the queue.
func TestParseSlotWaitIsBoundedAndDeferred(t *testing.T) {
	old := parseSlotWait
	parseSlotWait = 30 * time.Millisecond
	t.Cleanup(func() { parseSlotWait = old })
	pool := sched.NewProviderPool(1, time.Minute)
	rel, err := acquireParseSlot(context.Background(), pool, "parse:docling", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	_, err = acquireParseSlot(context.Background(), pool, "parse:docling", 1, 0)
	if !errors.Is(err, errParseSlotBusy) {
		t.Fatalf("err = %v, want errParseSlotBusy", err)
	}
	// A cancelled job context is not "busy".
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = acquireParseSlot(ctx, pool, "parse:docling", 1, 0); errors.Is(err, errParseSlotBusy) {
		t.Fatalf("cancelled context reported as busy: %v", err)
	}
}
