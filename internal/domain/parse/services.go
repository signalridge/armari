package parse

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/netutil"
)

// ServiceKind identifies a configured external layout/metadata parsing service.
type ServiceKind string

const (
	ServiceGROBID  ServiceKind = "grobid"
	ServiceDocling ServiceKind = "docling"
	ServiceMinerU  ServiceKind = "mineru"
	// ServicePaddleOCR is PaddleOCR-VL / PP-StructureV3 layout parsing, self-hosted or AI Studio.
	ServicePaddleOCR ServiceKind = "paddleocr"
)

// serviceKinds is the registration and display order of the parser services.
var serviceKinds = []ServiceKind{ServiceGROBID, ServiceDocling, ServiceMinerU, ServicePaddleOCR}

// Service modes. The mineru and paddleocr services have a cloud mode: the PDF
// then goes to mineru.net or AI Studio instead of a service the user runs (spec.md §8.5).
const ServiceModeCloud = "cloud"

// Default local loopback endpoints per spec.md §8.5 and deploy/compose.yaml.
const (
	DefaultGROBIDURL  = "http://127.0.0.1:8070"
	DefaultDoclingURL = "http://127.0.0.1:5001"
	DefaultMinerUURL  = "http://127.0.0.1:8000"
	// DefaultPaddleOCRURL is declared in paddleocr.go.

	defaultProbeTimeout  = 5 * time.Second
	defaultPollInterval  = 5 * time.Minute
	defaultParseTimeout  = 120 * time.Second
	maxErrorResponseBody = 8192
)

var (
	// Parser HTTP response body limits. Docling and MinerU JSON may embed
	// base64-encoded page/figure images, so their ceiling matches paddleocr.
	grobidMaxResponseBytes  int64 = 128 << 20
	doclingMaxResponseBytes int64 = 256 << 20
	mineruMaxResponseBytes  int64 = 256 << 20
)

func readParserResponseBody(resp *http.Response, service, op string, maxBytes int64) ([]byte, error) {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
		return nil, newHTTPStatusError(service, op, resp, errBody)
	}
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: read response: %w", service, err)
	}
	if int64(len(respBytes)) > maxBytes {
		return nil, fmt.Errorf("%w: %s: response exceeds %d bytes", ErrParseRejected, service, maxBytes)
	}
	return respBytes, nil
}

var (
	// ErrInvalidServiceURL is returned when a service base URL is empty or malformed.
	ErrInvalidServiceURL = errors.New("parse: invalid service URL")
	// ErrNonLoopbackUnconfirmed is returned when a non-loopback service URL has
	// not been explicitly confirmed by the user (spec.md §8.5, §13.3).
	ErrNonLoopbackUnconfirmed = errors.New("parse: non-loopback service URL requires user confirmation")
	// ErrPrivatePaperDisallowed is returned when a private paper would be sent
	// to a non-loopback parsing service (spec.md §8.5, §13.3).
	ErrPrivatePaperDisallowed = errors.New("parse: private paper cannot be sent to non-loopback service")
	// ErrUnknownService is returned for an unrecognized ServiceKind.
	ErrUnknownService = errors.New("parse: unknown service")
	// ErrServiceUnavailable is returned when an external service cannot be reached
	// or is disabled/unconfigured.
	ErrServiceUnavailable = errors.New("parse: external service unavailable")
)

// EndpointAuthorizer integrates with internal/privacy to confirm non-loopback
// parsing endpoints and enforce per-paper privacy rules (spec.md §8.5, §13.3).
type EndpointAuthorizer interface {
	ConfirmNonLoopback(ctx context.Context, service ServiceKind, endpoint string) (bool, error)
	AllowPaperToService(ctx context.Context, service ServiceKind, endpoint string, paperPrivate bool) (bool, error)
}

// HTTPDoer abstracts *http.Client for test injection and privacy wrapping.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// ServiceConfig describes the user's configuration for one external parsing service.
type ServiceConfig struct {
	Service   ServiceKind `json:"service"`
	URL       string      `json:"url"`
	Enabled   bool        `json:"enabled"`
	Confirmed bool        `json:"confirmed"` // User explicitly confirmed non-loopback transfer.
	// Mode is "local" (or empty) or, for mineru and paddleocr,
	// ServiceModeCloud. In cloud mode URL is always the cloud origin
	// (CloudURL), the origin that is approved.
	Mode string `json:"mode,omitempty"`
	// Model is the cloud model: MinerU's model_version ("vlm", "pipeline") or
	// the AI Studio model name; empty means the default.
	Model string `json:"model,omitempty"`
	// PaddleOCR carries the request options of the paddleocr service (both modes).
	PaddleOCR PaddleOCROptions `json:"paddleocr,omitempty"`
}

// ServiceStatus captures the latest health/version state of one external service.
type ServiceStatus struct {
	Service    ServiceKind `json:"service"`
	URL        string      `json:"url"`
	Loopback   bool        `json:"loopback"`
	Confirmed  bool        `json:"confirmed"`
	Enabled    bool        `json:"enabled"`
	Mode       string      `json:"mode,omitempty"`
	Available  bool        `json:"available"`
	Version    string      `json:"version,omitempty"`
	Error      string      `json:"error,omitempty"`
	CheckedAt  int64       `json:"checked_at"`
	Generation uint64      `json:"generation"`
	// Capabilities is what the service delivers, from the last successful probe.
	Capabilities *model.ServiceCapabilities `json:"capabilities,omitempty"`
}

// StatusChangeCallback is invoked when a service's observed status changes,
// enabling callers to emit `services.status` events and re-queue `skipped` jobs
// when Available transitions from false to true (spec.md §8.1, §8.5, §12.2).
type StatusChangeCallback func(prev, curr ServiceStatus)

// ServiceProbe abstracts health and version checks for an external service.
type ServiceProbe interface {
	ProbeHealth(ctx context.Context, baseURL string, allowNonLoopback bool) (available bool, version string, err error)
}

// CloudURL returns the origin of the cloud mode of service, or "" when it has none.
func CloudURL(service ServiceKind) string {
	switch service {
	case ServiceMinerU:
		return DefaultMinerUCloudURL
	case ServicePaddleOCR:
		return DefaultPaddleOCRCloudURL
	}
	return ""
}

// DefaultServiceURL returns the default loopback endpoint for service.
func DefaultServiceURL(service ServiceKind) string {
	switch service {
	case ServiceGROBID:
		return DefaultGROBIDURL
	case ServiceDocling:
		return DefaultDoclingURL
	case ServiceMinerU:
		return DefaultMinerUURL
	case ServicePaddleOCR:
		return DefaultPaddleOCRURL
	default:
		return ""
	}
}

// IsLoopbackHost reports whether host (without port) is a loopback hostname or IP.
func IsLoopbackHost(host string) bool {
	return netutil.IsLoopbackHost(host)
}

// ValidateServiceURL validates rawURL (http/https with host) and rejects
// non-loopback endpoints unless allowNonLoopback is true.
func ValidateServiceURL(rawURL string, allowNonLoopback bool) (*url.URL, bool, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, false, fmt.Errorf("%w: empty URL", ErrInvalidServiceURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrInvalidServiceURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, false, fmt.Errorf("%w: unsupported scheme %q", ErrInvalidServiceURL, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return nil, false, fmt.Errorf("%w: missing host", ErrInvalidServiceURL)
	}
	loopback := IsLoopbackHost(host)
	if !loopback && !allowNonLoopback {
		return u, false, fmt.Errorf("%w: host %q is not loopback", ErrNonLoopbackUnconfirmed, host)
	}
	return u, loopback, nil
}

// newCheckedHTTPClient creates an *http.Client that blocks redirects to
// non-loopback hosts unless allowNonLoopback is true.
func newCheckedHTTPClient(timeout time.Duration, allowNonLoopback bool) *http.Client {
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if !allowNonLoopback && !IsLoopbackHost(req.URL.Hostname()) {
				return fmt.Errorf("%w: redirect to %q blocked", ErrNonLoopbackUnconfirmed, req.URL.Hostname())
			}
			if len(via) >= 10 {
				return errors.New("parse: stopped after 10 redirects")
			}
			return nil
		},
	}
}

// ServiceManagerOptions configures a ServiceManager.
type ServiceManagerOptions struct {
	PollInterval        time.Duration
	ProbeTimeout        time.Duration
	Authorizer          EndpointAuthorizer
	HTTPClient          HTTPDoer
	PrepareProbeContext func(ctx context.Context, service ServiceKind) context.Context
	Now                 func() time.Time
	// MinerUCloudToken returns the MinerU cloud API token. Nil or an empty
	// token means "not configured"; the cloud probe sends no request.
	MinerUCloudToken func(ctx context.Context) (string, error)
	// PaddleOCRCloudToken returns the AI Studio access token, like MinerUCloudToken.
	PaddleOCRCloudToken func(ctx context.Context) (string, error)
}

type managedService struct {
	config ServiceConfig
	status ServiceStatus
	probe  ServiceProbe
}

// ServiceManager manages external parser service configurations, non-loopback
// privacy confirmations, periodic health probes, and status-change notifications.
type ServiceManager struct {
	mu              sync.Mutex
	pollInterval    time.Duration
	probeTimeout    time.Duration
	authorizer      EndpointAuthorizer
	httpClient      HTTPDoer
	prepareProbeCtx func(ctx context.Context, service ServiceKind) context.Context
	now             func() time.Time
	cloudToken      func(ctx context.Context) (string, error)
	paddleToken     func(ctx context.Context) (string, error)

	services  map[ServiceKind]*managedService
	callbacks []StatusChangeCallback
	gen       uint64

	loopMu sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewServiceManager creates a ServiceManager pre-populated with disabled/default
// entries for GROBID, Docling, and MinerU.
func NewServiceManager(opts ServiceManagerOptions) *ServiceManager {
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	timeout := opts.ProbeTimeout
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	m := &ServiceManager{
		pollInterval:    poll,
		probeTimeout:    timeout,
		authorizer:      opts.Authorizer,
		httpClient:      opts.HTTPClient,
		prepareProbeCtx: opts.PrepareProbeContext,
		now:             nowFn,
		cloudToken:      opts.MinerUCloudToken,
		paddleToken:     opts.PaddleOCRCloudToken,
		services:        make(map[ServiceKind]*managedService),
	}

	m.registerDefaults()
	return m
}

func (m *ServiceManager) registerDefaults() {
	defaults := []struct {
		kind  ServiceKind
		url   string
		probe ServiceProbe
	}{
		{ServiceGROBID, DefaultGROBIDURL, &grobidProbe{manager: m}},
		{ServiceDocling, DefaultDoclingURL, &doclingProbe{manager: m}},
		{ServiceMinerU, DefaultMinerUURL, &mineruProbe{manager: m}},
		{ServicePaddleOCR, DefaultPaddleOCRURL, &paddleocrProbe{manager: m}},
	}
	for _, d := range defaults {
		m.services[d.kind] = &managedService{
			config: ServiceConfig{
				Service: d.kind,
				URL:     d.url,
				Enabled: false,
			},
			status: ServiceStatus{
				Service:  d.kind,
				URL:      d.url,
				Loopback: true,
			},
			probe: d.probe,
		}
	}
}

// RegisterProbe overrides the health probe implementation for a service (useful in tests).
func (m *ServiceManager) RegisterProbe(service ServiceKind, probe ServiceProbe) error {
	if probe == nil {
		return errors.New("parse: nil probe")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ms, ok := m.services[service]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownService, service)
	}
	ms.probe = probe
	return nil
}

// OnStatusChange registers a callback invoked whenever a service's status changes.
// Callbacks are always called without holding ServiceManager's internal mutex.
func (m *ServiceManager) OnStatusChange(cb StatusChangeCallback) {
	if cb == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callbacks = append(m.callbacks, cb)
}

// Configure validates and saves a service configuration. If the URL is non-loopback,
// it checks cfg.Confirmed and (when configured) EndpointAuthorizer.ConfirmNonLoopback
// before saving. Any Authorizer call happens outside the mutex.
func (m *ServiceManager) Configure(ctx context.Context, cfg ServiceConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	_, ok := m.services[cfg.Service]
	authorizer := m.authorizer
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownService, cfg.Service)
	}

	mode := normalizeServiceMode(cfg.Service, cfg.Mode)
	rawURL := strings.TrimSpace(cfg.URL)
	if mode == ServiceModeCloud {
		rawURL = CloudURL(cfg.Service)
	} else if rawURL == "" {
		rawURL = DefaultServiceURL(cfg.Service)
	}
	u, loopback, err := ValidateServiceURL(rawURL, true)
	if err != nil {
		return err
	}
	normalizedURL := strings.TrimRight(u.String(), "/")

	confirmed := loopback || cfg.Confirmed
	if !loopback && cfg.Enabled {
		if authorizer != nil {
			allowed, authErr := authorizer.ConfirmNonLoopback(ctx, cfg.Service, normalizedURL)
			if authErr != nil {
				return fmt.Errorf("confirm non-loopback %s: %w", cfg.Service, authErr)
			}
			confirmed = allowed
		}
		if !confirmed {
			return fmt.Errorf("%w: %s (%s)", ErrNonLoopbackUnconfirmed, cfg.Service, normalizedURL)
		}
	}

	var prev, curr ServiceStatus
	var cbs []StatusChangeCallback
	changed := false

	m.mu.Lock()
	ms := m.services[cfg.Service]
	prev = ms.status
	ms.config = ServiceConfig{
		Service:   cfg.Service,
		URL:       normalizedURL,
		Enabled:   cfg.Enabled,
		Confirmed: confirmed,
		Mode:      mode,
		Model:     strings.TrimSpace(cfg.Model),
		PaddleOCR: cfg.PaddleOCR,
	}
	next := ServiceStatus{
		Service:   cfg.Service,
		URL:       normalizedURL,
		Loopback:  loopback,
		Confirmed: confirmed,
		Enabled:   cfg.Enabled,
		Mode:      mode,
		CheckedAt: prev.CheckedAt,
	}
	if !cfg.Enabled {
		next.Available = false
		next.Version = ""
		next.Error = ""
	} else if prev.URL == normalizedURL && prev.Mode == mode {
		next.Available = prev.Available
		next.Version = prev.Version
		next.Error = prev.Error
	}
	if statusChanged(prev, next) {
		m.gen++
		next.Generation = m.gen
		changed = true
	} else {
		next.Generation = prev.Generation
	}
	ms.status = next
	curr = next
	if changed && len(m.callbacks) > 0 {
		cbs = append([]StatusChangeCallback(nil), m.callbacks...)
	}
	m.mu.Unlock()

	for _, cb := range cbs {
		cb(prev, curr)
	}
	return nil
}

// Config returns the saved configuration of service.
func (m *ServiceManager) Config(service ServiceKind) (ServiceConfig, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms, ok := m.services[service]
	if !ok {
		return ServiceConfig{}, false
	}
	return ms.config, true
}

// MinerUCloudToken returns the MinerU cloud API token, or ErrMinerUCloudAuth
// when none is stored.
func (m *ServiceManager) MinerUCloudToken(ctx context.Context) (string, error) {
	if m.cloudToken == nil {
		return "", ErrMinerUCloudAuth
	}
	tok, err := m.cloudToken(ctx)
	if err != nil || strings.TrimSpace(tok) == "" {
		return "", ErrMinerUCloudAuth
	}
	return strings.TrimSpace(tok), nil
}

// Probe immediately probes the specified service, updates its cached status,
// and triggers registered callbacks if the status changed.
func (m *ServiceManager) Probe(ctx context.Context, service ServiceKind) (ServiceStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	ms, ok := m.services[service]
	if !ok {
		m.mu.Unlock()
		return ServiceStatus{}, fmt.Errorf("%w: %q", ErrUnknownService, service)
	}
	cfg := ms.config
	probe := ms.probe
	authorizer := m.authorizer
	prepareProbeCtx := m.prepareProbeCtx
	m.mu.Unlock()

	nowMS := m.now().UnixMilli()
	_, loopback, urlErr := ValidateServiceURL(cfg.URL, true)

	var next ServiceStatus
	next.Service = service
	next.URL = cfg.URL
	next.Loopback = loopback
	next.Confirmed = loopback || cfg.Confirmed
	next.Enabled = cfg.Enabled
	next.Mode = cfg.Mode
	next.CheckedAt = nowMS

	var probeErr error
	switch {
	case !cfg.Enabled:
		next.Available = false
	case urlErr != nil:
		next.Available = false
		next.Error = urlErr.Error()
		probeErr = urlErr
	case !loopback && !cfg.Confirmed:
		next.Available = false
		next.Error = ErrNonLoopbackUnconfirmed.Error()
		probeErr = ErrNonLoopbackUnconfirmed
	default:
		if authorizer != nil {
			allowed, authErr := authorizer.AllowPaperToService(ctx, service, cfg.URL, false)
			if authErr != nil {
				next.Available = false
				next.Error = authErr.Error()
				probeErr = authErr
				break
			}
			if !allowed {
				next.Available = false
				if !loopback {
					next.Error = ErrNonLoopbackUnconfirmed.Error()
					probeErr = ErrNonLoopbackUnconfirmed
				} else {
					next.Error = ErrServiceUnavailable.Error()
					probeErr = ErrServiceUnavailable
				}
				break
			}
		}
		pctx, cancel := context.WithTimeout(ctx, m.probeTimeout)
		if prepareProbeCtx != nil {
			pctx = prepareProbeCtx(pctx, service)
		}
		var (
			avail bool
			ver   string
			err   error
			caps  *model.ServiceCapabilities
		)
		if cfg.Mode == ServiceModeCloud {
			avail, ver, err = m.probeCloud(pctx, service)
		} else {
			avail, ver, err = probe.ProbeHealth(pctx, cfg.URL, cfg.Confirmed)
		}
		if avail {
			caps = m.capabilities(service, cfg, probe, ver)
		}
		cancel()
		next.Available = avail
		next.Version = ver
		next.Capabilities = caps
		if err != nil {
			next.Error = err.Error()
			probeErr = err
		}
	}

	var prev ServiceStatus
	var cbs []StatusChangeCallback
	changed := false

	m.mu.Lock()
	ms = m.services[service]
	prev = ms.status
	// Only commit if config URL/enabled state wasn't concurrently replaced.
	if ms.config.URL == cfg.URL && ms.config.Enabled == cfg.Enabled && ms.config.Mode == cfg.Mode && ms.config.Model == cfg.Model {
		if statusChanged(prev, next) {
			m.gen++
			next.Generation = m.gen
			changed = true
		} else {
			next.Generation = prev.Generation
		}
		ms.status = next
		if changed && len(m.callbacks) > 0 {
			cbs = append([]StatusChangeCallback(nil), m.callbacks...)
		}
	} else {
		next = ms.status
	}
	m.mu.Unlock()

	for _, cb := range cbs {
		cb(prev, next)
	}
	return next, probeErr
}

// ProbeAll probes all registered services and returns their current statuses.
func (m *ServiceManager) ProbeAll(ctx context.Context) []ServiceStatus {
	kinds := serviceKinds
	out := make([]ServiceStatus, 0, len(kinds))
	for _, k := range kinds {
		st, _ := m.Probe(ctx, k)
		out = append(out, st)
	}
	return out
}

// Status returns the last known status of service.
func (m *ServiceManager) Status(service ServiceKind) (ServiceStatus, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms, ok := m.services[service]
	if !ok {
		return ServiceStatus{}, false
	}
	return ms.status, true
}

// Statuses returns snapshots of all registered services in deterministic order.
func (m *ServiceManager) Statuses() []ServiceStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	kinds := serviceKinds
	out := make([]ServiceStatus, 0, len(kinds))
	for _, k := range kinds {
		if ms, ok := m.services[k]; ok {
			out = append(out, ms.status)
		}
	}
	return out
}

// CheckSendAllowed verifies whether a PDF (possibly private) may be sent to service
// under current configuration and EndpointAuthorizer rules (spec.md §8.5, §13.3).
func (m *ServiceManager) CheckSendAllowed(ctx context.Context, service ServiceKind, paperPrivate bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	ms, ok := m.services[service]
	authorizer := m.authorizer
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrUnknownService, service)
	}
	cfg := ms.config
	m.mu.Unlock()

	if !cfg.Enabled {
		return fmt.Errorf("%w: %s is disabled", ErrServiceUnavailable, service)
	}
	_, loopback, err := ValidateServiceURL(cfg.URL, cfg.Confirmed)
	if err != nil {
		return err
	}
	if !loopback && paperPrivate {
		return fmt.Errorf("%w: %s (%s)", ErrPrivatePaperDisallowed, service, cfg.URL)
	}
	if authorizer != nil {
		allowed, authErr := authorizer.AllowPaperToService(ctx, service, cfg.URL, paperPrivate)
		if authErr != nil {
			return fmt.Errorf("privacy check for %s: %w", service, authErr)
		}
		if !allowed {
			if paperPrivate {
				return fmt.Errorf("%w: %s denied by privacy policy", ErrPrivatePaperDisallowed, service)
			}
			return fmt.Errorf("%w: %s denied by privacy policy", ErrNonLoopbackUnconfirmed, service)
		}
	}
	return nil
}

// Start begins periodic health polling until Stop is called or ctx is canceled.
// Calling Start while already running is a no-op.
func (m *ServiceManager) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.loopMu.Lock()
	defer m.loopMu.Unlock()
	if m.cancel != nil {
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.ProbeAll(loopCtx)
		ticker := time.NewTicker(m.pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				m.ProbeAll(loopCtx)
			}
		}
	}()
}

// Stop halts periodic health polling and waits for the background goroutine to exit.
func (m *ServiceManager) Stop() {
	m.loopMu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.loopMu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
}

func (m *ServiceManager) doer(timeout time.Duration, allowNonLoopback bool) HTTPDoer {
	if m.httpClient != nil {
		return m.httpClient
	}
	return newCheckedHTTPClient(timeout, allowNonLoopback)
}

// normalizeServiceMode returns ServiceModeCloud only for a service with a
// cloud mode and an explicit "cloud"; every other combination is local, stored as "".
func normalizeServiceMode(service ServiceKind, mode string) string {
	if CloudURL(service) != "" && strings.EqualFold(strings.TrimSpace(mode), ServiceModeCloud) {
		return ServiceModeCloud
	}
	return ""
}

// probeMinerUCloud reports whether the MinerU cloud can be used: a token is
// stored. It sends no request, so a probe never contacts mineru.net; a token
// the cloud rejects shows on the first parse.
func (m *ServiceManager) probeMinerUCloud(ctx context.Context) (bool, string, error) {
	if _, err := m.MinerUCloudToken(ctx); err != nil {
		return false, "", err
	}
	return true, "cloud", nil
}

// PaddleOCRCloudToken returns the AI Studio token, or ErrPaddleOCRCloudAuth
// when none is stored.
func (m *ServiceManager) PaddleOCRCloudToken(ctx context.Context) (string, error) {
	if m.paddleToken == nil {
		return "", ErrPaddleOCRCloudAuth
	}
	tok, err := m.paddleToken(ctx)
	if err != nil || strings.TrimSpace(tok) == "" {
		return "", ErrPaddleOCRCloudAuth
	}
	return strings.TrimSpace(tok), nil
}

// probeCloud reports whether the cloud of service can be used: a token is
// stored. It sends no request.
func (m *ServiceManager) probeCloud(ctx context.Context, service ServiceKind) (bool, string, error) {
	if service == ServicePaddleOCR {
		if _, err := m.PaddleOCRCloudToken(ctx); err != nil {
			return false, "", err
		}
		return true, "cloud", nil
	}
	return m.probeMinerUCloud(ctx)
}

// capabilities states what service delivers: the probe's own reading when it
// has one (the PaddleX pipeline), else the static knowledge of the engine.
func (m *ServiceManager) capabilities(service ServiceKind, cfg ServiceConfig, probe ServiceProbe, version string) *model.ServiceCapabilities {
	var caps model.ServiceCapabilities
	switch {
	case service == ServicePaddleOCR && cfg.Mode == ServiceModeCloud:
		caps = paddleCloudCapabilities(cfg.Model, cfg.PaddleOCR)
	case service == ServicePaddleOCR:
		var fields map[string]bool
		if pp, ok := probe.(*paddleocrProbe); ok {
			fields = pp.requestFields(cfg.URL)
		}
		caps = paddleCapabilities(version, fields, cfg.PaddleOCR)
	default:
		caps = StaticServiceCapabilities(service, cfg.Mode, version, cfg.PaddleOCR)
		if cfg.Mode == ServiceModeCloud {
			caps.Model = cfg.Model
		}
	}
	return &caps
}

func statusChanged(a, b ServiceStatus) bool {
	return a.URL != b.URL ||
		a.Mode != b.Mode ||
		a.Loopback != b.Loopback ||
		a.Confirmed != b.Confirmed ||
		a.Enabled != b.Enabled ||
		a.Available != b.Available ||
		a.Version != b.Version ||
		a.Error != b.Error ||
		!capsEqual(a.Capabilities, b.Capabilities)
}

type grobidProbe struct {
	manager *ServiceManager
}

func (p *grobidProbe) ProbeHealth(ctx context.Context, baseURL string, allowNonLoopback bool) (bool, string, error) {
	client := p.manager.doer(p.manager.probeTimeout, allowNonLoopback)
	adapter := NewGROBIDParser(GROBIDConfig{
		BaseURL:          baseURL,
		AllowNonLoopback: allowNonLoopback,
		HTTPClient:       client,
	})
	if err := adapter.CheckAlive(ctx); err != nil {
		return false, "", err
	}
	ver, err := adapter.Version(ctx)
	if err != nil {
		return true, "", nil
	}
	return true, ver, nil
}

type doclingProbe struct {
	manager *ServiceManager
}

func (p *doclingProbe) ProbeHealth(ctx context.Context, baseURL string, allowNonLoopback bool) (bool, string, error) {
	client := p.manager.doer(p.manager.probeTimeout, allowNonLoopback)
	adapter := NewDoclingParser(DoclingConfig{
		BaseURL:          baseURL,
		AllowNonLoopback: allowNonLoopback,
		HTTPClient:       client,
	})
	if err := adapter.CheckHealth(ctx); err != nil {
		return false, "", err
	}
	ver, err := adapter.Version(ctx)
	if err != nil {
		return true, "", nil
	}
	return true, ver, nil
}

type mineruProbe struct {
	manager *ServiceManager
}

func (p *mineruProbe) ProbeHealth(ctx context.Context, baseURL string, allowNonLoopback bool) (bool, string, error) {
	client := p.manager.doer(p.manager.probeTimeout, allowNonLoopback)
	adapter := NewMinerUParser(MinerUConfig{
		BaseURL:          baseURL,
		AllowNonLoopback: allowNonLoopback,
		HTTPClient:       client,
	})
	if err := adapter.CheckHealth(ctx); err != nil {
		return false, "", err
	}
	ver, err := adapter.Version(ctx)
	if err != nil {
		return true, "", nil
	}
	return true, ver, nil
}

// paddleocrProbe checks a PaddleX serving address. The one /openapi.json read
// of a probe yields both the pipeline (the version) and the request fields the
// capability statement needs, so the fields are kept per address until the
// manager has used them.
type paddleocrProbe struct {
	manager *ServiceManager
	mu      sync.Mutex
	fields  map[string]map[string]bool
}

func (p *paddleocrProbe) ProbeHealth(ctx context.Context, baseURL string, allowNonLoopback bool) (bool, string, error) {
	adapter := NewPaddleOCRParser(PaddleOCRConfig{
		BaseURL:          baseURL,
		AllowNonLoopback: allowNonLoopback,
		HTTPClient:       p.manager.doer(p.manager.probeTimeout, allowNonLoopback),
	})
	if err := adapter.CheckHealth(ctx); err != nil {
		return false, "", err
	}
	ver, fields, err := adapter.versionAndFields(ctx)
	if err != nil {
		return true, "", nil
	}
	p.mu.Lock()
	if p.fields == nil {
		p.fields = map[string]map[string]bool{}
	}
	p.fields[baseURL] = fields
	p.mu.Unlock()
	return true, ver, nil
}

// requestFields returns what the last probe of baseURL read (nil when unknown).
func (p *paddleocrProbe) requestFields(baseURL string) map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fields[baseURL]
}
