package parse

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/platform/retryafter"
)

// HTTPStatusError records a non-2xx HTTP response from an external parser API.
type HTTPStatusError struct {
	Service    string
	Op         string
	StatusCode int
	RetryAfter time.Duration
	Body       string
}

// Error implements error.
func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	if e.Body == "" {
		return fmt.Sprintf("%s: %s HTTP %d", e.Service, e.Op, e.StatusCode)
	}
	return fmt.Sprintf("%s: %s HTTP %d: %s", e.Service, e.Op, e.StatusCode, e.Body)
}

func newHTTPStatusError(service, op string, resp *http.Response, body []byte) error {
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > maxErrorResponseBody {
		snippet = snippet[:maxErrorResponseBody]
	}
	return &HTTPStatusError{
		Service:    service,
		Op:         op,
		StatusCode: resp.StatusCode,
		RetryAfter: parseRetryAfterHeader(resp),
		Body:       snippet,
	}
}

func parseRetryAfterHeader(resp *http.Response) time.Duration {
	if resp == nil {
		return 0
	}
	return retryafter.Parse(resp.Header.Get("Retry-After"), time.Now())
}
