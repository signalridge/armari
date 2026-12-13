package desktop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

// envPerfTrace names the JSON-lines file that the performance probe appends to.
// The probe is a development and test aid: when the variable is unset the
// PerfProbe service is not bound and the page loads no probe code at all.
const envPerfTrace = "ARMARI_PERF_TRACE"

// perfProcessStart is the process start time for the cold-start metric: the
// kernel's start time where available, otherwise the time Go initialised.
var perfProcessStart = func() time.Time {
	if t := osProcessStart(); !t.IsZero() {
		return t
	}
	return time.Now()
}()

// PerfProbe receives milestones and measurements from src/app/perfProbe.ts
// and appends them to the file named by ARMARI_PERF_TRACE.
type PerfProbe struct {
	mu sync.Mutex
}

// PerfReport is one measurement sent by the in-page probe.
type PerfReport struct {
	Step   string  `json:"step"`
	Value  float64 `json:"value"`
	Detail string  `json:"detail,omitempty"`
}

type perfTraceEntry struct {
	UnixMS       int64   `json:"unix_ms"`
	SinceStartMS float64 `json:"since_process_start_ms"`
	Step         string  `json:"step"`
	Value        float64 `json:"value"`
	Detail       string  `json:"detail,omitempty"`
	GoHeapAlloc  uint64  `json:"go_heap_alloc"`
	GoHeapInuse  uint64  `json:"go_heap_inuse"`
	GoSys        uint64  `json:"go_sys"`
	GoGCs        uint32  `json:"go_num_gc"`
	GoHeapSys    uint64  `json:"go_heap_sys"`
	GoHeapIdle   uint64  `json:"go_heap_idle"`
	GoHeapRel    uint64  `json:"go_heap_released"`
	GoStackSys   uint64  `json:"go_stack_sys"`
	GoOtherSys   uint64  `json:"go_other_sys"`
}

func bindPerfProbe() {
	if os.Getenv(envPerfTrace) == "" {
		return
	}
	p := &PerfProbe{}
	mygo.Bind(p)
	_ = p.append(PerfReport{Step: "go_bind"})
}

// Report appends one measurement to the trace file.
func (p *PerfProbe) Report(_ context.Context, rep PerfReport) error {
	return p.append(rep)
}

func (p *PerfProbe) append(rep PerfReport) error {
	path := os.Getenv(envPerfTrace)
	if path == "" {
		return nil
	}
	now := time.Now()
	if rep.Step == "heap_profile" {
		// Record the runtime breakdown before the forced GC in writeHeapProfile.
		if err := p.appendEntry(path, rep, now); err != nil {
			return err
		}
		return writeHeapProfile(path + ".heap.pprof")
	}
	return p.appendEntry(path, rep, now)
}

func (p *PerfProbe) appendEntry(path string, rep PerfReport, now time.Time) error {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	line, err := json.Marshal(perfTraceEntry{
		UnixMS:       now.UnixMilli(),
		SinceStartMS: float64(now.Sub(perfProcessStart).Microseconds()) / 1000,
		Step:         rep.Step,
		Value:        rep.Value,
		Detail:       rep.Detail,
		GoHeapAlloc:  mem.HeapAlloc,
		GoHeapInuse:  mem.HeapInuse,
		GoSys:        mem.Sys,
		GoGCs:        mem.NumGC,
		GoHeapSys:    mem.HeapSys,
		GoHeapIdle:   mem.HeapIdle,
		GoHeapRel:    mem.HeapReleased,
		GoStackSys:   mem.StackSys,
		GoOtherSys:   mem.OtherSys + mem.GCSys + mem.MSpanSys + mem.MCacheSys + mem.BuckHashSys,
	})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(line)
	return err
}

// writeHeapProfile writes a heap profile (after a forced GC) to path.
func writeHeapProfile(path string) error {
	runtime.GC()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return pprof.Lookup("heap").WriteTo(f, 0)
}
