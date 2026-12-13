package desktop

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

// ReaderDev is a development/verification service bound only when ARMARI_V1=1.
// It records reader timing milestones from reader-dev.html into ARMARI_PDF_TRACE.
type ReaderDev struct {
	mu sync.Mutex
}

// ReaderDevReport is a timing and status report sent by reader-dev.html.
type ReaderDevReport struct {
	Step       string  `json:"step"`
	DurationMS float64 `json:"duration_ms"`
	Page       int     `json:"page,omitempty"`
	NumPages   int     `json:"num_pages,omitempty"`
	Requests   int     `json:"requests,omitempty"`
	Bytes      int64   `json:"bytes,omitempty"`
	Detail     string  `json:"detail,omitempty"`
}

type readerDevTraceEntry struct {
	Time        string  `json:"time"`
	Kind        string  `json:"kind"`
	Step        string  `json:"step"`
	DurationMS  float64 `json:"duration_ms"`
	Page        int     `json:"page,omitempty"`
	NumPages    int     `json:"num_pages,omitempty"`
	Requests    int     `json:"requests,omitempty"`
	Bytes       int64   `json:"bytes,omitempty"`
	GoHeapAlloc uint64  `json:"go_heap_alloc"`
	GoSys       uint64  `json:"go_sys"`
	Detail      string  `json:"detail,omitempty"`
}

func bindReaderDev() {
	if os.Getenv("ARMARI_V1") == "1" {
		mygo.Bind(&ReaderDev{})
	}
}

// Report logs a reader-dev.html step milestone and appends it as a JSON line
// to ARMARI_PDF_TRACE when configured.
func (r *ReaderDev) Report(_ context.Context, rep ReaderDevReport) error {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	entry := readerDevTraceEntry{
		Time:        time.Now().UTC().Format(time.RFC3339Nano),
		Kind:        "reader_event",
		Step:        rep.Step,
		DurationMS:  rep.DurationMS,
		Page:        rep.Page,
		NumPages:    rep.NumPages,
		Requests:    rep.Requests,
		Bytes:       rep.Bytes,
		GoHeapAlloc: mem.Alloc,
		GoSys:       mem.Sys,
		Detail:      rep.Detail,
	}
	log.Printf("reader-dev: step=%s duration=%.1fms page=%d/%d reqs=%d bytes=%d detail=%s",
		rep.Step, rep.DurationMS, rep.Page, rep.NumPages, rep.Requests, rep.Bytes, rep.Detail)

	tracePath := os.Getenv("ARMARI_PDF_TRACE")
	if tracePath == "" {
		return nil
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	r.mu.Lock()
	defer r.mu.Unlock()
	if dir := filepath.Dir(tracePath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(tracePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(line)
	return err
}
