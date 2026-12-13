package testkit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/platform/netutil"
)

// RecordEnv, when set to "1" outside CI, switches Replayer to record mode:
// unmatched requests go to the real network and are saved (redacted) into the
// cassette. It also disables the default no-network guard. Never set it in
// make check or CI; a CI environment variable always wins and keeps replay.
const RecordEnv = "ARMARI_RECORD"

func recordMode() bool {
	return os.Getenv(RecordEnv) == "1" && os.Getenv("CI") == ""
}

// Interaction is one recorded HTTP exchange. URL and bodies are stored after
// redaction. Body may instead be loaded from BodyFile (relative to the
// cassette's directory) so cassettes can point at existing fixtures.
type Interaction struct {
	Method            string      `json:"method"`
	URL               string      `json:"url"`
	RequestBodySHA256 string      `json:"request_body_sha256,omitempty"`
	Status            int         `json:"status"`
	Header            http.Header `json:"header,omitempty"`
	Body              string      `json:"body,omitempty"`
	BodyFile          string      `json:"body_file,omitempty"`
}

type cassette struct {
	Interactions []Interaction `json:"interactions"`
}

// Redactor edits an interaction in place before it is stored or matched.
type Redactor func(*Interaction)

// Replayer is an http.RoundTripper that serves recorded responses from a
// cassette file. A request matches on method, URL (query sorted, secret
// parameters masked) and the hash of the redacted request body. Recorded
// interactions may be served any number of times.
type Replayer struct {
	tb     testing.TB
	path   string
	redact []Redactor
	real   http.RoundTripper
	record bool

	mu    sync.Mutex
	items map[string]Interaction
	order []Interaction
	hits  atomic.Int32
}

// ReplayOption configures NewReplayer.
type ReplayOption func(*Replayer)

// WithRedactor adds a redaction hook that runs after the built-in redaction.
func WithRedactor(f Redactor) ReplayOption {
	return func(r *Replayer) { r.redact = append(r.redact, f) }
}

// NewReplayer loads the cassette at path (JSON, see Interaction). A missing
// file is an error in replay mode and an empty cassette in record mode.
func NewReplayer(tb testing.TB, path string, opts ...ReplayOption) *Replayer {
	tb.Helper()
	r := &Replayer{tb: tb, path: path, record: recordMode(), items: map[string]Interaction{}, real: realTransport}
	for _, o := range opts {
		o(r)
	}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		var c cassette
		if err := json.Unmarshal(raw, &c); err != nil {
			tb.Fatalf("testkit.Replayer: parse %s: %v", path, err)
		}
		for _, it := range c.Interactions {
			r.order = append(r.order, it)
			norm := it
			r.applyRedaction(&norm)
			r.items[matchKey(norm.Method, norm.URL, norm.RequestBodySHA256)] = it
		}
	case errors.Is(err, os.ErrNotExist) && r.record:
	default:
		tb.Fatalf("testkit.Replayer: read cassette: %v", err)
	}
	return r
}

// Client returns an *http.Client that uses r.
func (r *Replayer) Client() *http.Client { return &http.Client{Transport: r} }

// Hits returns how many requests r has served.
func (r *Replayer) Hits() int { return int(r.hits.Load()) }

// RoundTrip implements http.RoundTripper.
func (r *Replayer) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, fmt.Errorf("testkit.Replayer: read request body: %w", err)
		}
		_ = req.Body.Close()
	}
	probe := Interaction{Method: req.Method, URL: req.URL.String()}
	if len(body) > 0 {
		probe.RequestBodySHA256 = hashBody(r.redactText(string(body)))
	}
	r.applyRedaction(&probe)
	key := matchKey(probe.Method, probe.URL, probe.RequestBodySHA256)

	r.mu.Lock()
	it, ok := r.items[key]
	r.mu.Unlock()
	if ok {
		r.hits.Add(1)
		return r.respond(req, it)
	}
	if !r.record {
		err := fmt.Errorf("testkit.Replayer: no recorded interaction for %s %s (body sha256 %q) in %s; re-record with %s=1",
			probe.Method, probe.URL, probe.RequestBodySHA256, r.path, RecordEnv)
		// Callers often swallow transport errors; make the miss visible in -v / failure output.
		r.tb.Log(err)
		return nil, err
	}

	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	resp, err := r.real.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("testkit.Replayer: read response: %w", err)
	}
	if !utf8.Valid(data) {
		return nil, errors.New("testkit.Replayer: binary response bodies are not supported")
	}
	probe.Status = resp.StatusCode
	probe.Header = resp.Header.Clone()
	probe.Body = string(data)
	r.applyRedaction(&probe)
	if err := r.save(key, probe); err != nil {
		return nil, err
	}
	r.hits.Add(1)
	return r.respond(req, probe)
}

func (r *Replayer) save(key string, it Interaction) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[key] = it
	r.order = append(r.order, it)
	raw, err := json.MarshalIndent(cassette{Interactions: r.order}, "", "  ")
	if err != nil {
		return fmt.Errorf("testkit.Replayer: encode cassette: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return fmt.Errorf("testkit.Replayer: mkdir: %w", err)
	}
	return os.WriteFile(r.path, append(raw, '\n'), 0o644)
}

func (r *Replayer) respond(req *http.Request, it Interaction) (*http.Response, error) {
	body := it.Body
	if it.BodyFile != "" {
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(r.path), filepath.FromSlash(it.BodyFile)))
		if err != nil {
			return nil, fmt.Errorf("testkit.Replayer: body_file: %w", err)
		}
		body = string(raw)
	}
	status := it.Status
	if status == 0 {
		status = http.StatusOK
	}
	h := it.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        h,
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

var (
	secretParams  = map[string]bool{"api_key": true, "apikey": true, "key": true, "token": true, "access_token": true, "mailto": true, "email": true}
	secretHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie", "X-Api-Key"}
	emailRE       = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+`)
	bearerRE      = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	skRE          = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`)
)

// redactText masks emails, bearer/basic credentials and sk- style API keys.
func (r *Replayer) redactText(s string) string {
	s = bearerRE.ReplaceAllString(s, "$1 REDACTED")
	s = skRE.ReplaceAllString(s, "sk-REDACTED")
	return emailRE.ReplaceAllString(s, "redacted@example.invalid")
}

func (r *Replayer) applyRedaction(it *Interaction) {
	if u, err := url.Parse(it.URL); err == nil {
		q := u.Query()
		for k := range q {
			if secretParams[strings.ToLower(k)] {
				q.Set(k, "REDACTED")
			}
		}
		u.RawQuery = q.Encode() // sorted by key
		u.User = nil
		it.URL = u.String()
	}
	for _, h := range secretHeaders {
		it.Header.Del(h)
	}
	it.Body = r.redactText(it.Body)
	for _, f := range r.redact {
		f(it)
	}
}

func matchKey(method, rawURL, bodySHA string) string {
	return method + " " + rawURL + " " + bodySHA
}

func hashBody(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// realTransport is the process transport as it was before the no-network
// guard replaced http.DefaultTransport; record mode uses it.
var realTransport = http.DefaultTransport

// init installs the default no-network guard: any test binary that imports
// testkit can only dial loopback addresses through http.DefaultTransport (and
// transports cloned from it). Real calls need Replayer in record mode.
// The replacement stays an *http.Transport so code that clones it keeps working.
func init() {
	if recordMode() {
		return
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return
	}
	guard := base.Clone()
	dial := guard.DialContext
	guard.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		if !netutil.IsLoopbackHost(host) {
			return nil, fmt.Errorf("testkit: outbound network dial to %q blocked in tests; use testkit.NewReplayer or an httptest server", addr)
		}
		if dial == nil {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		return dial(ctx, network, addr)
	}
	http.DefaultTransport = guard
}
