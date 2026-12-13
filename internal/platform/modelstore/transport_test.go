package modelstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDownloadTransportResumeAndChecksums(t *testing.T) {
	origDelay := retryBaseDelay
	retryBaseDelay = 0
	t.Cleanup(func() { retryBaseDelay = origDelay })

	payloadMain := []byte(strings.Repeat("armari-model-weights-0123456789abcdef", 64))
	payloadTok := []byte(`{"model":{"type":"Unigram","vocab":[["[UNK]",0.0]]}}`)
	files := map[string][]byte{
		"model.safetensors": payloadMain,
		"tokenizer.json":    payloadTok,
	}
	spec := syntheticModelSpec(t, "test/download-model", files)
	withTempCatalogSpec(t, spec)

	var rangeRequests atomic.Int32
	var forceCutFirst atomic.Bool
	forceCutFirst.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var content []byte
		switch {
		case strings.HasSuffix(r.URL.Path, "/model.safetensors"):
			content = payloadMain
		case strings.HasSuffix(r.URL.Path, "/tokenizer.json"):
			content = payloadTok
		default:
			http.NotFound(w, r)
			return
		}

		if rangeHdr := r.Header.Get("Range"); rangeHdr != "" {
			rangeRequests.Add(1)
			offsetStr := strings.TrimSuffix(strings.TrimPrefix(rangeHdr, "bytes="), "-")
			offset, err := strconv.ParseInt(offsetStr, 10, 64)
			if err != nil || offset < 0 || offset >= int64(len(content)) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(content)-1, len(content)))
			w.Header().Set("Content-Length", strconv.Itoa(len(content)-int(offset)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(content[offset:])
			return
		}

		// Simulate truncated stream on first attempt for model.safetensors so retry uses HTTP 206 resume.
		if strings.HasSuffix(r.URL.Path, "/model.safetensors") && forceCutFirst.Swap(false) {
			half := len(content) / 2
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(content[:half])
			return
		}

		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
	}))
	defer srv.Close()

	vaultRoot := filepath.Join(t.TempDir(), "models")

	// Offline check (nil client) must fail with ErrNotInstalled without hitting server.
	if _, err := EnsurePrepared(context.Background(), vaultRoot, spec.CanonicalID, EnsureOptions{}); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("expected ErrNotInstalled offline, got %v", err)
	}

	// Disallowed localhost URL when allowLocalhost=false must fail with ErrDownloadUnavailable.
	if _, err := EnsurePrepared(context.Background(), vaultRoot, spec.CanonicalID, EnsureOptions{
		HTTPClient:     srv.Client(),
		BaseURL:        srv.URL,
		AllowLocalhost: false,
	}); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("expected ErrDownloadUnavailable for http localhost without flag, got %v", err)
	}

	var stages []string
	paths, err := EnsurePrepared(context.Background(), vaultRoot, spec.CanonicalID, EnsureOptions{
		HTTPClient:     srv.Client(),
		BaseURL:        srv.URL,
		AllowLocalhost: true,
		Progress: func(p EnsureProgress) {
			stages = append(stages, p.Stage)
		},
	})
	if err != nil {
		t.Fatalf("EnsurePrepared download failed: %v", err)
	}
	if rangeRequests.Load() < 1 {
		t.Fatalf("expected at least 1 resumable Range request, got %d", rangeRequests.Load())
	}
	if paths.TokenizerPath == "" {
		t.Fatalf("expected TokenizerPath populated")
	}
	if rep, err := VerifyInstalled(vaultRoot, spec.CanonicalID, true); err != nil || !rep.Verified {
		t.Fatalf("VerifyInstalled failed after download: rep=%+v err=%v", rep, err)
	}
	if len(stages) == 0 {
		t.Fatalf("expected progress events to be emitted")
	}

	// Corrupt checksum served from mock server must abort install and leave no partial commit.
	vault2 := filepath.Join(t.TempDir(), "models2")
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bad := bytesRepeatByte('x', len(payloadTok))
		if strings.HasSuffix(r.URL.Path, "/model.safetensors") {
			bad = bytesRepeatByte('y', len(payloadMain))
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(bad)))
		_, _ = w.Write(bad)
	}))
	defer badSrv.Close()

	if _, err := EnsurePrepared(context.Background(), vault2, spec.CanonicalID, EnsureOptions{
		HTTPClient:     badSrv.Client(),
		BaseURL:        badSrv.URL,
		AllowLocalhost: true,
	}); !errors.Is(err, ErrVerification) {
		t.Fatalf("expected ErrVerification on bad remote checksum, got %v", err)
	}
	if _, err := os.Stat(OfflineModelCacheDir(vault2, spec.CanonicalID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected failed checksum download to leave no live cache dir")
	}
}

func TestValidateDownloadURLSecurityRules(t *testing.T) {
	if _, err := ValidateDownloadURL("https://huggingface.co/BAAI/bge-m3/resolve/main/config.json", false); err != nil {
		t.Fatalf("expected huggingface.co HTTPS allowed, got %v", err)
	}
	if _, err := ValidateDownloadURL("http://huggingface.co/foo", false); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("expected plain HTTP rejected, got %v", err)
	}
	if _, err := ValidateDownloadURL("https://evil.example.com/model.onnx", false); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("expected arbitrary host rejected, got %v", err)
	}
	if _, err := ValidateDownloadURL("https://127.0.0.1/model.onnx", false); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("expected loopback rejected in production mode, got %v", err)
	}
}

func bytesRepeatByte(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}
