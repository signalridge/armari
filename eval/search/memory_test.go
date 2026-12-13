package main

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/eval/searcheval"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

var readResident func(testing.TB) (current, peak uint64)

func snapshot(b *testing.B, phase string) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	const mib = 1 << 20
	b.ReportMetric(float64(m.HeapAlloc)/mib, phase+"-heapMiB")
	b.ReportMetric(float64(runtime.NumGoroutine()), phase+"-goroutines")
	if readResident != nil {
		current, peak := readResident(b)
		b.ReportMetric(float64(current)/mib, phase+"-rssMiB")
		b.ReportMetric(float64(peak)/mib, phase+"-peakMiB")
	}
}

// Run each lifecycle in a fresh test process with -benchtime=1x for peak RSS.
func BenchmarkVectorMemory(b *testing.B) {
	db := perfStore(b)
	src := vindex.NewSQLSource(db.Reader())
	for b.Loop() {
		idx := vindex.NewFlat(0)
		debug.FreeOSMemory()
		snapshot(b, "before")
		start := time.Now()
		check(b, idx.Load(b.Context(), src, searcheval.NewSynthEmbedder(256).ModelID()))
		b.ReportMetric(float64(time.Since(start).Microseconds())/1000, "load-ms")
		snapshot(b, "loaded")
		debug.FreeOSMemory()
		snapshot(b, "retained")
		runtime.KeepAlive(idx)
	}
}

func BenchmarkPDFMemory(b *testing.B) {
	path := filepath.Join("..", "..", "testdata", "pdf", "sample_paper.pdf")
	for b.Loop() {
		debug.FreeOSMemory()
		snapshot(b, "before")
		start := time.Now()
		ex, err := pdftext.NewPDFiumExtractor(b.Context())
		check(b, err)
		b.ReportMetric(float64(time.Since(start).Microseconds())/1000, "init-ms")
		snapshot(b, "opened")
		errs := make(chan error, 2)
		start = time.Now()
		for range 2 {
			go func() {
				pages, err := ex.ExtractPages(b.Context(), path, 1)
				if err == nil && (len(pages) != 1 || pages[0].Text == "") {
					err = fmt.Errorf("first page has no text")
				}
				errs <- err
			}()
		}
		first, second := <-errs, <-errs
		b.ReportMetric(float64(time.Since(start).Microseconds())/1000, "pair-ms")
		time.Sleep(2 * time.Second)
		snapshot(b, "idle")
		check(b, ex.Close())
		snapshot(b, "closed")
		time.Sleep(2 * time.Second)
		snapshot(b, "closedIdle")
		debug.FreeOSMemory()
		snapshot(b, "released")
		check(b, first)
		check(b, second)
	}
}

type benchIdleArgs struct{}

func (benchIdleArgs) Kind() string { return "idle-test" }

type benchIdleWorker struct {
	river.WorkerDefaults[benchIdleArgs]
}

func (*benchIdleWorker) Work(context.Context, *river.Job[benchIdleArgs]) error {
	return fmt.Errorf("unexpected job in empty queue")
}

func BenchmarkRunnerMemory(b *testing.B) {
	db, err := store.Open(b.Context(), b.TempDir(), store.Options{})
	check(b, err)
	defer db.Close()
	for b.Loop() {
		debug.FreeOSMemory()
		snapshot(b, "before")
		s, err := sched.Open(b.Context(), sched.Config{
			Writer: db.Writer(),
			Reader: db.Reader(),
			WithTx: db.WithTx,
		})
		check(b, err)
		check(b, sched.Register(s, &benchIdleWorker{}))
		check(b, s.Start(b.Context()))
		time.Sleep(2 * time.Second)
		snapshot(b, "idle")
		check(b, s.Stop(b.Context()))
	}
}
