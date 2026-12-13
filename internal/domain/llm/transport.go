package llm

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/signalridge/armari/internal/domain/aihttp"
	"github.com/signalridge/armari/internal/domain/privacy"
)

// OutboundClientConfig configures the injected *http.Client used by aisdk-go
// providers so every outbound request enforces armari's privacy/outbound gate,
// loopback restriction, per-provider rate limiting, and redacted logging.
type OutboundClientConfig struct {
	Provider         string
	PrivacyKind      privacy.RequestKind
	Privacy          privacy.Checker
	AllowNonLoopback bool
	RateLimiter      RateLimiter
	Logger           *slog.Logger
	BaseTransport    http.RoundTripper
	Timeout          time.Duration
}

// NewOutboundHTTPClient constructs an *http.Client whose RoundTripper and
// CheckRedirect enforce loopback policy, privacy gate, per-provider rate
// limiting, and redacted logging on every hop.
func NewOutboundHTTPClient(cfg OutboundClientConfig) *http.Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	kind := cfg.PrivacyKind
	if kind == "" {
		kind = privacy.KindLLM
	}
	return aihttp.NewClient(aihttp.ClientConfig{
		Provider:               cfg.Provider,
		PrivacyKind:            kind,
		Privacy:                cfg.Privacy,
		AllowNonLoopback:       cfg.AllowNonLoopback,
		RateLimiter:            cfg.RateLimiter,
		Logger:                 cfg.Logger,
		LogPrefix:              "ai",
		BaseTransport:          cfg.BaseTransport,
		Timeout:                timeout,
		InvalidEndpointErr:     ErrInvalidEndpoint,
		NonLoopbackEndpointErr: ErrNonLoopbackEndpoint,
	})
}
