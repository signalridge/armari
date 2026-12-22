package scrape

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

const (
	// DefaultArXivPDFBaseURL is the base HTTPS endpoint for arXiv PDF downloads.
	DefaultArXivPDFBaseURL = "https://arxiv.org/pdf"
	// MaxPDFRedirects is the maximum number of HTTP redirects followed by fetch_pdf (spec.md §6.2).
	MaxPDFRedirects = 5
	// MaxPDFBytes is the 200 MB maximum PDF download size (spec.md §6.2).
	MaxPDFBytes int64 = 200 * 1024 * 1024

	defaultFetchTimeout = 60 * time.Second
)

// Failure reason codes suitable for UI display ("无附件及原因", spec.md §6.2).
const (
	FetchReasonNoOpenAccess     = "no_open_access"
	FetchReasonPrivacyDenied    = "privacy_denied"
	FetchReasonHTTPSRequired    = "https_required"
	FetchReasonTooManyRedirects = "too_many_redirects"
	FetchReasonTooLarge         = "too_large"
	FetchReasonNotPDF           = "not_pdf"
	FetchReasonTimeout          = "timeout"
	FetchReasonHTTPError        = "http_error"
)

// Sentinel errors returned by PDFFetcher.
var (
	ErrNoOpenAccess     = errors.New("fetch_pdf: no open-access PDF URL available")
	ErrHTTPSRequired    = errors.New("fetch_pdf: only https URLs and redirects are allowed")
	ErrTooManyRedirects = errors.New("fetch_pdf: exceeded maximum of 5 redirects")
	ErrPDFTooLarge      = errors.New("fetch_pdf: PDF exceeds 200 MB limit")
	ErrNotPDF           = errors.New("fetch_pdf: response is not a PDF (%PDF- header missing)")
)

var pdfMagic = []byte("%PDF-")

// FetchError describes why downloading a PDF failed without failing the paper entry.
type FetchError struct {
	Reason  string
	Class   string
	Code    int
	Message string
	Err     error
}

// Error implements error.
func (e *FetchError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("fetch_pdf (%s): %s", e.Reason, e.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("fetch_pdf (%s): %v", e.Reason, e.Err)
	}
	return fmt.Sprintf("fetch_pdf (%s)", e.Reason)
}

// Unwrap returns the underlying sentinel error.
func (e *FetchError) Unwrap() error {
	return e.Err
}

// FetchReason extracts a machine-readable failure reason from err.
func FetchReason(err error) string {
	if err == nil {
		return ""
	}
	var fe *FetchError
	if errors.As(err, &fe) && fe.Reason != "" {
		return fe.Reason
	}
	if errors.Is(err, privacy.ErrDenied) {
		return FetchReasonPrivacyDenied
	}
	return FetchReasonHTTPError
}

// FetcherConfig configures PDFFetcher.
type FetcherConfig struct {
	// Privacy enforces network mode and private-paper rules. Required; defaults
	// to fail-closed ModeOffline if nil.
	Privacy privacy.Checker
	// ArXivPDFBaseURL overrides DefaultArXivPDFBaseURL (for tests). Must be https://.
	ArXivPDFBaseURL string
	// HTTPClient is an optional base client (e.g. with custom TLS Roots in tests).
	// Its Transport is always wrapped with privacy.RoundTripper and its
	// CheckRedirect is replaced with the strict HTTPS + 5-hop policy.
	HTTPClient *http.Client
	// Timeout overrides defaultFetchTimeout (60s).
	Timeout time.Duration
	// MaxBytes overrides MaxPDFBytes when > 0 and <= MaxPDFBytes.
	MaxBytes int64
}

// FetchResult holds metadata about a successfully downloaded PDF file.
type FetchResult struct {
	Path   string `json:"path"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// PDFFetcher downloads open-access PDFs under spec.md §6.2 and §13.3 constraints.
type PDFFetcher struct {
	privacy         privacy.Checker
	arxivPDFBaseURL string
	client          *http.Client
	maxBytes        int64
}

// NewPDFFetcher constructs a PDFFetcher enforcing privacy and security guards.
func NewPDFFetcher(cfg FetcherConfig) *PDFFetcher {
	checker := cfg.Privacy
	if checker == nil {
		checker = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.ArXivPDFBaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultArXivPDFBaseURL
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	maxBytes := MaxPDFBytes
	if cfg.MaxBytes > 0 && cfg.MaxBytes < MaxPDFBytes {
		maxBytes = cfg.MaxBytes
	}

	var baseTransport http.RoundTripper
	if cfg.HTTPClient != nil {
		baseTransport = cfg.HTTPClient.Transport
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: privacy.NewRoundTripper(baseTransport, checker),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > MaxPDFRedirects {
				return ErrTooManyRedirects
			}
			if !strings.EqualFold(req.URL.Scheme, "https") {
				return ErrHTTPSRequired
			}
			// A scraped PDF URL is attacker-influenced: never follow it from a
			// remote origin into loopback or a private network address.
			return privacy.CheckRedirect(req, via, checker, privacy.KindFetchPDF, "fetch_pdf")
		},
	}

	return &PDFFetcher{
		privacy:         checker,
		arxivPDFBaseURL: baseURL,
		client:          client,
		maxBytes:        maxBytes,
	}
}

// FetchArXivPDF resolves arxivID to its HTTPS arXiv PDF URL and downloads it
// atomically into dstPath (M1 behavior per spec.md §6.2).
func (f *PDFFetcher) FetchArXivPDF(ctx context.Context, paperID string, isPrivate bool, arxivID string, dstPath string) (FetchResult, error) {
	aid, _, ok := ident.NormalizeArXiv(arxivID)
	if !ok {
		return FetchResult{}, &FetchError{
			Reason:  FetchReasonNoOpenAccess,
			Class:   model.ErrPermanent,
			Message: "no valid arXiv ID for M1 PDF download",
			Err:     ErrNoOpenAccess,
		}
	}
	pdfURL := f.arxivPDFBaseURL + "/" + aid
	return f.FetchURL(ctx, paperID, isPrivate, pdfURL, dstPath)
}

// FetchURL downloads a PDF from rawURL into dstPath, enforcing privacy, HTTPS-only,
// max 5 HTTPS redirects, 200 MB cap, and "%PDF-" magic bytes.
func (f *PDFFetcher) FetchURL(ctx context.Context, paperID string, isPrivate bool, rawURL string, dstPath string) (FetchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return FetchResult{}, &FetchError{
			Reason:  FetchReasonNoOpenAccess,
			Class:   model.ErrPermanent,
			Message: "empty PDF URL",
			Err:     ErrNoOpenAccess,
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return FetchResult{}, &FetchError{
			Reason:  FetchReasonHTTPError,
			Class:   model.ErrPermanent,
			Message: "invalid PDF URL",
			Err:     err,
		}
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return FetchResult{}, &FetchError{
			Reason:  FetchReasonHTTPSRequired,
			Class:   model.ErrPermanent,
			Message: fmt.Sprintf("refusing non-https URL scheme %q", u.Scheme),
			Err:     ErrHTTPSRequired,
		}
	}
	if strings.TrimSpace(dstPath) == "" {
		return FetchResult{}, &FetchError{
			Reason:  FetchReasonHTTPError,
			Class:   model.ErrPermanent,
			Message: "empty destination path",
		}
	}

	meta := privacy.RequestMeta{
		Kind:    privacy.KindFetchPDF,
		PaperID: paperID,
		Private: isPrivate,
		Source:  "fetch_pdf",
	}
	if err := f.privacy.Check(meta, u); err != nil {
		return FetchResult{}, &FetchError{
			Reason: FetchReasonPrivacyDenied,
			Class:  model.ErrNeedsUser,
			Err:    err,
		}
	}

	reqCtx := privacy.WithRequestMeta(ctx, meta)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return FetchResult{}, &FetchError{
			Reason: FetchReasonHTTPError,
			Class:  model.ErrPermanent,
			Err:    err,
		}
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Accept", "application/pdf")

	resp, err := f.client.Do(req)
	if err != nil {
		return FetchResult{}, classifyFetchClientError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		class := model.ErrPermanent
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			class = model.ErrTransient
		}
		return FetchResult{}, &FetchError{
			Reason:  FetchReasonHTTPError,
			Class:   class,
			Code:    resp.StatusCode,
			Message: fmt.Sprintf("HTTP %d", resp.StatusCode),
		}
	}

	if resp.ContentLength > f.maxBytes {
		return FetchResult{}, &FetchError{
			Reason:  FetchReasonTooLarge,
			Class:   model.ErrPermanent,
			Message: fmt.Sprintf("content-length %d exceeds %d bytes", resp.ContentLength, f.maxBytes),
			Err:     ErrPDFTooLarge,
		}
	}

	// Read and verify the %PDF- magic header before touching disk.
	var header [5]byte
	n, err := io.ReadFull(resp.Body, header[:])
	if err != nil || n < len(pdfMagic) || !bytes.Equal(header[:], pdfMagic) {
		msg := "response does not start with %PDF-"
		if ct := resp.Header.Get("Content-Type"); strings.Contains(strings.ToLower(ct), "text/html") {
			msg = "server returned HTML webpage instead of PDF"
		}
		return FetchResult{}, &FetchError{
			Reason:  FetchReasonNotPDF,
			Class:   model.ErrPermanent,
			Message: msg,
			Err:     ErrNotPDF,
		}
	}

	dstDir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return FetchResult{}, fmt.Errorf("fetch_pdf mkdir: %w", err)
	}
	tmp, err := os.CreateTemp(dstDir, ".armari-fetch-*.pdf.tmp")
	if err != nil {
		return FetchResult{}, fmt.Errorf("fetch_pdf create temp: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	if _, err := tmp.Write(header[:]); err != nil {
		return FetchResult{}, fmt.Errorf("fetch_pdf write header: %w", err)
	}
	_, _ = hasher.Write(header[:])

	remainingCap := f.maxBytes - int64(len(header))
	lr := io.LimitReader(resp.Body, remainingCap+1)
	mw := io.MultiWriter(tmp, hasher)
	copied, err := io.Copy(mw, lr)
	if err != nil {
		return FetchResult{}, classifyFetchStreamError(err)
	}
	totalSize := int64(len(header)) + copied
	if totalSize > f.maxBytes {
		return FetchResult{}, &FetchError{
			Reason:  FetchReasonTooLarge,
			Class:   model.ErrPermanent,
			Message: fmt.Sprintf("download exceeded %d bytes", f.maxBytes),
			Err:     ErrPDFTooLarge,
		}
	}

	if err := tmp.Close(); err != nil {
		return FetchResult{}, fmt.Errorf("fetch_pdf close temp: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return FetchResult{}, fmt.Errorf("fetch_pdf rename: %w", err)
	}
	cleanupTmp = false

	return FetchResult{
		Path:   dstPath,
		URL:    resp.Request.URL.String(),
		Size:   totalSize,
		SHA256: hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

func classifyFetchClientError(err error) *FetchError {
	if errors.Is(err, privacy.ErrDenied) {
		return &FetchError{Reason: FetchReasonPrivacyDenied, Class: model.ErrNeedsUser, Err: err}
	}
	if errors.Is(err, ErrTooManyRedirects) {
		return &FetchError{Reason: FetchReasonTooManyRedirects, Class: model.ErrPermanent, Err: ErrTooManyRedirects}
	}
	if errors.Is(err, ErrHTTPSRequired) {
		return &FetchError{Reason: FetchReasonHTTPSRequired, Class: model.ErrPermanent, Err: ErrHTTPSRequired}
	}
	if isTimeoutErr(err) {
		return &FetchError{Reason: FetchReasonTimeout, Class: model.ErrTransient, Err: err}
	}
	return &FetchError{Reason: FetchReasonHTTPError, Class: model.ErrTransient, Err: err}
}

func classifyFetchStreamError(err error) *FetchError {
	if isTimeoutErr(err) {
		return &FetchError{Reason: FetchReasonTimeout, Class: model.ErrTransient, Err: err}
	}
	return &FetchError{Reason: FetchReasonHTTPError, Class: model.ErrTransient, Err: err}
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
