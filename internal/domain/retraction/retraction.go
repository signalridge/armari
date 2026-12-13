// Package retraction checks DOIs against online Crossref (including Retraction
// Watch update-to/updated-by/relation fields) and OpenAlex is_retracted,
// strictly gated by privacy policy and outbound approval (spec.md P1-13, U-04).
package retraction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/provider/crossref"
	"github.com/signalridge/armari/internal/domain/provider/openalex"
	"github.com/signalridge/armari/internal/platform/pathutil"
	"github.com/signalridge/armari/internal/platform/retryafter"
)

// Retraction status constants returned in Result.Status.
const (
	StatusRetracted = "retracted"
	StatusConcern   = "concern"
	StatusCorrected = "corrected"
	StatusClean     = "clean"
	StatusUnchecked = "unchecked"
)

// Canonical source identifiers recorded in SourceOutcomes and Notices.
const (
	SourceCrossref = "crossref"
	SourceOpenAlex = "openalex"
)

// ExtraKeyRetraction is the Paper.Extra key used to cache a retraction Result.
const ExtraKeyRetraction = "retraction"

const (
	defaultUserAgent       = "armari/0.1 (local-reference-manager)"
	defaultRequestTimeout  = 20 * time.Second
	maxResponseBytes       = 8 * 1024 * 1024
	maxErrorSnippetBytes   = 512
	maxRedirects           = 5
	defaultLimiterPriority = 2 // > sched.PriorityInteractive (1) so background checks do not preempt interactive traffic
)

var (
	// ErrApprovalRequired indicates an outbound request or redirect hop lacks approval.
	ErrApprovalRequired = errors.New("retraction: outbound approval required")
)

// AuthRequest identifies the target origin and paper context for an outbound check.
type AuthRequest struct {
	LibraryID string
	PaperID   string
	Private   bool
	Source    string
	TargetURL string
}

// OutboundAuthorizer enforces per-library outbound approvals before HTTP requests
// and redirect hops are dispatched.
type OutboundAuthorizer interface {
	Authorize(ctx context.Context, req AuthRequest) error
}

// OutboundAuthorizerFunc adapts a function to OutboundAuthorizer.
// A nil function fails closed with ErrApprovalRequired.
type OutboundAuthorizerFunc func(ctx context.Context, req AuthRequest) error

// Authorize calls f(ctx, req) or fails closed when f is nil.
func (f OutboundAuthorizerFunc) Authorize(ctx context.Context, req AuthRequest) error {
	if f == nil {
		return fmt.Errorf("%w: nil outbound authorizer", ErrApprovalRequired)
	}
	return f(ctx, req)
}

// ProviderLimiter coordinates shared per-provider concurrency and 429 cooldowns.
type ProviderLimiter interface {
	Acquire(ctx context.Context, provider string, priority int) (release func(), err error)
	Pause(provider string, retryAfter time.Duration) time.Time
}

// Notice describes a single retraction, expression of concern, or correction notice.
type Notice struct {
	DOI         string `json:"doi,omitempty"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	Label       string `json:"label,omitempty"`
	Source      string `json:"source,omitempty"`
	Date        string `json:"date,omitempty"`
	TimestampMs int64  `json:"timestampMs,omitempty"`
	RecordID    string `json:"recordId,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// SourceOutcome records the per-source check status.
type SourceOutcome struct {
	Source     string `json:"source"`
	Status     string `json:"status"` // ok, not_found, disabled, transient, needs_user, permanent, skipped
	HTTPStatus int    `json:"httpStatus,omitempty"`
	Message    string `json:"message,omitempty"`

	privacyBlocked  bool
	approvalBlocked bool
}

// Input specifies the paper and DOI to check for retractions or corrections.
type Input struct {
	LibraryID string
	PaperID   string
	DOI       string
	Private   bool
	Priority  int
}

// Result holds the aggregated retraction and correction check outcome.
type Result struct {
	DOI               string                   `json:"doi,omitempty"`
	Status            string                   `json:"status"`
	CheckedAt         int64                    `json:"checkedAt,omitempty"`
	Notices           []Notice                 `json:"notices,omitempty"`
	NoticeDOIs        []string                 `json:"noticeDois,omitempty"`
	Reasons           []string                 `json:"reasons,omitempty"`
	IsUpdateNotice    bool                     `json:"isUpdateNotice,omitempty"`
	UpdatesTargetDOIs []string                 `json:"updatesTargetDois,omitempty"`
	SourcesChecked    []string                 `json:"sourcesChecked,omitempty"`
	SourceOutcomes    map[string]SourceOutcome `json:"sourceOutcomes,omitempty"`
	PrivacyBlocked    bool                     `json:"privacyBlocked,omitempty"`
	ApprovalBlocked   bool                     `json:"approvalBlocked,omitempty"`
	Error             string                   `json:"error,omitempty"`
}

// Config configures a retraction Checker.
type Config struct {
	Privacy          privacy.Checker
	Authorizer       OutboundAuthorizer
	Limiter          ProviderLimiter
	HTTPClient       *http.Client
	Timeout          time.Duration
	CrossrefBaseURL  string
	OpenAlexBaseURL  string
	CrossrefEnabled  *bool
	OpenAlexEnabled  *bool
	CrossrefMailto   string
	OpenAlexAPIKey   string
	MinInterval      time.Duration
	DisableRateLimit bool
	Now              func() time.Time
}

// Checker queries online Crossref and OpenAlex APIs to determine retraction,
// expression-of-concern, and correction status for non-private DOIs.
type Checker struct {
	privacy          privacy.Checker
	authorizer       OutboundAuthorizer
	limiter          ProviderLimiter
	baseHTTP         *http.Client
	crossrefBaseURL  string
	openAlexBaseURL  string
	crossrefEnabled  bool
	openAlexEnabled  bool
	crossrefMailto   string
	openAlexAPIKey   string
	minInterval      time.Duration
	disableRateLimit bool
	now              func() time.Time

	mu          sync.Mutex
	nextAllowed map[string]time.Time
}

// NewChecker constructs a Checker. If cfg.Privacy is nil, a fail-closed offline
// policy manager is installed. If cfg.Authorizer is nil, outbound requests fail
// closed with ErrApprovalRequired.
func NewChecker(cfg Config) *Checker {
	priv := cfg.Privacy
	if priv == nil {
		priv = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	baseHTTP := cfg.HTTPClient
	if baseHTTP == nil {
		baseHTTP = &http.Client{Timeout: timeout}
	} else {
		cp := *baseHTTP
		if cp.Timeout <= 0 {
			cp.Timeout = timeout
		}
		baseHTTP = &cp
	}

	crBase := strings.TrimRight(strings.TrimSpace(cfg.CrossrefBaseURL), "/")
	if crBase == "" {
		crBase = crossref.DefaultBaseURL
	}
	oaBase := strings.TrimRight(strings.TrimSpace(cfg.OpenAlexBaseURL), "/")
	if oaBase == "" {
		oaBase = openalex.DefaultBaseURL
	}

	crEnabled := true
	if cfg.CrossrefEnabled != nil {
		crEnabled = *cfg.CrossrefEnabled
	}
	oaEnabled := true
	if cfg.OpenAlexEnabled != nil {
		oaEnabled = *cfg.OpenAlexEnabled
	}
	minInterval := cfg.MinInterval
	if minInterval == 0 {
		minInterval = 150 * time.Millisecond
	}
	if cfg.DisableRateLimit {
		minInterval = 0
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Checker{
		privacy:          priv,
		authorizer:       cfg.Authorizer,
		limiter:          cfg.Limiter,
		baseHTTP:         baseHTTP,
		crossrefBaseURL:  crBase,
		openAlexBaseURL:  oaBase,
		crossrefEnabled:  crEnabled,
		openAlexEnabled:  oaEnabled,
		crossrefMailto:   strings.TrimSpace(cfg.CrossrefMailto),
		openAlexAPIKey:   strings.TrimSpace(cfg.OpenAlexAPIKey),
		minInterval:      minInterval,
		disableRateLimit: cfg.DisableRateLimit,
		now:              nowFn,
		nextAllowed:      make(map[string]time.Time),
	}
}

// Check inspects in.DOI against Crossref and OpenAlex, returning a Result whose
// Status is one of retracted, concern, corrected, clean, or unchecked.
func (c *Checker) Check(ctx context.Context, in Input) (Result, error) {
	if c == nil {
		return Result{
			Status: StatusUnchecked,
			Error:  "retraction checker is nil",
		}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nowMs := c.now().UnixMilli()
	res := Result{
		Status:         StatusUnchecked,
		CheckedAt:      nowMs,
		SourceOutcomes: make(map[string]SourceOutcome),
	}

	doi, ok := ident.NormalizeDOI(in.DOI)
	if !ok {
		res.Error = "missing or invalid DOI"
		return res, nil
	}
	res.DOI = doi

	if in.Private {
		res.PrivacyBlocked = true
		res.Error = privacy.ErrPrivatePaper.Error()
		return res, nil
	}

	meta := privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		PaperID: in.PaperID,
		Private: in.Private,
	}
	if err := c.checkPrivacy(ctx, meta, nil); err != nil {
		res.PrivacyBlocked = true
		res.Error = c.redact(err.Error())
		return res, nil
	}

	var notices []Notice
	var updatesTargets []string
	var isUpdateNotice bool
	var openAlexRetracted bool

	if c.crossrefEnabled {
		res.SourcesChecked = append(res.SourcesChecked, SourceCrossref)
		crWork, outcome := c.fetchCrossref(ctx, in, doi)
		res.SourceOutcomes[SourceCrossref] = outcome
		if outcome.Status == "ok" {
			extracted, targets, noticeFlag := extractCrossrefNotices(crWork)
			notices = append(notices, extracted...)
			updatesTargets = append(updatesTargets, targets...)
			isUpdateNotice = noticeFlag
		}
	} else {
		res.SourceOutcomes[SourceCrossref] = SourceOutcome{Source: SourceCrossref, Status: "disabled"}
	}

	if c.openAlexEnabled {
		res.SourcesChecked = append(res.SourcesChecked, SourceOpenAlex)
		oaWork, outcome := c.fetchOpenAlex(ctx, in, doi)
		res.SourceOutcomes[SourceOpenAlex] = outcome
		if outcome.Status == "ok" && oaWork.IsRetracted {
			openAlexRetracted = true
			notices = append(notices, Notice{
				Type:   "retraction",
				Status: StatusRetracted,
				Source: SourceOpenAlex,
			})
		}
	} else {
		res.SourceOutcomes[SourceOpenAlex] = SourceOutcome{Source: SourceOpenAlex, Status: "disabled"}
	}

	res.IsUpdateNotice = isUpdateNotice
	res.UpdatesTargetDOIs = dedupeStrings(updatesTargets)
	res.Notices = deduplicateNotices(notices)

	for _, n := range res.Notices {
		if n.DOI != "" {
			res.NoticeDOIs = append(res.NoticeDOIs, n.DOI)
		}
		reason := n.Reason
		if reason == "" {
			reason = n.Label
		}
		if reason == "" && n.Source != SourceOpenAlex {
			reason = n.Type
		}
		if reason != "" {
			res.Reasons = append(res.Reasons, reason)
		}
	}
	res.NoticeDOIs = dedupeStrings(res.NoticeDOIs)
	res.Reasons = dedupeStrings(res.Reasons)

	res.Status, res.ApprovalBlocked, res.PrivacyBlocked, res.Error = determineStatus(
		res.Notices,
		openAlexRetracted,
		res.SourceOutcomes,
	)
	return res, nil
}

func determineStatus(
	notices []Notice,
	openAlexRetracted bool,
	outcomes map[string]SourceOutcome,
) (status string, outApproval bool, outPrivacy bool, errMsg string) {
	var hasRetraction, hasConcern, hasCorrection bool
	var maxRetractTs, maxReinstateTs int64
	allRetractionsDated := true
	for _, n := range notices {
		switch {
		case n.Type == "reinstatement":
			if n.TimestampMs > maxReinstateTs {
				maxReinstateTs = n.TimestampMs
			}
		case n.Status == StatusRetracted:
			hasRetraction = true
			if n.TimestampMs <= 0 {
				allRetractionsDated = false
			} else if n.TimestampMs > maxRetractTs {
				maxRetractTs = n.TimestampMs
			}
		case n.Status == StatusConcern:
			hasConcern = true
		case n.Status == StatusCorrected:
			hasCorrection = true
		}
	}
	if hasRetraction && !openAlexRetracted && allRetractionsDated && maxReinstateTs > 0 && maxReinstateTs > maxRetractTs {
		hasRetraction = false
	}

	var okCount, notFoundCount, enabledCount int
	var firstErr string
	for _, out := range outcomes {
		if out.privacyBlocked {
			outPrivacy = true
		}
		if out.approvalBlocked {
			outApproval = true
		}
		if out.Status == "disabled" || out.Status == "skipped" {
			continue
		}
		enabledCount++
		switch out.Status {
		case "ok":
			okCount++
		case "not_found":
			notFoundCount++
		default:
			if firstErr == "" {
				if out.Message != "" {
					firstErr = out.Message
				} else if out.HTTPStatus > 0 {
					firstErr = fmt.Sprintf("%s failed (%s, HTTP %d)", out.Source, out.Status, out.HTTPStatus)
				} else {
					firstErr = fmt.Sprintf("%s failed (%s)", out.Source, out.Status)
				}
			}
		}
	}

	if hasRetraction {
		return StatusRetracted, outApproval, outPrivacy, ""
	}
	if hasConcern {
		return StatusConcern, outApproval, outPrivacy, ""
	}
	if hasCorrection {
		return StatusCorrected, outApproval, outPrivacy, ""
	}

	if enabledCount == 0 {
		return StatusUnchecked, outApproval, outPrivacy, "all retraction check sources disabled"
	}
	if firstErr != "" {
		return StatusUnchecked, outApproval, outPrivacy, firstErr
	}
	if okCount == 0 && notFoundCount == enabledCount {
		return StatusUnchecked, outApproval, outPrivacy, "DOI not found in Crossref or OpenAlex"
	}
	if okCount > 0 {
		return StatusClean, outApproval, outPrivacy, ""
	}
	return StatusUnchecked, outApproval, outPrivacy, "retraction check incomplete"
}

type crossrefWorkResponse struct {
	Status  string       `json:"status"`
	Message crossrefWork `json:"message"`
}

type crossrefWork struct {
	DOI       string                    `json:"DOI"`
	Type      string                    `json:"type"`
	Title     []string                  `json:"title"`
	UpdatedBy []crossrefUpdateNotice    `json:"updated-by"`
	UpdateTo  []crossrefUpdateNotice    `json:"update-to"`
	Relation  map[string][]relationItem `json:"relation"`
}

type crossrefUpdateNotice struct {
	DOI      string        `json:"DOI"`
	Type     string        `json:"type"`
	Label    string        `json:"label"`
	Source   string        `json:"source"`
	RecordID string        `json:"record-id"`
	Updated  *crossrefDate `json:"updated"`
}

type crossrefDate struct {
	DateParts [][]int `json:"date-parts"`
	DateTime  string  `json:"date-time"`
	Timestamp int64   `json:"timestamp"`
}

type relationItem struct {
	IDType     string `json:"id-type"`
	ID         string `json:"id"`
	AssertedBy string `json:"asserted-by"`
}

type openAlexWork struct {
	ID          string `json:"id"`
	DOI         string `json:"doi"`
	Title       string `json:"title"`
	Type        string `json:"type"`
	IsRetracted bool   `json:"is_retracted"`
}

func (c *Checker) fetchCrossref(ctx context.Context, in Input, doi string) (crossrefWork, SourceOutcome) {
	reqURL := fmt.Sprintf("%s/works/%s", c.crossrefBaseURL, url.PathEscape(doi))
	if c.crossrefMailto != "" {
		reqURL += "?mailto=" + url.QueryEscape(c.crossrefMailto)
	}
	var headers map[string]string
	if c.crossrefMailto != "" {
		headers = map[string]string{
			"User-Agent": fmt.Sprintf("%s (mailto:%s)", defaultUserAgent, c.crossrefMailto),
		}
	}
	body, outcome := c.doGet(ctx, in, SourceCrossref, reqURL, headers)
	if outcome.Status != "ok" {
		return crossrefWork{}, outcome
	}
	var env crossrefWorkResponse
	if err := json.Unmarshal(body, &env); err != nil {
		return crossrefWork{}, SourceOutcome{
			Source:  SourceCrossref,
			Status:  "permanent",
			Message: fmt.Sprintf("decode Crossref JSON: %v", err),
		}
	}
	if !strings.EqualFold(strings.TrimSpace(env.Status), "ok") || strings.TrimSpace(env.Message.DOI) == "" {
		return crossrefWork{}, SourceOutcome{
			Source:     SourceCrossref,
			Status:     "permanent",
			HTTPStatus: outcome.HTTPStatus,
			Message:    "invalid or empty Crossref work payload",
		}
	}
	return env.Message, outcome
}

func (c *Checker) fetchOpenAlex(ctx context.Context, in Input, doi string) (openAlexWork, SourceOutcome) {
	reqURL := fmt.Sprintf("%s/works/%s", c.openAlexBaseURL, url.PathEscape("https://doi.org/"+doi))
	if c.openAlexAPIKey != "" {
		reqURL += "?api_key=" + url.QueryEscape(c.openAlexAPIKey)
	}
	body, outcome := c.doGet(ctx, in, SourceOpenAlex, reqURL, nil)
	if outcome.Status != "ok" {
		return openAlexWork{}, outcome
	}
	var w openAlexWork
	if err := json.Unmarshal(body, &w); err != nil {
		return openAlexWork{}, SourceOutcome{
			Source:  SourceOpenAlex,
			Status:  "permanent",
			Message: fmt.Sprintf("decode OpenAlex JSON: %v", err),
		}
	}
	if strings.TrimSpace(w.ID) == "" && strings.TrimSpace(w.DOI) == "" {
		return openAlexWork{}, SourceOutcome{
			Source:     SourceOpenAlex,
			Status:     "permanent",
			HTTPStatus: outcome.HTTPStatus,
			Message:    "invalid or empty OpenAlex work payload",
		}
	}
	return w, outcome
}

func (c *Checker) doGet(ctx context.Context, in Input, source, rawURL string, headers map[string]string) ([]byte, SourceOutcome) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, SourceOutcome{Source: source, Status: "permanent", Message: c.redact(err.Error())}
	}
	meta := privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		PaperID: in.PaperID,
		Private: in.Private,
		Source:  source,
	}
	if err := c.checkHop(ctx, in, source, meta, parsed); err != nil {
		return nil, c.classifyErrOutcome(source, err)
	}

	if c.limiter != nil {
		prio := in.Priority
		if prio <= 0 {
			prio = defaultLimiterPriority
		}
		release, err := c.limiter.Acquire(ctx, source, prio)
		if err != nil {
			return nil, SourceOutcome{Source: source, Status: "transient", Message: c.redact(err.Error())}
		}
		defer release()
	}
	if err := c.waitRateLimit(ctx, source); err != nil {
		return nil, SourceOutcome{Source: source, Status: "transient", Message: c.redact(err.Error())}
	}

	client := privacy.WrapClient(c.baseHTTP, c.privacy)
	origRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		if err := c.checkHop(req.Context(), in, source, meta, req.URL); err != nil {
			return err
		}
		if origRedirect != nil {
			return origRedirect(req, via)
		}
		return nil
	}

	reqCtx := privacy.WithRequestMeta(ctx, meta)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, SourceOutcome{Source: source, Status: "permanent", Message: c.redact(err.Error())}
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, c.classifyErrOutcome(source, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	resp.Body.Close()
	if readErr != nil {
		return nil, SourceOutcome{Source: source, Status: "transient", HTTPStatus: resp.StatusCode, Message: c.redact(readErr.Error())}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, SourceOutcome{Source: source, Status: "ok", HTTPStatus: resp.StatusCode}
	}

	snippet := pathutil.TruncateUTF8(strings.TrimSpace(string(body)), maxErrorSnippetBytes)
	snippet = c.redact(snippet)

	switch {
	case resp.StatusCode == http.StatusTooManyRequests && source == SourceOpenAlex && openAlexDailyBudget(body):
		// The daily budget will not come back in a retry's time frame: pause
		// the provider until its reset and report a quota outcome, not a
		// transient one, so the job is not retried six times.
		wait := openAlexBudgetWait(resp.Header, c.now())
		if c.limiter != nil {
			c.limiter.Pause(source, wait)
		}
		return nil, SourceOutcome{Source: source, Status: "quota", HTTPStatus: resp.StatusCode, Message: snippet}
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, SourceOutcome{Source: source, Status: "not_found", HTTPStatus: resp.StatusCode, Message: snippet}
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooEarly || (resp.StatusCode >= 500 && resp.StatusCode <= 599):
		if c.limiter != nil && resp.StatusCode == http.StatusTooManyRequests {
			c.limiter.Pause(source, parseRetryAfter(resp.Header.Get("Retry-After")))
		}
		return nil, SourceOutcome{Source: source, Status: "transient", HTTPStatus: resp.StatusCode, Message: snippet}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusPaymentRequired:
		return nil, SourceOutcome{Source: source, Status: "needs_user", HTTPStatus: resp.StatusCode, Message: snippet}
	default:
		return nil, SourceOutcome{Source: source, Status: "permanent", HTTPStatus: resp.StatusCode, Message: snippet}
	}
}

func (c *Checker) checkHop(ctx context.Context, in Input, source string, meta privacy.RequestMeta, target *url.URL) error {
	if err := c.checkPrivacy(ctx, meta, target); err != nil {
		return err
	}
	if c.authorizer == nil || target == nil {
		return fmt.Errorf("%w: no outbound authorizer configured for %s", ErrApprovalRequired, source)
	}
	if err := c.authorizer.Authorize(ctx, AuthRequest{
		LibraryID: in.LibraryID,
		PaperID:   in.PaperID,
		Private:   in.Private,
		Source:    source,
		TargetURL: target.String(),
	}); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrApprovalRequired, err)
	}
	return nil
}

func (c *Checker) checkPrivacy(ctx context.Context, meta privacy.RequestMeta, target *url.URL) error {
	if cc, ok := c.privacy.(privacy.ContextChecker); ok {
		return cc.CheckContext(ctx, meta, target)
	}
	return c.privacy.Check(meta, target)
}

func (c *Checker) classifyErrOutcome(source string, err error) SourceOutcome {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return SourceOutcome{Source: source, Status: "transient", Message: c.redact(err.Error())}
	}
	if errors.Is(err, privacy.ErrDenied) {
		return SourceOutcome{Source: source, Status: "needs_user", Message: c.redact(err.Error()), privacyBlocked: true}
	}
	if errors.Is(err, ErrApprovalRequired) {
		return SourceOutcome{Source: source, Status: "needs_user", Message: c.redact(err.Error()), approvalBlocked: true}
	}
	return SourceOutcome{Source: source, Status: "transient", Message: c.redact(err.Error())}
}

func (c *Checker) redact(s string) string {
	out := s
	for _, secret := range []string{c.openAlexAPIKey, c.crossrefMailto} {
		if secret == "" {
			continue
		}
		out = strings.ReplaceAll(out, secret, "[redacted]")
		if enc := url.QueryEscape(secret); enc != secret {
			out = strings.ReplaceAll(out, enc, "[redacted]")
		}
		if penc := url.PathEscape(secret); penc != secret {
			out = strings.ReplaceAll(out, penc, "[redacted]")
		}
	}
	return out
}

func (c *Checker) waitRateLimit(ctx context.Context, source string) error {
	if c.disableRateLimit || c.minInterval <= 0 {
		return nil
	}
	c.mu.Lock()
	now := time.Now()
	var wait time.Duration
	if next := c.nextAllowed[source]; !next.IsZero() && next.After(now) {
		wait = next.Sub(now)
		c.nextAllowed[source] = next.Add(c.minInterval)
	} else {
		c.nextAllowed[source] = now.Add(c.minInterval)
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

func extractCrossrefNotices(w crossrefWork) (notices []Notice, targets []string, isUpdateNotice bool) {
	for _, u := range w.UpdatedBy {
		normType := normalizeNoticeType(u.Type, u.Label)
		status := classifyNoticeType(normType)
		if status == "" && normType != "reinstatement" {
			continue
		}
		noticeDOI, _ := ident.NormalizeDOI(u.DOI)
		dateStr, ts := extractCrossrefDate(u.Updated)
		src := strings.TrimSpace(u.Source)
		if src == "" {
			src = SourceCrossref
		}
		label := strings.TrimSpace(u.Label)
		if label == "" {
			label = normType
		}
		notices = append(notices, Notice{
			DOI:         noticeDOI,
			Type:        normType,
			Status:      status,
			Label:       label,
			Source:      src,
			Date:        dateStr,
			TimestampMs: ts,
			RecordID:    strings.TrimSpace(u.RecordID),
			Reason:      label,
		})
	}

	for relType, items := range w.Relation {
		key := strings.ToLower(strings.TrimSpace(relType))
		switch key {
		case "is-retracted-by", "is-withdrawn-by", "has-expression-of-concern", "is-corrected-by":
			normType, status := relationKeyToNotice(key)
			for _, it := range items {
				var noticeDOI string
				if strings.EqualFold(it.IDType, "doi") || it.IDType == "" {
					noticeDOI, _ = ident.NormalizeDOI(it.ID)
				}
				src := strings.TrimSpace(it.AssertedBy)
				if src == "" {
					src = SourceCrossref
				}
				notices = append(notices, Notice{
					DOI:    noticeDOI,
					Type:   normType,
					Status: status,
					Label:  key,
					Source: src,
					Reason: key,
				})
			}
		case "retracts", "corrects", "is-retraction-of", "is-correction-of", "is-expression-of-concern-of":
			isUpdateNotice = true
			for _, it := range items {
				if d, ok := ident.NormalizeDOI(it.ID); ok {
					targets = append(targets, d)
				}
			}
		}
	}

	if len(w.UpdateTo) > 0 {
		isUpdateNotice = true
		for _, u := range w.UpdateTo {
			if d, ok := ident.NormalizeDOI(u.DOI); ok {
				targets = append(targets, d)
			}
		}
	}
	return notices, targets, isUpdateNotice
}

func relationKeyToNotice(key string) (normType, status string) {
	switch key {
	case "is-retracted-by":
		return "retraction", StatusRetracted
	case "is-withdrawn-by":
		return "withdrawal", StatusRetracted
	case "has-expression-of-concern":
		return "expression-of-concern", StatusConcern
	case "is-corrected-by":
		return "correction", StatusCorrected
	default:
		return key, ""
	}
}

func normalizeNoticeType(rawType, rawLabel string) string {
	cleaned := strings.NewReplacer("_", " ", "-", " ").Replace(strings.ToLower(strings.TrimSpace(rawType)))
	parts := strings.Fields(cleaned)
	if len(parts) > 0 {
		s := strings.Join(parts, "-")
		if classifyNoticeType(s) != "" || s == "reinstatement" {
			return s
		}
	}
	l := strings.ToLower(strings.TrimSpace(rawLabel))
	switch {
	case strings.Contains(l, "retract"):
		return "retraction"
	case strings.Contains(l, "withdraw"):
		return "withdrawal"
	case strings.Contains(l, "concern"):
		return "expression-of-concern"
	case strings.Contains(l, "corrigend") || strings.Contains(l, "errat") || strings.Contains(l, "correct") || strings.Contains(l, "addend"):
		return "correction"
	case strings.Contains(l, "reinstate"):
		return "reinstatement"
	default:
		if len(parts) > 0 {
			return strings.Join(parts, "-")
		}
		return l
	}
}

func classifyNoticeType(normType string) string {
	switch normType {
	case "retraction", "withdrawal", "removal", "partial-retraction", "retract-and-replace", "retraction-and-replacement", "retract", "withdrawn":
		return StatusRetracted
	case "expression-of-concern", "concern":
		return StatusConcern
	case "correction", "erratum", "errata", "corrigendum", "corrigenda", "addendum", "clarification":
		return StatusCorrected
	default:
		return ""
	}
}

func extractCrossrefDate(d *crossrefDate) (string, int64) {
	if d == nil {
		return "", 0
	}
	dateStr, _ := crossref.PickDate(&crossref.Date{DateParts: d.DateParts})
	if dateStr == "" && len(d.DateTime) >= 10 {
		dateStr = d.DateTime[:10]
	}
	return dateStr, d.Timestamp
}

func deduplicateNotices(in []Notice) []Notice {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]Notice, 0, len(in))
	for _, n := range in {
		key := n.DOI + "|" + n.Type + "|" + n.Source + "|" + n.RecordID
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, n)
	}
	return out
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func parseRetryAfter(val string) time.Duration {
	return retryafter.Parse(val, time.Now())
}

// SetExtra stores res in extra[ExtraKeyRetraction] (allocating a new map when nil).
func SetExtra(extra map[string]any, res Result) map[string]any {
	out := make(map[string]any, len(extra)+1)
	for k, v := range extra {
		out[k] = v
	}
	out[ExtraKeyRetraction] = res
	return out
}

// ParseExtra extracts a cached retraction Result from Paper.Extra, supporting
// both in-memory structs and JSON-decoded maps.
func ParseExtra(extra map[string]any) (Result, bool) {
	if extra == nil {
		return Result{}, false
	}
	raw, ok := extra[ExtraKeyRetraction]
	if !ok || raw == nil {
		return Result{}, false
	}
	switch v := raw.(type) {
	case Result:
		if v.Status == "" {
			return Result{}, false
		}
		return v, true
	case *Result:
		if v == nil || v.Status == "" {
			return Result{}, false
		}
		return *v, true
	case map[string]any:
		b, err := json.Marshal(v)
		if err != nil {
			return Result{}, false
		}
		var out Result
		if err := json.Unmarshal(b, &out); err != nil || out.Status == "" {
			return Result{}, false
		}
		return out, true
	default:
		return Result{}, false
	}
}

// openAlexDailyBudget reports whether a 429 body is OpenAlex's daily_budget signal.
func openAlexDailyBudget(body []byte) bool {
	var payload struct {
		Reason string `json:"reason"`
	}
	return json.Unmarshal(body, &payload) == nil && payload.Reason == "daily_budget"
}

// openAlexBudgetWait follows the provider's reset header, capped at the next
// UTC midnight plus an hour (the budget is documented as daily).
func openAlexBudgetWait(h http.Header, now time.Time) time.Duration {
	u := now.UTC()
	limit := time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC).Sub(u) + time.Hour
	wait := parseRetryAfter(h.Get("Retry-After"))
	if wait <= 0 {
		if secs, err := strconv.Atoi(strings.TrimSpace(h.Get("X-RateLimit-Reset"))); err == nil && secs > 0 {
			wait = time.Duration(secs) * time.Second
		}
	}
	if wait <= 0 || wait > limit {
		wait = limit
	}
	return wait
}
