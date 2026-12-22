package scrape

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestPDFFetcherSuccessAndRedirects(t *testing.T) {
	pdfBytes := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n")
	wantSum := sha256.Sum256(pdfBytes)
	wantHex := hex.EncodeToString(wantSum[:])

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pdf/2401.12345":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(pdfBytes)
		case "/hop/0":
			http.Redirect(w, r, "/hop/1", http.StatusFound)
		case "/hop/1":
			http.Redirect(w, r, "/hop/2", http.StatusFound)
		case "/hop/2":
			http.Redirect(w, r, "/hop/3", http.StatusFound)
		case "/hop/3":
			http.Redirect(w, r, "/hop/4", http.StatusFound)
		case "/hop/4":
			http.Redirect(w, r, "/pdf/2401.12345", http.StatusFound)
		case "/hop/too-many":
			http.Redirect(w, r, "/hop/0", http.StatusFound)
		case "/hop/downgrade":
			http.Redirect(w, r, "http://example.com/file.pdf", http.StatusFound)
		case "/html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, "<html><body>Please solve captcha</body></html>")
		case "/huge-header":
			w.Header().Set("Content-Length", strconv.FormatInt(MaxPDFBytes+10, 10))
			w.WriteHeader(http.StatusOK)
		case "/huge-stream":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4\n"))
			_, _ = w.Write(make([]byte, 2048))
		case "/slow":
			time.Sleep(150 * time.Millisecond)
			_, _ = w.Write(pdfBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	fetcher := NewPDFFetcher(FetcherConfig{
		Privacy:         mgr,
		ArXivPDFBaseURL: srv.URL + "/pdf",
		HTTPClient:      srv.Client(),
	})

	dir := t.TempDir()

	// 1. Valid arXiv download.
	dst1 := filepath.Join(dir, "ok.pdf")
	res, err := fetcher.FetchArXivPDF(context.Background(), "p1", false, "2401.12345v2", dst1)
	if err != nil {
		t.Fatalf("FetchArXivPDF: %v", err)
	}
	if res.Size != int64(len(pdfBytes)) || res.SHA256 != wantHex {
		t.Errorf("got size=%d sha=%s, want size=%d sha=%s", res.Size, res.SHA256, len(pdfBytes), wantHex)
	}

	// 2. Exactly 5 HTTPS redirects succeeds.
	dst2 := filepath.Join(dir, "hop5.pdf")
	if _, err := fetcher.FetchURL(context.Background(), "p2", false, srv.URL+"/hop/0", dst2); err != nil {
		t.Fatalf("expected 5 redirects to succeed, got %v", err)
	}

	// 3. 6 redirects fails with ErrTooManyRedirects.
	dst3 := filepath.Join(dir, "hop6.pdf")
	if _, err := fetcher.FetchURL(context.Background(), "p3", false, srv.URL+"/hop/too-many", dst3); !errors.Is(err, ErrTooManyRedirects) || FetchReason(err) != FetchReasonTooManyRedirects {
		t.Fatalf("expected ErrTooManyRedirects, got %v (reason=%s)", err, FetchReason(err))
	}

	// 4. Redirect downgrade to http:// is blocked.
	dst4 := filepath.Join(dir, "downgrade.pdf")
	if _, err := fetcher.FetchURL(context.Background(), "p4", false, srv.URL+"/hop/downgrade", dst4); !errors.Is(err, ErrHTTPSRequired) || FetchReason(err) != FetchReasonHTTPSRequired {
		t.Fatalf("expected ErrHTTPSRequired on redirect downgrade, got %v", err)
	}

	// 5. Non-https initial URL is blocked.
	if _, err := fetcher.FetchURL(context.Background(), "p5", false, "http://arxiv.org/pdf/2401.12345", dst4); !errors.Is(err, ErrHTTPSRequired) {
		t.Fatalf("expected ErrHTTPSRequired for http:// URL, got %v", err)
	}

	// 6. HTML response rejected (not %PDF-) and no file left on disk.
	dstHTML := filepath.Join(dir, "html.pdf")
	if _, err := fetcher.FetchURL(context.Background(), "p6", false, srv.URL+"/html", dstHTML); !errors.Is(err, ErrNotPDF) || FetchReason(err) != FetchReasonNotPDF {
		t.Fatalf("expected ErrNotPDF, got %v", err)
	}
	if _, statErr := os.Stat(dstHTML); !os.IsNotExist(statErr) {
		t.Errorf("expected no file on disk for HTML response, statErr=%v", statErr)
	}

	// 7. Content-Length > 200 MB rejected.
	if _, err := fetcher.FetchURL(context.Background(), "p7", false, srv.URL+"/huge-header", filepath.Join(dir, "huge.pdf")); !errors.Is(err, ErrPDFTooLarge) || FetchReason(err) != FetchReasonTooLarge {
		t.Fatalf("expected ErrPDFTooLarge for huge Content-Length, got %v", err)
	}

	// 8. Streaming size cap rejects oversized stream and cleans up temp file.
	smallCapFetcher := NewPDFFetcher(FetcherConfig{
		Privacy:    mgr,
		HTTPClient: srv.Client(),
		MaxBytes:   512,
	})
	dstStream := filepath.Join(dir, "stream.pdf")
	if _, err := smallCapFetcher.FetchURL(context.Background(), "p8", false, srv.URL+"/huge-stream", dstStream); !errors.Is(err, ErrPDFTooLarge) {
		t.Fatalf("expected ErrPDFTooLarge on oversized stream, got %v", err)
	}
	if _, statErr := os.Stat(dstStream); !os.IsNotExist(statErr) {
		t.Errorf("expected no destination file after oversized stream")
	}

	// 9. Timeout classified as transient + timeout reason.
	fastTimeoutFetcher := NewPDFFetcher(FetcherConfig{
		Privacy:    mgr,
		HTTPClient: srv.Client(),
		Timeout:    30 * time.Millisecond,
	})
	if _, err := fastTimeoutFetcher.FetchURL(context.Background(), "p9", false, srv.URL+"/slow", filepath.Join(dir, "slow.pdf")); FetchReason(err) != FetchReasonTimeout || ErrorClass(err) != model.ErrTransient {
		t.Fatalf("expected timeout/transient, got reason=%s class=%s err=%v", FetchReason(err), ErrorClass(err), err)
	}

	// 10. Private paper & offline mode make zero HTTP requests.
	var blockedHits atomic.Int64
	plainSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blockedHits.Add(1)
		_, _ = w.Write(pdfBytes)
	}))
	defer plainSrv.Close()

	blockedFetcher := NewPDFFetcher(FetcherConfig{
		Privacy:         mgr,
		ArXivPDFBaseURL: plainSrv.URL + "/pdf",
		HTTPClient:      plainSrv.Client(),
	})
	if _, err := blockedFetcher.FetchArXivPDF(context.Background(), "p-priv", true, "2401.12345", filepath.Join(dir, "priv.pdf")); !errors.Is(err, privacy.ErrPrivatePaper) || FetchReason(err) != FetchReasonPrivacyDenied {
		t.Fatalf("expected ErrPrivatePaper, got %v", err)
	}
	mgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeOffline))
	if _, err := blockedFetcher.FetchArXivPDF(context.Background(), "p-off", false, "2401.12345", filepath.Join(dir, "off.pdf")); !errors.Is(err, privacy.ErrOffline) {
		t.Fatalf("expected ErrOffline, got %v", err)
	}
	if blockedHits.Load() != 0 {
		t.Fatalf("blocked requests hit server %d times, want 0", blockedHits.Load())
	}

	// 11. Empty arXiv ID returns ErrNoOpenAccess.
	if _, err := fetcher.FetchArXivPDF(context.Background(), "p-nooa", false, "", filepath.Join(dir, "nooa.pdf")); !errors.Is(err, ErrNoOpenAccess) || FetchReason(err) != FetchReasonNoOpenAccess {
		t.Fatalf("expected ErrNoOpenAccess, got %v", err)
	}
}

// A link scraped from a public page must not lead the downloader into this
// machine or the local network.
func TestPDFFetcherBlocksRedirectsIntoLocalNetwork(t *testing.T) {
	for _, target := range []string{"https://192.168.1.1/admin.pdf", "https://127.0.0.1:8443/x.pdf", "https://169.254.169.254/latest"} {
		requests := 0
		fetcher := NewPDFFetcher(FetcherConfig{
			Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				return &http.Response{
					StatusCode: http.StatusFound, Header: http.Header{"Location": {target}}, Body: http.NoBody, Request: r,
				}, nil
			})},
		})
		_, err := fetcher.FetchURL(context.Background(), "p", false, "https://papers.example.org/a.pdf", filepath.Join(t.TempDir(), "a.pdf"))
		if !errors.Is(err, privacy.ErrDenied) || requests != 1 {
			t.Errorf("%s: err=%v after %d requests, want the redirect denied", target, err, requests)
		}
	}
}
