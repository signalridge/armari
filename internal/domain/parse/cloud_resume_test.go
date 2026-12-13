package parse

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
)

type memResume struct {
	mu sync.Mutex
	m  map[string]string
}

func newMemResume() *memResume { return &memResume{m: map[string]string{}} }

func (s *memResume) LoadRemoteJob(_ context.Context, engine, sha string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.m[engine+"|"+sha]
	return id, ok, nil
}

func (s *memResume) SaveRemoteJob(_ context.Context, engine, sha, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[engine+"|"+sha] = id
	return nil
}

func (s *memResume) ClearRemoteJob(_ context.Context, engine, sha string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, engine+"|"+sha)
	return nil
}

func (s *memResume) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

func (s *memResume) only() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.m {
		return v
	}
	return ""
}

// denyPolls refuses GET requests like the privacy layer does after a switch to offline.
type denyPolls struct {
	inner HTTPDoer
	deny  func() bool
}

func (d denyPolls) Do(r *http.Request) (*http.Response, error) {
	poll := strings.HasSuffix(r.URL.Path, "/b-1") || strings.HasSuffix(r.URL.Path, "/job-1")
	if r.Method == http.MethodGet && poll && d.deny() {
		return nil, fmt.Errorf("get: %w", privacy.ErrDenied)
	}
	return d.inner.Do(r)
}

func canceledAfterUpload(t *testing.T, uploaded func() bool) (context.Context, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && !uploaded() {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond) // let a few polls run
		cancel()
	}()
	return ctx, func() { <-done }
}

func TestMinerUCloudCancelAfterUploadResumesSameBatch(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.runningPolls = 1 << 30
	store := newMemResume()
	p := f.parser(cloudTestToken, nil)
	p.cloud.cfg.Resume = store
	ctx, wait := canceledAfterUpload(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.storagePuts > 0 })
	if _, err := p.ParseDetailed(ctx, cloudSamplePDF); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	wait()
	if store.only() != "b-1" {
		t.Fatalf("stored id = %q, want b-1", store.only())
	}
	f.mu.Lock()
	f.runningPolls = 0
	f.mu.Unlock()
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	if f.creates != 1 || f.storagePuts != 1 {
		t.Fatalf("creates=%d puts=%d, want 1 and 1 (no second upload)", f.creates, f.storagePuts)
	}
	if store.size() != 0 {
		t.Fatal("the id must be forgotten after the result was used")
	}
}

func TestMinerUCloudPrivacyDeniedPollDefersAndResumes(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.runningPolls = 1
	store := newMemResume()
	p := f.parser(cloudTestToken, nil)
	p.cloud.cfg.Resume = store
	var denied bool
	var mu sync.Mutex
	p.cloud.client = denyPolls{inner: p.cloud.client, deny: func() bool { mu.Lock(); defer mu.Unlock(); return denied }}
	mu.Lock()
	denied = true
	mu.Unlock()
	start := time.Now()
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, ErrCloudResumePending) || !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("err = %v, want a resumable denial", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("a denied poll must stop at once, not run to the deadline")
	}
	if store.only() != "b-1" {
		t.Fatalf("stored id = %q", store.only())
	}
	mu.Lock()
	denied = false
	mu.Unlock()
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	if f.creates != 1 || f.storagePuts != 1 {
		t.Fatalf("creates=%d puts=%d, want 1 and 1", f.creates, f.storagePuts)
	}
}

func TestMinerUCloudExpiredStoredBatchUploadsAnew(t *testing.T) {
	f := newFakeMinerUCloud(t)
	store := newMemResume()
	p := f.parser(cloudTestToken, nil)
	p.cloud.cfg.Resume = store
	slot, err := newResumeSlot(store, "mineru-cloud:"+p.cloud.cfg.ModelVersion, cloudTestToken, cloudSamplePDF)
	if err != nil {
		t.Fatal(err)
	}
	slot.save(context.Background(), "stale-batch") // the fake answers 404 for it
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	if f.creates != 1 || f.storagePuts != 1 {
		t.Fatalf("creates=%d puts=%d, want a fresh upload once", f.creates, f.storagePuts)
	}
}

func TestPaddleOCRCloudCancelAfterUploadResumesSameJob(t *testing.T) {
	f := newFakePaddleCloud(t)
	f.running = 1 << 30
	store := newMemResume()
	p := f.parser("t", nil, nil)
	p.cloud.client = tlsBoth{f}
	p.cloud.cfg.Resume = store
	ctx, wait := canceledAfterUpload(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.submits > 0 })
	if _, err := p.ParseDetailed(ctx, cloudSamplePDF); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	wait()
	if store.only() != "job-1" {
		t.Fatalf("stored id = %q, want job-1", store.only())
	}
	f.mu.Lock()
	f.running = 0
	f.mu.Unlock()
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	if f.submits != 1 {
		t.Fatalf("submits = %d, want exactly one upload", f.submits)
	}
	if store.size() != 0 {
		t.Fatal("the id must be forgotten after the result was used")
	}
}

func TestPaddleOCRCloudPrivacyDeniedPollDefersAndResumes(t *testing.T) {
	f := newFakePaddleCloud(t)
	store := newMemResume()
	p := f.parser("t", nil, nil)
	var mu sync.Mutex
	denied := true
	p.cloud.client = denyPolls{inner: tlsBoth{f}, deny: func() bool { mu.Lock(); defer mu.Unlock(); return denied }}
	p.cloud.cfg.Resume = store
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, ErrCloudResumePending) {
		t.Fatalf("err = %v, want a resumable denial", err)
	}
	if store.only() != "job-1" {
		t.Fatalf("stored id = %q", store.only())
	}
	mu.Lock()
	denied = false
	mu.Unlock()
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	if f.submits != 1 {
		t.Fatalf("submits = %d, want one", f.submits)
	}
}

func TestPaddleOCRCloudExpiredStoredJobUploadsAnew(t *testing.T) {
	f := newFakePaddleCloud(t)
	store := newMemResume()
	p := f.parser("t", nil, nil)
	p.cloud.client = tlsBoth{f}
	p.cloud.cfg.Resume = store
	slot, err := newResumeSlot(store, "paddleocr-cloud:"+paddleConfigHash("cloud", p.cloud.cfg.Model, p.cloud.opts), "t", cloudSamplePDF)
	if err != nil {
		t.Fatal(err)
	}
	slot.save(context.Background(), "stale-job")
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	if f.submits != 1 {
		t.Fatalf("submits = %d, want one fresh upload", f.submits)
	}
}

// A 404 right after the create (eventual consistency) is not a lost batch: a
// fresh id keeps polling instead of ending the job and uploading again.
func TestMinerUCloudFreshBatch404KeepsPolling(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.pollFail = 0
	store := newMemResume()
	p := f.parser(cloudTestToken, nil)
	p.cloud.cfg.Resume = store
	var n int
	p.cloud.client = clientFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/b-1") {
			n++
			if n <= 2 {
				return &http.Response{StatusCode: 404, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
			}
		}
		return f.api.Client().Do(r)
	})
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	if f.creates != 1 || f.storagePuts != 1 {
		t.Fatalf("creates=%d puts=%d, want 1 and 1", f.creates, f.storagePuts)
	}
}

type clientFunc func(*http.Request) (*http.Response, error)

func (c clientFunc) Do(r *http.Request) (*http.Response, error) { return c(r) }

// A changed token must not poll the old account's batch.
func TestMinerUCloudResumeKeyIncludesTheToken(t *testing.T) {
	store := newMemResume()
	a, _ := newResumeSlot(store, "e", "tok-a", cloudSamplePDF)
	b, _ := newResumeSlot(store, "e", "tok-b", cloudSamplePDF)
	a.save(context.Background(), "x")
	if b.load(context.Background()) != "" || a.load(context.Background()) != "x" {
		t.Fatal("the resume key must depend on the token")
	}
}

// The privacy client also fails closed once the job context is done; that is
// the job deadline, not a pause.
func TestResumeSettleTreatsDeniedAfterDeadlineAsFinal(t *testing.T) {
	store := newMemResume()
	s, _ := newResumeSlot(store, "e", "t", cloudSamplePDF)
	s.save(context.Background(), "x")
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	err := s.settle(ctx, fmt.Errorf("poll: %w", privacy.ErrDenied))
	if !errors.Is(err, ErrParseRejected) || errors.Is(err, ErrCloudResumePending) || store.size() != 0 {
		t.Fatalf("err = %v, stored = %d", err, store.size())
	}
}

func TestMinerUCloudDownloadCancelAndPrivacyDeniedKeepResumeSlot(t *testing.T) {
	t.Run("privacy_denied", func(t *testing.T) {
		f := newFakeMinerUCloud(t)
		store := newMemResume()
		p := f.parser(cloudTestToken, nil)
		p.cloud.cfg.Resume = store
		p.cloud.client = clientFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/result.zip") {
				return nil, fmt.Errorf("get: %w", privacy.ErrDenied)
			}
			return f.api.Client().Do(r)
		})
		_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
		if !errors.Is(err, ErrCloudResumePending) || !errors.Is(err, privacy.ErrDenied) {
			t.Fatalf("err = %v, want ErrCloudResumePending wrapping privacy.ErrDenied", err)
		}
		if store.only() != "b-1" {
			t.Fatalf("stored id = %q, want b-1 kept across privacy denial at download", store.only())
		}
	})

	t.Run("canceled", func(t *testing.T) {
		f := newFakeMinerUCloud(t)
		store := newMemResume()
		p := f.parser(cloudTestToken, nil)
		p.cloud.cfg.Resume = store
		ctx, cancel := context.WithCancel(context.Background())
		p.cloud.client = clientFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/result.zip") {
				cancel()
				return nil, context.Canceled
			}
			return f.api.Client().Do(r)
		})
		_, err := p.ParseDetailed(ctx, cloudSamplePDF)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if store.only() != "b-1" {
			t.Fatalf("stored id = %q, want b-1 kept across cancel at download", store.only())
		}
	})
}

func TestPaddleOCRCloudDownloadCancelAndPrivacyDeniedKeepResumeSlot(t *testing.T) {
	t.Run("privacy_denied", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		store := newMemResume()
		p := f.parser("t", nil, nil)
		p.cloud.cfg.Resume = store
		p.cloud.cfg.DownloadRetryDelay = 10 * time.Millisecond
		var dlCalls int
		inner := tlsBoth{f}
		p.cloud.client = clientFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/result.jsonl") {
				dlCalls++
				return nil, fmt.Errorf("get: %w", privacy.ErrDenied)
			}
			return inner.Do(r)
		})
		_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
		if !errors.Is(err, ErrCloudResumePending) || !errors.Is(err, privacy.ErrDenied) {
			t.Fatalf("err = %v, want ErrCloudResumePending wrapping privacy.ErrDenied", err)
		}
		if dlCalls != 1 {
			t.Fatalf("download attempts on privacy denial = %d, want 1", dlCalls)
		}
		if store.only() != "job-1" {
			t.Fatalf("stored id = %q, want job-1 kept across privacy denial at download", store.only())
		}
	})

	t.Run("canceled", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		store := newMemResume()
		p := f.parser("t", nil, nil)
		p.cloud.cfg.Resume = store
		ctx, cancel := context.WithCancel(context.Background())
		inner := tlsBoth{f}
		p.cloud.client = clientFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/result.jsonl") {
				cancel()
				return nil, context.Canceled
			}
			return inner.Do(r)
		})
		_, err := p.ParseDetailed(ctx, cloudSamplePDF)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if store.only() != "job-1" {
			t.Fatalf("stored id = %q, want job-1 kept across cancel at download", store.only())
		}
	})
}
