package discover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/provider"
	"github.com/signalridge/armari/internal/platform/retryafter"
)

const (
	defaultUserAgent     = "armari/0.1 (local-reference-manager)"
	maxResponseBytes     = 8 * 1024 * 1024
	maxErrorSnippetBytes = 512
	defaultBaseCooldown  = 5 * time.Second
	maxRateLimitCooldown = 60 * time.Second
)

type rateLimitSlotKey struct{}

type rateLimitSlot struct {
	mu sync.Mutex
	rl *RateLimit
}

func withRateLimitSlot(ctx context.Context) (context.Context, *rateLimitSlot) {
	slot := &rateLimitSlot{}
	return context.WithValue(ctx, rateLimitSlotKey{}, slot), slot
}

func recordRateLimitInContext(ctx context.Context, rl *RateLimit) {
	if ctx == nil || rl == nil {
		return
	}
	slot, ok := ctx.Value(rateLimitSlotKey{}).(*rateLimitSlot)
	if !ok || slot == nil {
		return
	}
	slot.mu.Lock()
	slot.rl = rl
	slot.mu.Unlock()
}

func (s *rateLimitSlot) get() *RateLimit {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rl
}

// sourceClient manages privacy checks, rate limiting, 429 cooldown backoff,
// and response header inspection for one discover provider.
type sourceClient struct {
	name        string
	enabled     bool
	baseURL     string
	minInterval time.Duration
	client      *http.Client
	privacy     privacy.Checker
	recorder    PrivacyRecorder
	secrets     []string
	bearer      func(ctx context.Context) (string, error)
	// onAuthRejected is SourceConfig.OnAuthRejected.
	onAuthRejected func(ctx context.Context)

	mu             sync.Mutex
	nextAllowed    time.Time
	cooldownUntil  time.Time
	consecutive429 int
}

func newSourceClient(name, defaultBaseURL string, cfg SourceConfig) *sourceClient {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = strings.TrimRight(defaultBaseURL, "/")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultProviderTimeout
	}
	baseClient := cfg.HTTPClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: timeout}
	} else {
		cp := *baseClient
		if cp.Timeout <= 0 {
			cp.Timeout = timeout
		}
		baseClient = &cp
	}
	checker := cfg.Privacy
	if checker == nil {
		checker = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	}
	wrapped := privacy.WrapClient(baseClient, checker)

	minInterval := cfg.MinInterval
	if cfg.DisableRateLimit {
		minInterval = 0
	}

	var secrets []string
	for _, s := range []string{
		cfg.OpenAlexAPIKey,
		cfg.PubMedAPIKey,
		cfg.SemanticScholarAPIKey,
		cfg.CrossrefMailto,
	} {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			secrets = append(secrets, trimmed)
		}
	}

	return &sourceClient{
		name:           name,
		enabled:        cfg.Enabled,
		baseURL:        baseURL,
		minInterval:    minInterval,
		client:         wrapped,
		privacy:        checker,
		recorder:       cfg.Recorder,
		secrets:        secrets,
		bearer:         cfg.MCPBearer,
		onAuthRejected: cfg.OnAuthRejected,
	}
}

func (c *sourceClient) Enabled() bool {
	return c != nil && c.enabled
}

func (c *sourceClient) BaseURL() string {
	return c.baseURL
}

// acquire runs the checks shared by every upstream call of this source before a
// request is sent: enabled, privacy pre-flight (recorded for audit), 429
// cooldown, and the per-source rate-limit wait. It returns the parsed target URL.
func (c *sourceClient) acquire(ctx context.Context, rawURL string, kind privacy.RequestKind, querySummary string) (*url.URL, error) {
	if !c.Enabled() {
		return nil, &ProviderError{
			Source:  c.name,
			Status:  model.ProviderStatusDisabled,
			Class:   model.ErrPermanent,
			Message: "source disabled",
			Err:     ErrSourceDisabled,
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, &ProviderError{
			Source:  c.name,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: "invalid request URL",
			Err:     errors.New("invalid request URL"),
		}
	}

	meta := privacy.RequestMeta{
		Kind:    kind,
		Source:  c.name,
		Purpose: privacy.PurposeDiscover,
	}

	// Pre-flight privacy check before waiting on rate-limit timers so offline
	// mode returns immediately with zero delay and zero network activity.
	if err := c.privacy.Check(meta, parsedURL); err != nil {
		c.recordPrivacy(kind, false, err.Error(), querySummary)
		return nil, &ProviderError{
			Source:  c.name,
			Status:  model.ProviderStatusError,
			Class:   model.ErrNeedsUser,
			Message: err.Error(),
			Err:     err,
		}
	}
	c.recordPrivacy(kind, true, "", querySummary)

	if rem, limited := c.checkCooldown(); limited {
		return nil, &ProviderError{
			Source:     c.name,
			Status:     model.ProviderStatusRateLimited,
			Class:      model.ErrTransient,
			Code:       http.StatusTooManyRequests,
			RetryAfter: rem,
			Message:    fmt.Sprintf("rate limit backoff active (%s remaining)", rem.Round(time.Millisecond)),
			Err:        ErrRateLimited,
		}
	}

	if err := c.waitRateLimit(ctx); err != nil {
		return nil, &ProviderError{
			Source: c.name,
			Status: model.ProviderStatusError,
			Class:  model.ErrTransient,
			Err:    err,
		}
	}
	return parsedURL, nil
}

// noteRateLimited records a 429 from the upstream: it enters the exponential
// cooldown window and returns the matching ProviderError (and annotated RateLimit).
func (c *sourceClient) noteRateLimited(ctx context.Context, rl *RateLimit, retryAfter time.Duration, message string) (*RateLimit, *ProviderError) {
	backoff := c.enterCooldown(retryAfter)
	if rl == nil {
		rl = &RateLimit{}
	}
	rl.Exhausted = true
	if rl.QuotaNotice == "" {
		rl.QuotaNotice = fmt.Sprintf("rate limited (HTTP 429); backing off for %s", backoff.Round(time.Second))
	}
	recordRateLimitInContext(ctx, rl)
	return rl, &ProviderError{
		Source:     c.name,
		Status:     model.ProviderStatusRateLimited,
		Class:      model.ErrTransient,
		Code:       http.StatusTooManyRequests,
		RetryAfter: backoff,
		RateLimit:  rl,
		Message:    message,
		Err:        ErrRateLimited,
	}
}

// doGet performs a single privacy-checked, rate-limited GET without retry storms
// on 429. On 429 it records an exponential cooldown window so subsequent calls
// back off cleanly without hammering the upstream API.
func (c *sourceClient) doGet(ctx context.Context, rawURL string, kind privacy.RequestKind, querySummary string, headers map[string]string) ([]byte, *RateLimit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	parsedURL, err := c.acquire(ctx, rawURL, kind, querySummary)
	if err != nil {
		return nil, nil, err
	}
	meta := privacy.RequestMeta{
		Kind:    kind,
		Source:  c.name,
		Purpose: privacy.PurposeDiscover,
	}

	reqCtx := privacy.WithRequestMeta(ctx, meta)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		safeErr := sanitizeTransportError(err, parsedURL, c.secrets, querySummary)
		return nil, nil, &ProviderError{
			Source:  c.name,
			Status:  model.ProviderStatusError,
			Class:   model.ErrPermanent,
			Message: safeErr.Error(),
			Err:     safeErr,
		}
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := c.client.Do(req)
	if err != nil {
		safeErr := sanitizeTransportError(err, parsedURL, c.secrets, querySummary)
		if errors.Is(err, privacy.ErrDenied) {
			return nil, nil, &ProviderError{
				Source:  c.name,
				Status:  model.ProviderStatusError,
				Class:   model.ErrNeedsUser,
				Message: safeErr.Error(),
				Err:     safeErr,
			}
		}
		return nil, nil, &ProviderError{
			Source:  c.name,
			Status:  model.ProviderStatusError,
			Class:   model.ErrTransient,
			Message: safeErr.Error(),
			Err:     safeErr,
		}
	}

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	resp.Body.Close()

	rl := parseRateLimitHeaders(resp.Header)
	if rl != nil {
		recordRateLimitInContext(ctx, rl)
	}

	if readErr != nil {
		safeReadErr := sanitizeTransportError(readErr, parsedURL, c.secrets, querySummary)
		return nil, rl, &ProviderError{
			Source:    c.name,
			Status:    model.ProviderStatusError,
			Class:     model.ErrTransient,
			Code:      resp.StatusCode,
			RateLimit: rl,
			Message:   safeReadErr.Error(),
			Err:       safeReadErr,
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.resetCooldown()
		return body, rl, nil
	}

	snippet := strings.TrimSpace(string(body))
	if len(snippet) > maxErrorSnippetBytes {
		snippet = snippet[:maxErrorSnippetBytes]
	}
	snippet = redactSensitiveText(snippet, c.secrets, querySummary)

	if resp.StatusCode == http.StatusTooManyRequests {
		rl, pe := c.noteRateLimited(ctx, rl, parseRetryAfter(resp.Header.Get("Retry-After")), snippet)
		return nil, rl, pe
	}

	class := model.ErrPermanent
	switch {
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooEarly || resp.StatusCode >= 500:
		class = model.ErrTransient
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusPaymentRequired:
		class = model.ErrNeedsUser
	}

	return nil, rl, &ProviderError{
		Source:    c.name,
		Status:    model.ProviderStatusError,
		Class:     class,
		Code:      resp.StatusCode,
		RateLimit: rl,
		Message:   snippet,
	}
}

func (c *sourceClient) recordPrivacy(kind privacy.RequestKind, allowed bool, reason, querySummary string) {
	if c.recorder == nil {
		return
	}
	c.recorder.Record(PrivacyEvent{
		Source:      c.name,
		Kind:        kind,
		Allowed:     allowed,
		Reason:      reason,
		Query:       querySummary,
		TimestampMs: time.Now().UnixMilli(),
	})
}

func (c *sourceClient) checkCooldown() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !c.cooldownUntil.IsZero() && c.cooldownUntil.After(now) {
		return c.cooldownUntil.Sub(now), true
	}
	return 0, false
}

func (c *sourceClient) enterCooldown(retryAfter time.Duration) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.consecutive429++
	shift := c.consecutive429 - 1
	if shift > 4 {
		shift = 4
	}
	backoff := defaultBaseCooldown << shift
	if retryAfter > backoff {
		backoff = retryAfter
	}
	if backoff > maxRateLimitCooldown {
		backoff = maxRateLimitCooldown
	}
	c.cooldownUntil = time.Now().Add(backoff)
	return backoff
}

func (c *sourceClient) resetCooldown() {
	c.mu.Lock()
	c.consecutive429 = 0
	c.cooldownUntil = time.Time{}
	c.mu.Unlock()
}

func (c *sourceClient) waitRateLimit(ctx context.Context) error {
	if c.minInterval <= 0 {
		return nil
	}
	c.mu.Lock()
	now := time.Now()
	var wait time.Duration
	if !c.nextAllowed.IsZero() && c.nextAllowed.After(now) {
		wait = c.nextAllowed.Sub(now)
		c.nextAllowed = c.nextAllowed.Add(c.minInterval)
	} else {
		c.nextAllowed = now.Add(c.minInterval)
	}
	c.mu.Unlock()

	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func parseRetryAfter(val string) time.Duration {
	return retryafter.Parse(val, time.Now())
}

func parseRateLimitHeaders(h http.Header) *RateLimit {
	if len(h) == 0 {
		return nil
	}
	var rl RateLimit
	var hasAny bool

	if v, ok := parseHeaderInt(h, "X-RateLimit-Limit"); ok {
		rl.Limit = &v
		hasAny = true
	}
	if v, ok := parseHeaderInt(h, "X-RateLimit-Remaining"); ok {
		rl.Remaining = &v
		hasAny = true
		if v <= 0 {
			rl.Exhausted = true
		}
	}
	if v, ok := parseHeaderInt64(h, "X-RateLimit-Reset"); ok {
		rl.ResetSeconds = &v
		hasAny = true
	}
	if v, ok := parseHeaderFloat(h, "X-RateLimit-Limit-USD"); ok {
		rl.LimitUSD = &v
		hasAny = true
	}
	if v, ok := parseHeaderFloat(h, "X-RateLimit-Remaining-USD"); ok {
		rl.RemainingUSD = &v
		hasAny = true
		if v <= 0 {
			rl.Exhausted = true
		}
	}
	if v, ok := parseHeaderFloat(h, "X-RateLimit-Cost-USD"); ok {
		rl.CostUSD = &v
		hasAny = true
	}

	if !hasAny {
		return nil
	}
	return &rl
}

func parseHeaderInt(h http.Header, key string) (int, bool) {
	s := strings.TrimSpace(h.Get(key))
	if s == "" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseHeaderInt64(h http.Header, key string) (int64, bool) {
	s := strings.TrimSpace(h.Get(key))
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseHeaderFloat(h http.Header, key string) (float64, bool) {
	s := strings.TrimSpace(h.Get(key))
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// CheckQueryPrivacy enforces checker on q according to classifyQueryRequestKind
// without initiating network traffic (fail-closed when checker is nil).
func CheckQueryPrivacy(checker privacy.Checker, q Query) error {
	if checker == nil {
		return privacy.ErrOffline
	}
	return checker.Check(privacy.RequestMeta{
		Kind:    classifyQueryRequestKind(q),
		Purpose: privacy.PurposeDiscover,
	}, nil)
}

// classifyQueryRequestKind returns KindScrapeIdentifier when q consists solely
// of a single DOI or arXiv identifier (no author or year filter), and
// KindScrapeTitle otherwise.
func classifyQueryRequestKind(q Query) privacy.RequestKind {
	kw := strings.TrimSpace(q.Keywords)
	if kw == "" || strings.TrimSpace(q.Author) != "" || q.YearFrom != nil || q.YearTo != nil {
		return privacy.KindScrapeTitle
	}
	if strings.ContainsAny(kw, " \t\r\n") {
		return privacy.KindScrapeTitle
	}
	if _, ok := ident.NormalizeDOI(kw); ok {
		return privacy.KindScrapeIdentifier
	}
	if _, _, ok := ident.NormalizeArXiv(kw); ok {
		return privacy.KindScrapeIdentifier
	}
	return privacy.KindScrapeTitle
}

func normalizeQuery(q Query) (Query, error) {
	q.Keywords = provider.CleanText(q.Keywords)
	q.Author = provider.CleanText(q.Author)
	if q.Keywords == "" && q.Author == "" {
		return q, ErrInvalidQuery
	}
	if q.Limit <= 0 {
		q.Limit = DefaultLimit
	}
	if q.Limit > MaxLimit {
		q.Limit = MaxLimit
	}
	if q.YearFrom != nil && *q.YearFrom <= 0 {
		q.YearFrom = nil
	}
	if q.YearTo != nil && *q.YearTo <= 0 {
		q.YearTo = nil
	}
	if q.YearFrom != nil && q.YearTo != nil && *q.YearFrom > *q.YearTo {
		from, to := *q.YearTo, *q.YearFrom
		q.YearFrom = &from
		q.YearTo = &to
	}
	return q, nil
}

func querySummary(q Query) string {
	var parts []string
	if q.Keywords != "" {
		parts = append(parts, q.Keywords)
	}
	if q.Author != "" {
		parts = append(parts, "author:"+q.Author)
	}
	if q.YearFrom != nil || q.YearTo != nil {
		var yf, yt string
		if q.YearFrom != nil {
			yf = strconv.Itoa(*q.YearFrom)
		}
		if q.YearTo != nil {
			yt = strconv.Itoa(*q.YearTo)
		}
		parts = append(parts, "year:"+yf+"-"+yt)
	}
	return strings.Join(parts, " ")
}

type sanitizedError struct {
	msg   string
	cause error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.cause }

var (
	queryParamRE = regexp.MustCompile(`[?&](?:api_key|apikey|key|token|secret|mailto|search|term|query|q|filter|query\.bibliographic)=[^&\s"']*`)
	urlQueryRE   = regexp.MustCompile(`((?:https?://[^\s"'?]+|/[a-zA-Z0-9_./%-]+))\?[^\s"']*`)
)

func sanitizeTransportError(err error, parsedURL *url.URL, secrets []string, querySummary string) error {
	if err == nil {
		return nil
	}
	cause := err
	op := ""
	target := ""

	var ue *url.Error
	for errors.As(cause, &ue) {
		if op == "" && ue.Op != "" {
			op = ue.Op
		}
		if target == "" && ue.URL != "" {
			if u, pErr := url.Parse(ue.URL); pErr == nil && u.Scheme != "" && u.Host != "" {
				target = u.Scheme + "://" + u.Host
			}
		}
		if ue.Err == nil || ue.Err == cause {
			break
		}
		cause = ue.Err
	}
	if target == "" && parsedURL != nil && parsedURL.Scheme != "" && parsedURL.Host != "" {
		target = parsedURL.Scheme + "://" + parsedURL.Host
	}

	innerMsg := redactSensitiveText(cause.Error(), secrets, querySummary)
	var msg string
	switch {
	case op != "" && target != "":
		msg = fmt.Sprintf("%s %s: %s", op, target, innerMsg)
	case target != "":
		msg = fmt.Sprintf("%s: %s", target, innerMsg)
	default:
		msg = innerMsg
	}
	return &sanitizedError{msg: msg, cause: cause}
}

func redactSensitiveText(text string, secrets []string, querySummary string) string {
	if text == "" {
		return ""
	}
	out := text
	out = urlQueryRE.ReplaceAllString(out, "$1?[redacted]")
	out = queryParamRE.ReplaceAllString(out, "?[redacted]")
	for _, s := range secrets {
		if s == "" {
			continue
		}
		out = strings.ReplaceAll(out, s, "[redacted]")
		if esc := url.QueryEscape(s); esc != "" && esc != s {
			out = strings.ReplaceAll(out, esc, "[redacted]")
		}
	}
	if qs := strings.TrimSpace(querySummary); qs != "" {
		out = strings.ReplaceAll(out, qs, "[redacted]")
		if esc := url.QueryEscape(qs); esc != "" {
			out = strings.ReplaceAll(out, esc, "[redacted]")
		}
		for _, tok := range strings.Fields(qs) {
			tok = strings.TrimPrefix(tok, "author:")
			if len(tok) < 4 || strings.HasPrefix(tok, "year:") {
				continue
			}
			out = strings.ReplaceAll(out, tok, "[redacted]")
			if esc := url.QueryEscape(tok); esc != "" && esc != tok {
				out = strings.ReplaceAll(out, esc, "[redacted]")
			}
		}
	}
	return out
}
