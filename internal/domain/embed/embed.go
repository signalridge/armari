package embed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/aihttp"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/retryafter"
)

const (
	// DefaultBatchSize is the default maximum number of texts per embedding HTTP request.
	DefaultBatchSize = 32
	// defaultHTTPTimeout applies when creating the provider HTTP client.
	defaultHTTPTimeout = 60 * time.Second
	// maxErrorBodyBytes caps error response bodies read from embedding servers.
	maxErrorBodyBytes = 4096
)

var (
	// ErrNonLoopbackEndpoint is returned when a non-loopback URL is used without AllowNonLoopback.
	ErrNonLoopbackEndpoint = errors.New("embed: non-loopback endpoint requires explicit permission")
	// ErrInvalidEndpoint is returned when the configured endpoint URL is malformed.
	ErrInvalidEndpoint = errors.New("embed: invalid endpoint URL")
	// ErrMissingAPIKey is returned when a cloud embedding provider lacks credentials.
	ErrMissingAPIKey = errors.New("embed: missing API key")
)

// Error is a classified embedding provider error (spec.md §8.2, §9.4).
type Error struct {
	Class      string // model.ErrTransient | model.ErrNeedsUser | model.ErrPermanent
	Provider   string
	StatusCode int
	RetryAfter time.Duration
	Err        error
	Message    string
}

// ParseRetryAfter parses an HTTP Retry-After header value (seconds or HTTP-date).
func ParseRetryAfter(raw string) time.Duration {
	return retryafter.Parse(raw, time.Now())
}

// Error implements error.
func (e *Error) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("embed/%s (%s, HTTP %d): %s", e.Provider, e.Class, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("embed/%s (%s): %s", e.Provider, e.Class, e.Message)
}

// Unwrap returns the underlying error, if any.
func (e *Error) Unwrap() error {
	return e.Err
}

// ClassifyError maps an embedding error to model.ErrTransient, model.ErrNeedsUser,
// or model.ErrPermanent (spec.md §8.2).
func ClassifyError(err error) string {
	if err == nil {
		return ""
	}
	var embedErr *Error
	if errors.As(err, &embedErr) && embedErr.Class != "" {
		return embedErr.Class
	}
	if errors.Is(err, privacy.ErrDenied) ||
		errors.Is(err, ErrNonLoopbackEndpoint) ||
		errors.Is(err, ErrInvalidEndpoint) ||
		errors.Is(err, ErrMissingAPIKey) ||
		errors.Is(err, ErrInvalidModelConfig) ||
		errors.Is(err, modelstore.ErrDownloadUnavailable) ||
		errors.Is(err, modelstore.ErrNotInstalled) ||
		errors.Is(err, modelstore.ErrVerification) ||
		errors.Is(err, modelstore.ErrUnsupportedModel) {
		return model.ErrNeedsUser
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, modelstore.ErrInterrupted) {
		return model.ErrPermanent
	}
	if errors.Is(err, ErrEmbedderClosed) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, modelstore.ErrProviderUnavailable) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return model.ErrTransient
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return model.ErrTransient
	}
	return model.ErrPermanent
}

func classifyHTTPStatus(provider string, statusCode int, message string) *Error {
	class := model.ErrPermanent
	switch {
	case statusCode == http.StatusUnauthorized ||
		statusCode == http.StatusPaymentRequired ||
		statusCode == http.StatusForbidden ||
		statusCode == http.StatusNotFound:
		class = model.ErrNeedsUser
	case statusCode == http.StatusRequestTimeout ||
		statusCode == http.StatusTooEarly ||
		statusCode == http.StatusTooManyRequests ||
		(statusCode >= 500 && statusCode <= 599):
		class = model.ErrTransient
	}
	return &Error{
		Class:      class,
		Provider:   provider,
		StatusCode: statusCode,
		Message:    strings.TrimSpace(message),
	}
}

// Embedder computes vector embeddings for document chunks and search queries (spec.md §9.4).
// Returned vectors are already truncated to Dim() and L2-normalized.
type Embedder interface {
	ModelID() string
	Dim() int
	EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error)
	EmbedQuery(ctx context.Context, text string) ([]float32, error)
}

// ValidateEndpoint parses rawURL, checks that its scheme is http or https, and
// enforces the loopback restriction and HTTPS requirement on non-loopback hosts.
func ValidateEndpoint(rawURL string, allowNonLoopback bool) (*url.URL, error) {
	return aihttp.ValidateEndpointWithErrors(rawURL, allowNonLoopback, ErrInvalidEndpoint, ErrNonLoopbackEndpoint)
}

// RateLimiter enforces per-provider concurrency limits and 429 cooldown pauses.
type RateLimiter = aihttp.RateLimiter

// FormatChunkInput builds the contextualized document text sent to an embedding
// model from a paper title, section path, and chunk text (spec.md §8.6).
func FormatChunkInput(paperTitle, sectionPath, chunkText string) string {
	paperTitle = strings.TrimSpace(paperTitle)
	sectionPath = strings.TrimSpace(sectionPath)

	switch {
	case paperTitle != "" && sectionPath != "":
		return paperTitle + " > " + sectionPath + "\n" + chunkText
	case paperTitle != "":
		return paperTitle + "\n" + chunkText
	case sectionPath != "":
		return sectionPath + "\n" + chunkText
	default:
		return chunkText
	}
}

// ComputeInputHash returns a hex-encoded SHA-256 digest covering modelID, dim,
// prefix, and text so embeddings are only reused when all inputs match (spec.md §8.6).
func ComputeInputHash(modelID string, dim int, prefix, text string) string {
	h := sha256.New()
	writeLenPrefixed(h, modelID)
	writeLenPrefixed(h, strconv.Itoa(dim))
	writeLenPrefixed(h, prefix)
	writeLenPrefixed(h, text)
	return hex.EncodeToString(h.Sum(nil))
}

func writeLenPrefixed(h interface{ Write([]byte) (int, error) }, s string) {
	_, _ = h.Write([]byte(strconv.Itoa(len(s))))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(s))
}
