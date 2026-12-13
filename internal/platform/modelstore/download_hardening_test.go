package modelstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type offlineDenyRT struct{}

func (offlineDenyRT) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: offline mode denies network", ErrDownloadUnavailable)
}

type opaqueWrapperRT struct {
	inner http.RoundTripper
}

func (o *opaqueWrapperRT) RoundTrip(req *http.Request) (*http.Response, error) {
	return o.inner.RoundTrip(req)
}

type ssrfRedirectChainRT struct {
	tlsTransport http.RoundTripper
	targetURL    string
}

func (rt *ssrfRedirectChainRT) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Hostname() {
	case "huggingface.co":
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{"https://evil.untrusted.invalid/hop2"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	case "evil.untrusted.invalid":
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{rt.targetURL + "/secret"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	default:
		return rt.tlsTransport.RoundTrip(req)
	}
}

func TestSSRFRedirectAndDialBypassWithWrappedClient(t *testing.T) {
	var loopbackHits atomic.Int32
	tlsLoopback := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopbackHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("loopback-secret"))
	}))
	defer tlsLoopback.Close()

	chainRT := &ssrfRedirectChainRT{
		tlsTransport: tlsLoopback.Client().Transport,
		targetURL:    tlsLoopback.URL,
	}
	wrappedClient := &http.Client{Transport: &opaqueWrapperRT{inner: chainRT}}

	dlClient := NewDownloadHTTPClient(wrappedClient, false)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://huggingface.co/minishlab/potion-multilingual-128M/resolve/73908c3438cf03b6a01bcb9611d62b23d0726f08/config.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := dlClient.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || loopbackHits.Load() > 0 {
		t.Fatalf("expected SSRF redirect chain blocked, hits=%d err=%v", loopbackHits.Load(), err)
	}

	// Also reject userinfo, fragments, non-443 ports, and private IPs directly.
	badURLs := []string{
		"https://user:pass@huggingface.co/foo",
		"https://huggingface.co/foo#frag",
		"https://huggingface.co:8443/foo",
		"https://100.64.1.2/foo",
	}
	for _, raw := range badURLs {
		if _, err := ValidateDownloadURL(raw, false); !errors.Is(err, ErrDownloadUnavailable) {
			t.Fatalf("expected ErrDownloadUnavailable for %q, got %v", raw, err)
		}
	}
}

func TestCorruptInstalledFilesRejectedAsErrVerification(t *testing.T) {
	vaultRoot := filepath.Join(t.TempDir(), "models")
	srcDir := filepath.Join(t.TempDir(), "src")
	files := map[string][]byte{
		"config.json":     []byte(`{"hidden_size": 256}`),
		"tokenizer.json":  []byte(`{"model":{"type":"Unigram"}}`),
		"onnx/model.onnx": []byte("0123456789abcdef-valid-onnx-bytes"),
	}
	writeSourceDirFiles(t, srcDir, files)
	spec := syntheticModelSpec(t, "test/corrupt-check", files)
	withTempCatalogSpec(t, spec)

	if _, err := ImportLocalModel(vaultRoot, spec.CanonicalID, srcDir); err != nil {
		t.Fatalf("ImportLocalModel: %v", err)
	}

	// 1. Corrupt installed weight file on disk.
	onnxPath := filepath.Join(OfflineModelCacheDir(vaultRoot, spec.CanonicalID), "onnx", "model.onnx")
	corruptBytes := append([]byte(nil), files["onnx/model.onnx"]...)
	corruptBytes[0] ^= 0xff
	if err := os.WriteFile(onnxPath, corruptBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, localErr := CheckPreparedLocal(vaultRoot, spec.CanonicalID, false); !errors.Is(localErr, ErrVerification) {
		t.Fatalf("CheckPreparedLocal on corrupt weight file returned %v, want ErrVerification", localErr)
	}

	offlineClient := &http.Client{Transport: offlineDenyRT{}}
	if _, ensureErr := EnsurePrepared(context.Background(), vaultRoot, spec.CanonicalID, EnsureOptions{
		HTTPClient: offlineClient,
	}); !errors.Is(ensureErr, ErrVerification) {
		t.Fatalf("EnsurePrepared(offline) on corrupt weight file returned %v, want ErrVerification", ensureErr)
	}

	// 2. Restore weight file, corrupt model.toml record.
	if err := os.WriteFile(onnxPath, files["onnx/model.onnx"], 0o644); err != nil {
		t.Fatal(err)
	}
	recPath := PreparedModelRecordPath(vaultRoot, spec.Kind, spec.CanonicalID)
	if err := os.WriteFile(recPath, []byte("corrupt = [[["), 0o644); err != nil {
		t.Fatal(err)
	}
	statuses, stErr := Status(vaultRoot, spec.CanonicalID)
	if stErr != nil {
		t.Fatalf("Status err: %v", stErr)
	}
	st := statuses[0]
	if !st.Installed || st.Verified || st.Verify == nil || st.Verify.Error == "" {
		t.Fatalf("expected Status on corrupt model.toml to report Installed=true Verified=false Verify.Error!='', got %+v", st)
	}

	// 3. Symlinked model.toml returns ErrVerification cleanly (not raw syscall.ELOOP).
	if runtime.GOOS != "windows" {
		_ = os.Remove(recPath)
		target := filepath.Join(t.TempDir(), "other.toml")
		_ = os.WriteFile(target, []byte("version = 1\n"), 0o644)
		if err := os.Symlink(target, recPath); err == nil {
			if _, err := LoadPreparedModelRecord(vaultRoot, spec); !errors.Is(err, ErrVerification) {
				t.Fatalf("expected ErrVerification on symlinked model.toml, got %v", err)
			}
		}
	}
}

func TestCorruptPartialDownloadRetriesFreshFromZero(t *testing.T) {
	origDelay := retryBaseDelay
	retryBaseDelay = 0
	t.Cleanup(func() { retryBaseDelay = origDelay })

	payloadMain := []byte(strings.Repeat("valid-safetensors-data-block-0123", 32))
	payloadTok := []byte(`{"model":{"type":"Unigram","vocab":[["<unk>",0.0]]}}`)
	files := map[string][]byte{
		"model.safetensors": payloadMain,
		"tokenizer.json":    payloadTok,
	}
	spec := syntheticModelSpec(t, "test/corrupt-part", files)
	withTempCatalogSpec(t, spec)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var content []byte
		if strings.HasSuffix(r.URL.Path, "/model.safetensors") {
			content = payloadMain
		} else {
			content = payloadTok
		}
		if rangeHdr := r.Header.Get("Range"); rangeHdr != "" {
			off, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(rangeHdr, "bytes="), "-"), 10, 64)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, len(content)-1, len(content)))
			w.Header().Set("Content-Length", strconv.Itoa(len(content)-int(off)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(content[off:])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
	}))
	defer srv.Close()

	vaultRoot := filepath.Join(t.TempDir(), "models")
	partDir := filepath.Join(vaultRoot, "downloads", SafeModelDir(spec.CanonicalID), spec.ModelRevision)
	if err := os.MkdirAll(partDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partDir, "model.safetensors.part"), []byte("CORRUPT_PARTIAL!"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := EnsurePrepared(context.Background(), vaultRoot, spec.CanonicalID, EnsureOptions{
		HTTPClient:     srv.Client(),
		BaseURL:        srv.URL,
		AllowLocalhost: true,
	}); err != nil {
		t.Fatalf("expected EnsurePrepared to recover from corrupt .part prefix via fresh retry, got %v", err)
	}
}

func TestDownloadDoesNotBlockStatusAndWaiterRespectsContextCancel(t *testing.T) {
	payload := []byte("0123456789abcdef")
	files := map[string][]byte{"config.json": payload}
	spec := syntheticModelSpec(t, "test/lock-block", files)
	withTempCatalogSpec(t, spec)

	inDownload := make(chan struct{})
	unblockDownload := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-inDownload:
		default:
			close(inDownload)
		}
		<-unblockDownload
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	vaultRoot := filepath.Join(t.TempDir(), "models")
	dlDone := make(chan error, 1)
	go func() {
		_, err := EnsurePrepared(context.Background(), vaultRoot, spec.CanonicalID, EnsureOptions{
			HTTPClient:     srv.Client(),
			BaseURL:        srv.URL,
			AllowLocalhost: true,
		})
		dlDone <- err
	}()

	<-inDownload

	statusDone := make(chan struct{})
	go func() {
		_, _ = Status(vaultRoot, spec.CanonicalID)
		close(statusDone)
	}()
	select {
	case <-statusDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Status() blocked behind in-flight network download")
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	waiterDone := make(chan error, 1)
	go func() {
		_, err := EnsurePrepared(shortCtx, vaultRoot, spec.CanonicalID, EnsureOptions{
			HTTPClient:     srv.Client(),
			BaseURL:        srv.URL,
			AllowLocalhost: true,
		})
		waiterDone <- err
	}()

	select {
	case err := <-waiterDone:
		if !errors.Is(err, ErrInterrupted) {
			t.Fatalf("expected ErrInterrupted for canceled waiter, got %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("EnsurePrepared waiter ignored canceled context while blocked behind active download")
	}

	close(unblockDownload)
	if err := <-dlDone; err != nil {
		t.Fatalf("primary download failed: %v", err)
	}
}
