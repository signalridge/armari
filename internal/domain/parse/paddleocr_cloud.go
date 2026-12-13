package parse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
)

// Baidu AI Studio PaddleOCR async jobs API: submit a file, poll the job, read
// the result JSONL from a URL the job names. Each JSONL line is
// {"result":{"layoutParsingResults":[...]}} in the shape of a self-hosted
// service, so both end in ParsePaddleLayoutResults.
const (
	// DefaultPaddleOCRCloudURL is the origin of the AI Studio PaddleOCR API; it
	// is the origin the user approves for the parse purpose.
	DefaultPaddleOCRCloudURL = "https://paddleocr.aistudio-app.com"
	// PaddleOCRCloudJobsPath is the jobs endpoint below the origin.
	PaddleOCRCloudJobsPath = "/api/v2/ocr/jobs"
	// DefaultPaddleOCRCloudModel is the model used when none is configured.
	DefaultPaddleOCRCloudModel = "PaddleOCR-VL-1.5"

	// PaddleOCRCloudMaxFileBytes and PaddleOCRCloudMaxPages are the documented
	// per-job limits for an uploaded file.
	PaddleOCRCloudMaxFileBytes = 50 << 20
	PaddleOCRCloudMaxPages     = 1000

	// PaddleOCRCloudJobTimeout is how long one job (submit, poll, download) may
	// take; the scheduler's per-worker timeout must exceed it.
	PaddleOCRCloudJobTimeout = 30 * time.Minute

	defaultPaddleCloudPollFirst = 3 * time.Second
	defaultPaddleCloudPollMax   = 20 * time.Second
	defaultPaddleCloudMaxResult = 256 << 20
	paddleCloudMaxEnvelope      = 2 << 20
	paddleCloudRequestTimeout   = 120 * time.Second
	// paddleRateRetry is the pause after a request-rate limit (code 12002).
	paddleRateRetry = time.Minute
	// AI Studio error codes (https://ai.baidu.com/ai-doc/AISTUDIO/Mml7n69e7).
	paddleCodeDailyLimit = 12001
	paddleCodeRateLimit  = 12002
)

// ErrPaddleOCRCloudAuth means the AI Studio token is missing, invalid or expired.
var ErrPaddleOCRCloudAuth = errors.New("paddleocr cloud: token missing, invalid or expired")

// PaddleOCRCloudConfig configures the AI Studio backend of PaddleOCRParser.
type PaddleOCRCloudConfig struct {
	// APIBase is the origin plus jobs path; empty means the defaults.
	APIBase string
	// Token returns the access token for one job, so a changed token applies to the next job.
	Token func(ctx context.Context) (string, error)
	// Model is the AI Studio model name, e.g. "PaddleOCR-VL-1.5" or "PP-StructureV3".
	Model string
	// WithJobOrigin authorises a host the approved API named for this job (the
	// result URL); the privacy layer still audits the request.
	WithJobOrigin func(ctx context.Context, u *url.URL) context.Context
	// RecheckApproval runs right before the PDF leaves; an error stops the job
	// and is returned as is so the pipeline can skip it.
	RecheckApproval func(ctx context.Context) error
	// Resume, when set, keeps the job id after the upload so a retry polls the
	// same job instead of uploading the PDF (and spending quota) again.
	Resume CloudResumeStore

	JobTimeout     time.Duration
	PollInitial    time.Duration
	PollMax        time.Duration
	MaxResultBytes int64
	// DownloadRetryDelay is the first pause between result download attempts (doubles).
	DownloadRetryDelay time.Duration
}

type paddleOCRCloud struct {
	cfg    PaddleOCRCloudConfig
	client HTTPDoer
	base   *url.URL
	opts   PaddleOCROptions
}

func newPaddleOCRCloud(cfg PaddleOCRCloudConfig, client HTTPDoer, opts PaddleOCROptions) *paddleOCRCloud {
	if strings.TrimSpace(cfg.APIBase) == "" {
		cfg.APIBase = DefaultPaddleOCRCloudURL + PaddleOCRCloudJobsPath
	}
	cfg.APIBase = strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if strings.TrimSpace(cfg.Model) == "" {
		cfg.Model = DefaultPaddleOCRCloudModel
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = PaddleOCRCloudJobTimeout
	}
	if cfg.PollInitial <= 0 {
		cfg.PollInitial = defaultPaddleCloudPollFirst
	}
	if cfg.PollMax <= 0 {
		cfg.PollMax = defaultPaddleCloudPollMax
	}
	if cfg.DownloadRetryDelay <= 0 {
		cfg.DownloadRetryDelay = 3 * time.Second
	}
	if cfg.MaxResultBytes <= 0 {
		cfg.MaxResultBytes = defaultPaddleCloudMaxResult
	}
	base, _ := url.Parse(cfg.APIBase)
	return &paddleOCRCloud{cfg: cfg, client: client, base: base, opts: opts}
}

func (c *paddleOCRCloud) token(ctx context.Context) (string, error) {
	if c.cfg.Token == nil {
		return "", ErrPaddleOCRCloudAuth
	}
	tok, err := c.cfg.Token(ctx)
	if err != nil || strings.TrimSpace(tok) == "" {
		return "", ErrPaddleOCRCloudAuth
	}
	return strings.TrimSpace(tok), nil
}

type paddleCloudEnvelope struct {
	Code      int             `json:"code"`
	Msg       string          `json:"msg"`
	ErrorCode int             `json:"errorCode"`
	ErrorMsg  string          `json:"errorMsg"`
	Data      json.RawMessage `json:"data"`
}

type paddleCloudJob struct {
	JobID     string `json:"jobId"`
	State     string `json:"state"`
	ErrorMsg  string `json:"errorMsg"`
	ResultURL struct {
		JSONURL string `json:"jsonUrl"`
	} `json:"resultUrl"`
}

// parse submits pdfPath, waits for the job and returns the result JSONL.
// pages is the PDF's page count (0 when unknown).
func (c *paddleOCRCloud) parse(ctx context.Context, pdfPath string, pages int) ([]byte, error) {
	if c.base == nil || c.base.Host == "" || c.base.Scheme != "https" {
		return nil, fmt.Errorf("paddleocr cloud: API base %q must be an https URL", c.cfg.APIBase)
	}
	if c.client == nil {
		return nil, errors.New("paddleocr cloud: no privacy-checked HTTP client")
	}
	tok, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("paddleocr cloud: stat pdf: %w", err)
	}
	if st.Size() > PaddleOCRCloudMaxFileBytes {
		return nil, fmt.Errorf("%w: paddleocr cloud accepts files up to %d MB (this one is %d MB)", ErrParseRejected, PaddleOCRCloudMaxFileBytes>>20, st.Size()>>20)
	}
	if pages > PaddleOCRCloudMaxPages {
		return nil, fmt.Errorf("%w: paddleocr cloud accepts at most %d pages (this PDF has %d)", ErrParseRejected, PaddleOCRCloudMaxPages, pages)
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.JobTimeout)
	defer cancel()

	slot, err := newResumeSlot(c.cfg.Resume, "paddleocr-cloud:"+paddleConfigHash("cloud", c.cfg.Model, c.opts), tok, pdfPath)
	if err != nil {
		return nil, fmt.Errorf("paddleocr cloud: %w", err)
	}
	jobID := slot.load(ctx)
	resumed := jobID != ""
	var resultURL string
	for {
		if jobID == "" {
			if c.cfg.RecheckApproval != nil {
				if err := c.cfg.RecheckApproval(ctx); err != nil {
					return nil, err
				}
			}
			jobID, err = c.submit(ctx, tok, pdfPath)
			if err != nil {
				return nil, err
			}
			// From here the PDF is paid for: keep the id until the result is used.
			slot.save(ctx, jobID)
		}
		resultURL, err = c.wait(ctx, tok, jobID, resumed)
		if err != nil && resumed && isRemoteGone(err) {
			// The stored job expired: only now a new upload is the right call.
			slot.clear(ctx)
			jobID, resumed = "", false
			continue
		}
		break
	}
	if err != nil {
		return nil, slot.settle(ctx, err)
	}
	data, err := c.downloadWithRetry(ctx, resultURL)
	if err != nil {
		return nil, slot.settleDownload(ctx, "paddleocr", err)
	}
	slot.clear(ctx)
	return data, nil
}

// submit uploads the PDF once and returns the job id.
func (c *paddleOCRCloud) submit(ctx context.Context, tok, pdfPath string) (string, error) {
	pdf, err := os.ReadFile(pdfPath)
	if err != nil {
		return "", fmt.Errorf("paddleocr cloud: read pdf: %w", err)
	}
	payload, _ := json.Marshal(c.opts.requestFields(!strings.Contains(strings.ToLower(c.cfg.Model), "structure")))
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", c.cfg.Model)
	_ = mw.WriteField("optionalPayload", string(payload))
	// The real file name stays local; it often is the paper title.
	fw, err := mw.CreateFormFile("file", "paper.pdf")
	if err != nil {
		return "", fmt.Errorf("paddleocr cloud: build upload: %w", err)
	}
	_, _ = fw.Write(pdf)
	if err := mw.Close(); err != nil {
		return "", fmt.Errorf("paddleocr cloud: build upload: %w", err)
	}
	var job paddleCloudJob
	if err := c.callAPI(ctx, tok, http.MethodPost, "", &buf, mw.FormDataContentType(), "submit", &job); err != nil {
		return "", err
	}
	if job.JobID == "" {
		return "", errors.New("paddleocr cloud: submit: response has no jobId")
	}
	return job.JobID, nil
}

func (c *paddleOCRCloud) callAPI(ctx context.Context, tok, method, suffix string, body io.Reader, contentType, op string, out *paddleCloudJob) error {
	rctx, cancel := context.WithTimeout(ctx, paddleCloudRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, method, c.cfg.APIBase+suffix, body)
	if err != nil {
		return fmt.Errorf("paddleocr cloud: %s: build request: %w", op, err)
	}
	req.Header.Set("Authorization", "bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("paddleocr cloud: %s: %w", op, urlErrWithoutURL(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, paddleCloudMaxEnvelope))
	if err != nil {
		return fmt.Errorf("paddleocr cloud: %s: read response: %w", op, err)
	}
	var env paddleCloudEnvelope
	envErr := json.Unmarshal(raw, &env)
	msg := strings.TrimSpace(env.Msg + " " + env.ErrorMsg)
	code := env.ErrorCode
	if code == 0 {
		code = env.Code
	}
	switch {
	case code == paddleCodeDailyLimit:
		// The daily page quota is used up (HTTP 403 with this code): the token
		// is fine, and the quota comes back after the reset.
		ra := parseRetryAfterHeader(resp)
		if ra <= 0 {
			ra = paddleQuotaResetDelay(time.Now())
		}
		return &HTTPStatusError{Service: "paddleocr", Op: op, StatusCode: http.StatusTooManyRequests, RetryAfter: ra,
			Body: "paddleocr cloud daily page quota used up; will retry after it resets"}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w (HTTP %d)", ErrPaddleOCRCloudAuth, resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests || code == paddleCodeRateLimit:
		// A request-rate limit: a short pause, not an hour of nothing.
		ra := parseRetryAfterHeader(resp)
		if ra <= 0 {
			ra = paddleRateRetry
		}
		return &HTTPStatusError{Service: "paddleocr", Op: op, StatusCode: http.StatusTooManyRequests, RetryAfter: ra,
			Body: "paddleocr cloud request rate limit reached; will retry shortly"}
	case resp.StatusCode == http.StatusRequestEntityTooLarge, resp.StatusCode == http.StatusBadRequest,
		resp.StatusCode == http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: paddleocr cloud %s (HTTP %d): %s", ErrParseRejected, op, resp.StatusCode, clipMsg(msg))
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return newHTTPStatusError("paddleocr", op, resp, raw)
	}
	if envErr != nil {
		return fmt.Errorf("paddleocr cloud: %s: unexpected response: %w", op, envErr)
	}
	if env.ErrorCode != 0 || env.Code != 0 {
		return fmt.Errorf("%w: paddleocr cloud %s: code %d: %s", ErrParseRejected, op, code, clipMsg(msg))
	}
	if out != nil {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("paddleocr cloud: %s: decode data: %w", op, err)
		}
	}
	return nil
}

// paddleQuotaResetDelay is the time until the daily quota can be used again.
// AI Studio does not document the reset hour; midnight in China (UTC+8) plus a
// margin is the assumption, and never less than ten minutes.
func paddleQuotaResetDelay(now time.Time) time.Duration {
	cst := time.FixedZone("CST", 8*3600)
	n := now.In(cst)
	next := time.Date(n.Year(), n.Month(), n.Day()+1, 0, 5, 0, 0, cst)
	return max(next.Sub(n), 10*time.Minute)
}

func clipMsg(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

// wait polls the same job id until it is done. After the upload nothing but a
// refused token or a final failure ends the loop: a network blip or a 5xx keeps
// polling until the job deadline, because a new submit would upload again.
func (c *paddleOCRCloud) wait(ctx context.Context, tok, jobID string, resumed bool) (string, error) {
	delay := c.cfg.PollInitial
	var lastErr error
	for {
		var job paddleCloudJob
		err := c.callAPI(ctx, tok, http.MethodGet, "/"+url.PathEscape(jobID), nil, "", "poll", &job)
		if err != nil {
			if errors.Is(err, ErrPaddleOCRCloudAuth) || errors.Is(err, ErrParseRejected) ||
				errors.Is(err, privacy.ErrDenied) || (resumed && isRemoteGone(err)) {
				return "", err
			}
			lastErr = err
		} else {
			switch strings.ToLower(job.State) {
			case "done":
				if job.ResultURL.JSONURL == "" {
					return "", fmt.Errorf("%w: paddleocr cloud: job done but no result URL", ErrParseRejected)
				}
				return job.ResultURL.JSONURL, nil
			case "failed":
				m := strings.TrimSpace(job.ErrorMsg)
				if m == "" {
					m = "no reason given"
				}
				return "", fmt.Errorf("%w: paddleocr cloud could not parse the document: %s", ErrParseRejected, clipMsg(m))
			}
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				tail := ""
				if lastErr != nil {
					tail = fmt.Sprintf("; last poll error: %v", lastErr)
				}
				return "", fmt.Errorf("%w: paddleocr cloud: no result after %s (the PDF is not uploaded again; re-queue the paper to retry)%s",
					ErrParseRejected, c.cfg.JobTimeout, tail)
			}
			return "", ctx.Err()
		case <-t.C:
		}
		if delay = delay * 3 / 2; delay > c.cfg.PollMax {
			delay = c.cfg.PollMax
		}
	}
}

// paddleDownloadAttempts is how often the result of a finished job is fetched
// before giving up. Fetching again costs no upload and no quota.
const paddleDownloadAttempts = 3

// errPaddleDownloadRefused marks a download that is refused for good (a URL the
// privacy layer or the https rule rejects, a result over the size cap).
var errPaddleDownloadRefused = errors.New("paddleocr cloud: result download refused")

// downloadWithRetry fetches the result, retrying a transport error or a
// 5xx/429 from the storage host with a growing pause inside the job deadline.
func (c *paddleOCRCloud) downloadWithRetry(ctx context.Context, rawURL string) ([]byte, error) {
	delay := c.cfg.DownloadRetryDelay
	var err error
	for attempt := 1; ; attempt++ {
		var data []byte
		data, err = c.download(ctx, rawURL)
		if err == nil {
			return data, nil
		}
		var he *HTTPStatusError
		transient := !errors.Is(err, errPaddleDownloadRefused) &&
			!errors.Is(err, privacy.ErrDenied) &&
			(!errors.As(err, &he) || he.StatusCode >= 500 || he.StatusCode == http.StatusTooManyRequests || he.StatusCode == http.StatusRequestTimeout)
		if !transient || attempt >= paddleDownloadAttempts || ctx.Err() != nil {
			return nil, err
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
		delay *= 2
	}
}

// download fetches the result JSONL. The URL is storage the job named: it must
// be https, is authorised through the privacy layer, and carries no token.
func (c *paddleOCRCloud) download(ctx context.Context, rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: bad URL from the service", errPaddleDownloadRefused)
	}
	if u.Scheme != "https" || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: non-https result URL (%s)", errPaddleDownloadRefused, u.Scheme)
	}
	hctx := ctx
	if !strings.EqualFold(u.Host, c.base.Host) {
		if c.cfg.WithJobOrigin == nil {
			return nil, fmt.Errorf("%w: no way to authorize host %q", errPaddleDownloadRefused, u.Hostname())
		}
		hctx = c.cfg.WithJobOrigin(ctx, u)
	}
	req, err := http.NewRequestWithContext(hctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("paddleocr cloud: download: build request: %w", err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("paddleocr cloud: download: %w", urlErrWithoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
		return nil, newHTTPStatusError("paddleocr", "download", resp, storageErrorBody(body))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxResultBytes+1))
	if err != nil {
		return nil, fmt.Errorf("paddleocr cloud: download: %w", urlErrWithoutURL(err))
	}
	if int64(len(data)) > c.cfg.MaxResultBytes {
		return nil, fmt.Errorf("%w: result exceeds %d MB", errPaddleDownloadRefused, c.cfg.MaxResultBytes>>20)
	}
	return data, nil
}
