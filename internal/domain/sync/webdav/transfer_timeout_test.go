package webdav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
)

func TestWebDAVObjectTransferNotCappedByControlTimeout(t *testing.T) {
	t.Parallel()

	const (
		controlTimeout = 100 * time.Millisecond
		transferDelay  = 250 * time.Millisecond
	)

	var (
		mu      sync.Mutex
		objects = make(map[string][]byte)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			// Simulate a slow link streaming the request body longer than controlTimeout.
			var buf []byte
			chunk := make([]byte, 1024)
			for {
				n, err := r.Body.Read(chunk)
				if n > 0 {
					buf = append(buf, chunk[:n]...)
				}
				if err == io.EOF {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			}
			select {
			case <-time.After(transferDelay):
			case <-r.Context().Done():
				return
			}
			mu.Lock()
			objects[r.URL.Path] = buf
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			if strings.HasSuffix(r.URL.Path, "/"+ManifestName) {
				// Slow control request must still respect controlTimeout.
				select {
				case <-time.After(transferDelay):
				case <-r.Context().Done():
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
				return
			}
			mu.Lock()
			data, ok := objects[r.URL.Path]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			half := len(data) / 2
			_, _ = w.Write(data[:half])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-time.After(transferDelay):
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write(data[half:])
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	controlClient := &http.Client{
		Timeout:   controlTimeout,
		Transport: srv.Client().Transport,
	}
	client := newWebDAVClient(srv.URL, armsync.Credentials{}, controlClient)

	payload := []byte(strings.Repeat("armari-pdf-stream-payload-", 256))
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "source.pdf")
	if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
		t.Fatalf("write source file: %v", err)
	}

	if err := client.putObjectFile(context.Background(), shaHex, srcPath, true); err != nil {
		t.Fatalf("putObjectFile failed under slow transfer: %v", err)
	}

	dstPath := filepath.Join(tmpDir, "downloaded.pdf")
	if err := client.getObjectToFile(context.Background(), shaHex, dstPath); err != nil {
		t.Fatalf("getObjectToFile failed under slow transfer: %v", err)
	}
	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("downloaded payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}

	// Control requests (manifest GET) must still time out at controlTimeout.
	if _, _, _, err := client.getBytes(context.Background(), ManifestName); err == nil {
		t.Fatalf("expected control getBytes to time out at %v, got nil", controlTimeout)
	}

	// Object transfers must still honor caller ctx cancellation.
	cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := client.getObjectToFile(cancelCtx, shaHex, filepath.Join(tmpDir, "cancelled.pdf")); err == nil {
		t.Fatalf("expected getObjectToFile to abort on cancelled ctx, got nil")
	}
}
