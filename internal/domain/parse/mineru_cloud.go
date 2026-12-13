package parse

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
)

// MinerU cloud (mineru.net "Precision Extract API", v4).
const (
	// DefaultMinerUCloudURL is the origin of the MinerU cloud. It is the URL a
	// cloud-mode mineru service is configured with, and so the origin the user
	// approves for the parse purpose (spec.md §8.5, §13.3).
	DefaultMinerUCloudURL = "https://mineru.net"
	// MinerUCloudAPIPath is the path of the v4 API below DefaultMinerUCloudURL.
	MinerUCloudAPIPath = "/api/v4"
	// DefaultMinerUCloudModel is the model_version used when none is configured.
	DefaultMinerUCloudModel = "vlm"

	// MinerUCloudMaxFileBytes and MinerUCloudMaxPages are the per-file limits of the API.
	MinerUCloudMaxFileBytes = 200 << 20
	MinerUCloudMaxPages     = 200

	// MinerUCloudJobTimeout is how long one cloud job (create, upload, poll,
	// download) may take. The scheduler's per-worker timeout must exceed it.
	MinerUCloudJobTimeout = 20 * time.Minute

	defaultMinerUCloudJobTimeout = MinerUCloudJobTimeout
	defaultMinerUCloudPollFirst  = 2 * time.Second
	defaultMinerUCloudPollMax    = 15 * time.Second
	// The archive is streamed to a temp file, never held in memory, and only
	// one bounded entry is read from it. A 200 page scan can carry more than
	// 256 MB of page images, so the disk cap is generous; exceeding it is a
	// permanent rejection, not a retry.
	defaultMinerUCloudMaxZip   = 1 << 30
	defaultMinerUCloudMaxEntry = 128 << 20
	minerUCloudMaxEnvelope     = 4 << 20
	minerUCloudMaxZipEntries   = 10000
	minerUCloudRequestTimeout  = 60 * time.Second
)

var (
	// ErrMinerUCloudAuth means the MinerU cloud token is missing, invalid or expired.
	// The user has to supply a new token; retrying cannot help.
	ErrMinerUCloudAuth = errors.New("mineru cloud: token missing, invalid or expired")
	// ErrParseRejected marks a document that the service refuses for good (too
	// large, too many pages, failed to parse); retrying would only spend quota.
	ErrParseRejected = errors.New("parse: service rejected the document")
)

// MinerUCloudConfig configures the MinerU cloud backend of MinerUParser.
type MinerUCloudConfig struct {
	// APIBase is the v4 API base URL. Empty means DefaultMinerUCloudURL + MinerUCloudAPIPath.
	APIBase string
	// Token returns the API token for one job. It is called per parse so a token
	// changed in settings applies to the next job.
	Token func(ctx context.Context) (string, error)
	// ModelVersion is "vlm" (default), "pipeline" or "MinerU-HTML".
	ModelVersion string
	// WithJobOrigin returns ctx extended so the privacy layer lets requests reach
	// u, a host the approved API named for this job (the presigned upload and
	// the result download). Without it such hosts are refused.
	WithJobOrigin func(ctx context.Context, u *url.URL) context.Context
	// RecheckApproval, when set, runs right before the PDF is uploaded and
	// returns an error when the user's approval no longer holds (revoked or
	// the paper made private since the job started). The batch is created
	// before the upload, and a revoke in between must stop the PDF from
	// leaving. Its error is returned as is (not as a rejection of the
	// document), so the pipeline can skip the job.
	RecheckApproval func(ctx context.Context) error
	// Resume, when set, keeps the batch id after the upload so a retry polls the
	// same batch instead of uploading the PDF (and paying) again.
	Resume CloudResumeStore

	JobTimeout    time.Duration
	PollInitial   time.Duration
	PollMax       time.Duration
	MaxZipBytes   int64
	MaxEntryBytes int64
}

type minerUCloud struct {
	cfg    MinerUCloudConfig
	client HTTPDoer
	base   *url.URL
}

func newMinerUCloud(cfg MinerUCloudConfig, client HTTPDoer) *minerUCloud {
	if strings.TrimSpace(cfg.APIBase) == "" {
		cfg.APIBase = DefaultMinerUCloudURL + MinerUCloudAPIPath
	}
	cfg.APIBase = strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if strings.TrimSpace(cfg.ModelVersion) == "" {
		cfg.ModelVersion = DefaultMinerUCloudModel
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = defaultMinerUCloudJobTimeout
	}
	if cfg.PollInitial <= 0 {
		cfg.PollInitial = defaultMinerUCloudPollFirst
	}
	if cfg.PollMax <= 0 {
		cfg.PollMax = defaultMinerUCloudPollMax
	}
	if cfg.MaxZipBytes <= 0 {
		cfg.MaxZipBytes = defaultMinerUCloudMaxZip
	}
	if cfg.MaxEntryBytes <= 0 {
		cfg.MaxEntryBytes = defaultMinerUCloudMaxEntry
	}
	base, _ := url.Parse(cfg.APIBase)
	return &minerUCloud{cfg: cfg, client: client, base: base}
}

// minerUCloudEnvelope is the JSON envelope of every v4 response. code is 0 on
// success; it is a number for most errors and a string for auth errors ("A0202").
type minerUCloudEnvelope struct {
	Code    json.RawMessage `json:"code"`
	Msg     string          `json:"msg"`
	TraceID string          `json:"trace_id"`
	Data    json.RawMessage `json:"data"`
}

func (e minerUCloudEnvelope) codeString() string {
	s := strings.TrimSpace(string(e.Code))
	return strings.Trim(s, `"`)
}

type minerUCloudBatchData struct {
	BatchID  string   `json:"batch_id"`
	FileURLs []string `json:"file_urls"`
}

type minerUCloudResultData struct {
	BatchID       string `json:"batch_id"`
	ExtractResult []struct {
		FileName   string `json:"file_name"`
		DataID     string `json:"data_id"`
		State      string `json:"state"`
		ErrMsg     string `json:"err_msg"`
		FullZipURL string `json:"full_zip_url"`
	} `json:"extract_result"`
}

// parse uploads pdfPath to the MinerU cloud, waits for the result and returns
// the layout.json (middle.json) of the result archive, or its content_list.json
// when the archive has no layout.json. pages is the page count read from the
// PDF itself (0 when unknown).
func (c *minerUCloud) parse(ctx context.Context, pdfPath string, pages int) ([]byte, error) {
	if c.base == nil || c.base.Host == "" || c.base.Scheme != "https" {
		return nil, fmt.Errorf("mineru cloud: API base %q must be an https URL", c.cfg.APIBase)
	}
	if c.client == nil {
		return nil, errors.New("mineru cloud: no privacy-checked HTTP client")
	}
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("mineru cloud: stat pdf: %w", err)
	}
	// Refuse before anything leaves the machine.
	if st.Size() > MinerUCloudMaxFileBytes {
		return nil, fmt.Errorf("%w: mineru cloud accepts files up to 200 MB (this one is %d MB)", ErrParseRejected, st.Size()>>20)
	}
	if pages > MinerUCloudMaxPages {
		return nil, fmt.Errorf("%w: mineru cloud accepts at most %d pages (this PDF has %d)", ErrParseRejected, MinerUCloudMaxPages, pages)
	}

	ctx, cancel := context.WithTimeout(ctx, c.cfg.JobTimeout)
	defer cancel()

	slot, err := newResumeSlot(c.cfg.Resume, "mineru-cloud:"+c.cfg.ModelVersion, token, pdfPath)
	if err != nil {
		return nil, fmt.Errorf("mineru cloud: %w", err)
	}
	batchID := slot.load(ctx)
	resumed := batchID != ""
	var zipURL string
	for {
		if batchID == "" {
			var uploadURL string
			batchID, uploadURL, err = c.createBatch(ctx, token)
			if err != nil {
				return nil, err
			}
			if c.cfg.RecheckApproval != nil {
				if err := c.cfg.RecheckApproval(ctx); err != nil {
					return nil, err
				}
			}
			if err := c.upload(ctx, uploadURL, pdfPath, st.Size()); err != nil {
				return nil, err
			}
			// From here the PDF is paid for: keep the id until the result is used.
			slot.save(ctx, batchID)
		}
		zipURL, err = c.waitForResult(ctx, token, batchID, resumed)
		if err != nil && resumed && isRemoteGone(err) {
			// The stored batch expired: only now a new upload is the right call.
			slot.clear(ctx)
			batchID, resumed = "", false
			continue
		}
		break
	}
	if err != nil {
		return nil, slot.settle(ctx, err)
	}
	data, err := c.downloadLayout(ctx, zipURL)
	if err != nil {
		return nil, slot.settleDownload(ctx, "mineru", err)
	}
	slot.clear(ctx)
	return data, nil
}

func (c *minerUCloud) token(ctx context.Context) (string, error) {
	if c.cfg.Token == nil {
		return "", ErrMinerUCloudAuth
	}
	tok, err := c.cfg.Token(ctx)
	if err != nil || strings.TrimSpace(tok) == "" {
		return "", ErrMinerUCloudAuth
	}
	return strings.TrimSpace(tok), nil
}

func (c *minerUCloud) createBatch(ctx context.Context, token string) (batchID, uploadURL string, err error) {
	body, _ := json.Marshal(map[string]any{
		// The real file name stays on this machine; it often is the paper title.
		"files":          []map[string]any{{"name": "paper.pdf", "data_id": "armari"}},
		"model_version":  c.cfg.ModelVersion,
		"enable_formula": true,
		"enable_table":   true,
	})
	var data minerUCloudBatchData
	if err := c.callAPI(ctx, token, http.MethodPost, "/file-urls/batch", body, "create batch", &data); err != nil {
		return "", "", err
	}
	if data.BatchID == "" || len(data.FileURLs) == 0 || data.FileURLs[0] == "" {
		return "", "", errors.New("mineru cloud: create batch: response has no batch_id or upload URL")
	}
	return data.BatchID, data.FileURLs[0], nil
}

// callAPI sends an authenticated request to the API origin and decodes
// data of the success envelope into out.
func (c *minerUCloud) callAPI(ctx context.Context, token, method, apiPath string, body []byte, op string, out any) error {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	rctx, cancel := context.WithTimeout(ctx, minerUCloudRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, method, c.cfg.APIBase+apiPath, rdr)
	if err != nil {
		return fmt.Errorf("mineru cloud: %s: build request: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("mineru cloud: %s: %w", op, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, minerUCloudMaxEnvelope))
	if err != nil {
		return fmt.Errorf("mineru cloud: %s: read response: %w", op, err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w (HTTP %d)", ErrMinerUCloudAuth, resp.StatusCode)
	}
	var env minerUCloudEnvelope
	envErr := json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if envErr == nil && env.codeString() != "" {
			if err := c.codeError(op, env, resp); err != nil {
				return err
			}
		}
		return newHTTPStatusError("mineru", op, resp, raw)
	}
	if envErr != nil {
		return fmt.Errorf("mineru cloud: %s: unexpected response: %w", op, envErr)
	}
	if code := env.codeString(); code != "0" {
		return c.codeError(op, env, resp)
	}
	if out != nil {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("mineru cloud: %s: decode data: %w", op, err)
		}
	}
	return nil
}

// codeError maps a non-zero API code to an error the pipeline can act on.
func (c *minerUCloud) codeError(op string, env minerUCloudEnvelope, resp *http.Response) error {
	code := env.codeString()
	detail := strings.TrimSpace(env.Msg)
	switch code {
	case "A0202", "A0211":
		return fmt.Errorf("%w (code %s)", ErrMinerUCloudAuth, code)
	case "-60012":
		// Task not found: the batch id is unknown (expired).
		return fmt.Errorf("%w: mineru cloud %s: code %s: %s", errRemoteGone, op, code, detail)
	case "-60018", "-60019":
		// Daily quota used up: transient, the next day's quota allows it.
		return &HTTPStatusError{
			Service: "mineru", Op: op, StatusCode: http.StatusTooManyRequests,
			RetryAfter: time.Hour, Body: "mineru cloud daily quota reached (code " + code + "); will retry later",
		}
	case "-60009", "-60007", "-10001":
		// Queue full, model unavailable, service error: transient.
		return &HTTPStatusError{
			Service: "mineru", Op: op, StatusCode: http.StatusServiceUnavailable,
			RetryAfter: parseRetryAfterHeader(resp), Body: fmt.Sprintf("mineru cloud busy (code %s): %s", code, detail),
		}
	// -60010 ("parse failed, try again later") is deliberately permanent: a retry
	// uploads the PDF again and may spend the daily page quota again, so the user
	// re-queues the paper by hand instead.
	case "-60005", "-60006", "-60004", "-60002", "-60010", "-60015", "-60016", "-60017", "-60020", "-60021":
		return fmt.Errorf("%w: mineru cloud %s: code %s: %s", ErrParseRejected, op, code, detail)
	}
	return fmt.Errorf("mineru cloud: %s: code %s: %s (trace %s)", op, code, detail, env.TraceID)
}

// hopContext lets requests reach u when it is not the API origin: u was named
// by the approved API for this job, and the privacy layer still audits it.
func (c *minerUCloud) hopContext(ctx context.Context, u *url.URL) (context.Context, error) {
	if u.Scheme != "https" || u.Hostname() == "" {
		return ctx, fmt.Errorf("mineru cloud: refusing non-https URL from the service (%s)", u.Scheme)
	}
	if strings.EqualFold(u.Host, c.base.Host) {
		return ctx, nil
	}
	if c.cfg.WithJobOrigin == nil {
		return ctx, fmt.Errorf("mineru cloud: no way to authorize host %q", u.Hostname())
	}
	return c.cfg.WithJobOrigin(ctx, u), nil
}

// upload PUTs the PDF to the presigned URL. It sends no token and no extra
// headers: the URL carries its own signature.
func (c *minerUCloud) upload(ctx context.Context, rawURL, pdfPath string, size int64) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return errors.New("mineru cloud: upload: bad URL from the service")
	}
	hctx, err := c.hopContext(ctx, u)
	if err != nil {
		return err
	}
	f, err := os.Open(pdfPath)
	if err != nil {
		return fmt.Errorf("mineru cloud: open pdf: %w", err)
	}
	defer f.Close()
	req, err := http.NewRequestWithContext(hctx, http.MethodPut, u.String(), f)
	if err != nil {
		return fmt.Errorf("mineru cloud: upload: build request: %w", err)
	}
	req.ContentLength = size
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("mineru cloud: upload: %w", urlErrWithoutURL(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newHTTPStatusError("mineru", "upload", resp, storageErrorBody(body))
	}
	return nil
}

var storageErrorCode = regexp.MustCompile(`<Code>([A-Za-z0-9_.-]{1,64})</Code>`)

// storageErrorBody reduces an object-storage error body to its error code. The
// XML otherwise echoes the access key id, the signature and the string that
// was signed, which belong to the presigned URL and must not reach job errors.
func storageErrorBody(body []byte) []byte {
	if m := storageErrorCode.FindSubmatch(body); m != nil {
		return []byte("storage error " + string(m[1]))
	}
	return nil
}

// urlErrWithoutURL drops the request URL (a signed upload or download link)
// from a transport error so it does not reach logs or job errors.
func urlErrWithoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

func (c *minerUCloud) waitForResult(ctx context.Context, token, batchID string, resumed bool) (string, error) {
	delay := c.cfg.PollInitial
	var lastErr error
	for {
		var data minerUCloudResultData
		if err := c.callAPI(ctx, token, http.MethodGet, "/extract-results/batch/"+url.PathEscape(batchID), nil, "poll", &data); err != nil {
			// The PDF is uploaded and the quota spent: a network blip, a 5xx or a
			// busy answer must not end the job. Keep the same batch_id and poll
			// again until the job deadline. Only a refused token or a final
			// rejection stops the loop.
			if errors.Is(err, ErrMinerUCloudAuth) || errors.Is(err, ErrParseRejected) ||
				errors.Is(err, privacy.ErrDenied) || (resumed && isRemoteGone(err)) {
				return "", err
			}
			lastErr = err
		} else if len(data.ExtractResult) > 0 {
			r := data.ExtractResult[0]
			switch r.State {
			case "done":
				if r.FullZipURL == "" {
					return "", fmt.Errorf("%w: mineru cloud: task done but no full_zip_url", ErrParseRejected)
				}
				return r.FullZipURL, nil
			case "failed":
				msg := strings.TrimSpace(r.ErrMsg)
				if msg == "" {
					msg = "no reason given"
				}
				return "", fmt.Errorf("%w: mineru cloud could not parse the document: %s", ErrParseRejected, msg)
			}
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				// Final, like a failed job: a retry would upload the PDF again.
				tail := ""
				if lastErr != nil {
					tail = fmt.Sprintf("; last poll error: %v", lastErr)
				}
				return "", fmt.Errorf("%w: mineru cloud: no result after %s (the PDF is not uploaded again; re-queue the paper to retry)%s",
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

// downloadLayout fetches the result archive from the CDN URL the API returned
// and extracts the layout from it. The archive is streamed to a temp file.
func (c *minerUCloud) downloadLayout(ctx context.Context, rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("mineru cloud: download: bad URL from the service")
	}
	hctx, err := c.hopContext(ctx, u)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(hctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("mineru cloud: download: build request: %w", err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mineru cloud: download: %w", urlErrWithoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
		return nil, newHTTPStatusError("mineru", "download", resp, storageErrorBody(body))
	}
	tmp, err := os.CreateTemp("", "armari-mineru-*.zip")
	if err != nil {
		return nil, fmt.Errorf("mineru cloud: temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, c.cfg.MaxZipBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("mineru cloud: download: %w", urlErrWithoutURL(err))
	}
	if n > c.cfg.MaxZipBytes {
		return nil, fmt.Errorf("mineru cloud: result archive exceeds %d MB", c.cfg.MaxZipBytes>>20)
	}
	return extractMinerUCloudLayout(tmp.Name(), c.cfg.MaxEntryBytes)
}

// extractMinerUCloudLayout reads the middle json out of a MinerU result
// archive: layout.json (cloud API v4), else middle_json.json (4.x), else
// *content_list.json. It never writes archive entries to disk: only the wanted
// entry is read, into memory and under maxEntry bytes. An entry whose name
// could escape a directory is skipped, never opened and never selected; it
// does not invalidate the rest of the archive, which was paid for.
func extractMinerUCloudLayout(zipPath string, maxEntry int64) ([]byte, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("mineru: open result archive: %w", err)
	}
	defer zr.Close()
	if len(zr.File) > minerUCloudMaxZipEntries {
		return nil, fmt.Errorf("mineru: result archive has too many entries (%d)", len(zr.File))
	}
	var (
		pick    *zip.File
		pickRnk int
		skipped int
		split   bool
	)
	for _, f := range zr.File {
		if !safeZipEntryName(f.Name) {
			skipped++
			continue
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Name == "pagination/plan.json" {
			split = true
		}
		rank := minerUResultEntryRank(path.Base(f.Name))
		if rank == 0 {
			continue
		}
		if pick == nil || rank < pickRnk || (rank == pickRnk && len(f.Name) < len(pick.Name)) {
			pick, pickRnk = f, rank
		}
	}
	if split {
		// 4.x split overly long pages first: page_idx then counts the pages of a
		// derived PDF, not of the file armari holds.
		return nil, errors.New("mineru: the server split long pages (pagination/plan.json), so page numbers would not match the PDF; set MINERU_LONG_PAGE_PAGINATION=off on the server")
	}
	if pick == nil {
		tail := ""
		if skipped > 0 {
			tail = fmt.Sprintf(" (%d unsafe entry names were skipped)", skipped)
		}
		return nil, errors.New("mineru: result archive has neither layout.json / middle_json.json nor content_list.json" + tail)
	}
	if pick.UncompressedSize64 > uint64(maxEntry) {
		return nil, fmt.Errorf("mineru: %s is larger than %d MB", path.Base(pick.Name), maxEntry>>20)
	}
	rc, err := pick.Open()
	if err != nil {
		return nil, fmt.Errorf("mineru: open %s: %w", path.Base(pick.Name), err)
	}
	defer rc.Close()
	// The declared size can lie: bound the real read as well.
	data, err := io.ReadAll(io.LimitReader(rc, maxEntry+1))
	if err != nil {
		return nil, fmt.Errorf("mineru: read %s: %w", path.Base(pick.Name), err)
	}
	if int64(len(data)) > maxEntry {
		return nil, fmt.Errorf("mineru: %s is larger than %d MB", path.Base(pick.Name), maxEntry>>20)
	}
	return data, nil
}

// minerUResultEntryRank orders the archive members that carry the layout: lower
// is preferred, 0 means "not a layout file".
func minerUResultEntryRank(base string) int {
	switch {
	case base == "layout.json":
		return 1
	case base == "middle_json.json":
		return 2
	case strings.HasSuffix(base, "content_list.json"):
		return 3
	}
	return 0
}

// safeZipEntryName reports whether name stays inside the extraction root: no
// absolute path, no ".." element, no backslash or NUL.
func safeZipEntryName(name string) bool {
	if name == "" || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return false
		}
	}
	return len(name) < 1024
}
