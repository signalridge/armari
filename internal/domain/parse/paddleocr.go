package parse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// DefaultPaddleOCRURL is the default address of a self-hosted PaddleX serving
// instance (`paddlex --serve`, port 8080, spec.md §8.5).
const DefaultPaddleOCRURL = "http://127.0.0.1:8080"

// PaddleOCR self-hosted limits and timeouts.
const (
	// PaddleOCRParseTimeout is how long one synchronous /layout-parsing call
	// may take: a GPU server needs seconds per page and handles one request at
	// a time, so a queued paper can wait behind others.
	PaddleOCRParseTimeout = 20 * time.Minute
	// paddleMaxResponse bounds a layout-parsing response.
	paddleMaxResponse = 256 << 20
	// paddleMaxRequestPDF bounds the PDF sent to a self-hosted service; PaddleX
	// would refuse a larger one on its pixel limits anyway.
	paddleMaxRequestPDF = 200 << 20
)

// DefaultPaddleOCRIgnoreLabels are the block labels armari asks the service to
// leave out of its markdown and reading order: page furniture. Footnotes stay,
// they are DocJSON footnote blocks. The list is sent explicitly so the result
// does not depend on the defaults of the PaddleOCR version behind the address.
var DefaultPaddleOCRIgnoreLabels = []string{"number", "header", "header_image", "footer", "footer_image", "aside_text"}

// PaddleOCROptions are the request options shared by the self-hosted service
// and the AI Studio cloud, so one setting means the same thing in both modes.
// Fields not listed here are fixed: no document orientation or unwarping (they
// would change the page geometry the boxes are mapped on), no markdown images,
// no visualisation.
type PaddleOCROptions struct {
	// ChartRecognition reads charts into data (useChartRecognition).
	ChartRecognition bool `json:"chart_recognition,omitempty"`
	// RestructurePages merges tables that continue across pages
	// (restructurePages with mergeTables, PaddleOCR-VL only). PaddleX does not
	// emit heading levels, so those always come from the numbering.
	RestructurePages bool `json:"restructure_pages,omitempty"`
	// MarkdownIgnoreLabels is markdownIgnoreLabels; nil means DefaultPaddleOCRIgnoreLabels.
	MarkdownIgnoreLabels []string `json:"markdown_ignore_labels,omitempty"`
}

func (o PaddleOCROptions) ignoreLabels() []string {
	if o.MarkdownIgnoreLabels != nil {
		return o.MarkdownIgnoreLabels
	}
	return DefaultPaddleOCRIgnoreLabels
}

// requestFields returns the layout-parsing options as the camelCase fields both
// PaddleX serving (request body) and AI Studio (optionalPayload) accept. vlOnly
// drops the fields only PaddleOCR-VL understands (a PP-StructureV3 cloud job).
func (o PaddleOCROptions) requestFields(vl bool) map[string]any {
	f := map[string]any{
		"useDocOrientationClassify": false,
		"useDocUnwarping":           false,
		"returnMarkdownImages":      false,
		"visualize":                 false,
		"useChartRecognition":       o.ChartRecognition,
		"useSealRecognition":        false, // stamp text is not paper text
		"markdownIgnoreLabels":      o.ignoreLabels(),
	}
	if vl && o.RestructurePages {
		f["restructurePages"] = true
		f["mergeTables"] = true
	}
	return f
}

func (o PaddleOCROptions) hashKV() map[string]string {
	flag := func(b bool) string {
		if b {
			return "1"
		}
		return "0"
	}
	return map[string]string{
		"chart":       flag(o.ChartRecognition),
		"restructure": flag(o.RestructurePages),
		"ignore":      strings.Join(o.ignoreLabels(), ","),
	}
}

// PaddleOCRConfig configures a PaddleOCRParser.
type PaddleOCRConfig struct {
	// BaseURL is the self-hosted PaddleX serving address. Ignored in cloud mode.
	BaseURL          string
	AllowNonLoopback bool
	// HTTPClient must be privacy-checked in production.
	HTTPClient HTTPDoer
	Timeout    time.Duration
	Options    PaddleOCROptions
	// Version is the pipeline the last probe named ("paddleocr-vl"); it is
	// recorded as the parser version so a parse needs no extra request.
	Version string
	// Cloud selects the Baidu AI Studio async jobs API instead of a service the
	// user runs. HTTPClient must then be set; a nil client makes every parse
	// fail rather than send anything.
	Cloud *PaddleOCRCloudConfig
}

// PaddleOCRParser adapts PaddleOCR-VL and PP-StructureV3 layout parsing into
// DocJSON with §5.6 coordinates. A service the user runs (PaddleX serving,
// `POST /layout-parsing`) and the AI Studio cloud (async jobs) differ in
// transport only: both end in ParsePaddleLayoutResults.
type PaddleOCRParser struct {
	baseURL          string
	allowNonLoopback bool
	client           HTTPDoer
	timeout          time.Duration
	opts             PaddleOCROptions
	configHash       string
	version          string
	cloud            *paddleOCRCloud
}

// NewPaddleOCRParser creates a PaddleOCRParser from cfg.
func NewPaddleOCRParser(cfg PaddleOCRConfig) *PaddleOCRParser {
	if cfg.Cloud != nil {
		cloud := newPaddleOCRCloud(*cfg.Cloud, cfg.HTTPClient, cfg.Options)
		return &PaddleOCRParser{cloud: cloud, opts: cfg.Options, configHash: paddleConfigHash("cloud", cloud.cfg.Model, cfg.Options)}
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = DefaultPaddleOCRURL
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = PaddleOCRParseTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = newCheckedHTTPClient(0, cfg.AllowNonLoopback)
	}
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = "paddlex-serving"
	}
	return &PaddleOCRParser{
		baseURL: base, allowNonLoopback: cfg.AllowNonLoopback, client: client,
		timeout: timeout, opts: cfg.Options, version: version,
		configHash: paddleConfigHash("self_hosted", "", cfg.Options),
	}
}

func paddleConfigHash(mode, modelName string, opts PaddleOCROptions) string {
	kv := opts.hashKV()
	kv["mode"] = mode
	kv["model"] = modelName
	return HashConfig(kv)
}

// Name returns "paddleocr".
func (p *PaddleOCRParser) Name() string { return string(ServicePaddleOCR) }

// ConfigHash returns the deterministic config hash for parsed_docs deduplication.
func (p *PaddleOCRParser) ConfigHash() string { return p.configHash }

// Capabilities declares the structural features PaddleOCR provides (spec.md §8.4).
func (p *PaddleOCRParser) Capabilities() Capabilities {
	return Capabilities{HasSections: true, HasCoords: true, HasTables: true, HasEquations: true}
}

// CheckHealth queries GET /health of PaddleX serving. The cloud has no cheap
// authenticated check: it only needs a stored token.
func (p *PaddleOCRParser) CheckHealth(ctx context.Context) error {
	if p.cloud != nil {
		_, err := p.cloud.token(ctx)
		return err
	}
	if _, _, err := ValidateServiceURL(p.baseURL, p.allowNonLoopback); err != nil {
		return err
	}
	body, status, err := p.get(ctx, "/health", maxErrorResponseBody)
	if err != nil {
		return fmt.Errorf("paddleocr: health request failed: %w", err)
	}
	if status < 200 || status >= 300 {
		return &HTTPStatusError{Service: "paddleocr", Op: "health", StatusCode: status, Body: strings.TrimSpace(string(body))}
	}
	// PaddleX answers {"logId", "errorCode": 0, "errorMsg": "Healthy"}.
	var h struct {
		ErrorCode *int   `json:"errorCode"`
		ErrorMsg  string `json:"errorMsg"`
	}
	if json.Unmarshal(body, &h) == nil && h.ErrorCode != nil && *h.ErrorCode != 0 {
		return fmt.Errorf("paddleocr: health reports error %d: %s", *h.ErrorCode, h.ErrorMsg)
	}
	return nil
}

func (p *PaddleOCRParser) get(ctx context.Context, path string, limit int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+path, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return body, resp.StatusCode, err
}

// Available reports whether the service answers its health check.
func (p *PaddleOCRParser) Available(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()
	return p.CheckHealth(pctx) == nil
}

// versionAndFields reads /openapi.json of a self-hosted service once and names
// the pipeline behind it ("paddleocr-vl", "pp-structurev3", else
// "paddlex-serving"), plus the request fields of the layout-parsing route.
func (p *PaddleOCRParser) versionAndFields(ctx context.Context) (string, map[string]bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, _, err := ValidateServiceURL(p.baseURL, p.allowNonLoopback); err != nil {
		return "", nil, err
	}
	body, status, err := p.get(ctx, "/openapi.json", 8<<20)
	if err != nil || status < 200 || status >= 300 {
		return "paddlex-serving", nil, nil
	}
	pipeline, fields := paddlePipelineFromOpenAPI(body)
	if pipeline == "" {
		pipeline = "paddlex-serving"
	}
	return pipeline, fields, nil
}

// Version returns the pipeline behind a self-hosted service ("paddleocr-vl",
// "pp-structurev3"): PaddleX serving has no version endpoint. For the cloud it
// is "cloud/<model>".
func (p *PaddleOCRParser) Version(ctx context.Context) (string, error) {
	if p.cloud != nil {
		return "cloud/" + p.cloud.cfg.Model, nil
	}
	v, _, err := p.versionAndFields(ctx)
	return v, err
}

// Parse runs layout parsing on pdfPath and returns the standard parse.Result.
func (p *PaddleOCRParser) Parse(ctx context.Context, pdfPath string) (*Result, error) {
	out, err := p.ParseDetailed(ctx, pdfPath)
	if err != nil {
		return nil, err
	}
	return out.Result, nil
}

// ParseDetailed sends the PDF to the service and converts the result.
func (p *PaddleOCRParser) ParseDetailed(ctx context.Context, pdfPath string) (*ParseOutput, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sha, err := sha256File(pdfPath)
	if err != nil {
		return nil, err
	}
	pageBoxes, _ := ReadPDFPageBoxes(pdfPath)

	var (
		raw []byte
		ext string
		ver string
	)
	if p.cloud != nil {
		raw, err = p.cloud.parse(ctx, pdfPath, len(pageBoxes))
		ext, ver = "jsonl", "cloud/"+p.cloud.cfg.Model
	} else {
		if _, _, verr := ValidateServiceURL(p.baseURL, p.allowNonLoopback); verr != nil {
			return nil, verr
		}
		raw, err = p.parseSelfHosted(ctx, pdfPath)
		ext = "json"
		ver = p.version
	}
	if err != nil {
		return nil, err
	}

	out, err := ParsePaddleLayoutResults(raw, sha, ver, p.configHash, pageBoxes)
	if err == nil {
		if cerr := checkPaddlePageCoverage(out.Result.PagesOK, len(pageBoxes)); cerr != nil {
			// Final in both modes: the same answer would come back (and the
			// cloud one was paid for).
			return nil, fmt.Errorf("%w: paddleocr: %v", ErrParseRejected, cerr)
		}
	}
	if err != nil {
		if p.cloud != nil {
			// The cloud finished and was paid for; the same answer would come
			// back, so a retry would only upload the PDF again.
			return nil, fmt.Errorf("%w: paddleocr cloud result is unusable: %v", ErrParseRejected, err)
		}
		if errors.Is(err, ErrParseRejected) {
			return nil, err
		}
		return nil, fmt.Errorf("paddleocr: %w", err)
	}
	out.Result.Raw = raw
	out.Result.RawExt = ext
	return out, nil
}

// checkPaddlePageCoverage fails a result that covers fewer pages than the PDF
// has: PaddleX serving reads only the first 10 pages unless the operator set
// Serving.extra.max_num_input_imgs to null, and a silently truncated document
// is worse than none.
func checkPaddlePageCoverage(got, want int) error {
	if want == 0 || got >= want {
		return nil
	}
	return fmt.Errorf("the service processed only %d of %d pages (PaddleX serving reads 10 pages by default; set Serving.extra.max_num_input_imgs to null in its pipeline config)", got, want)
}

// parseSelfHosted posts the PDF to PaddleX serving and returns the response body.
func (p *PaddleOCRParser) parseSelfHosted(ctx context.Context, pdfPath string) ([]byte, error) {
	st, err := os.Stat(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("paddleocr: stat pdf: %w", err)
	}
	if st.Size() > paddleMaxRequestPDF {
		return nil, fmt.Errorf("%w: paddleocr: PDF is %d MB, over the %d MB request limit", ErrParseRejected, st.Size()>>20, paddleMaxRequestPDF>>20)
	}
	f, err := os.Open(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("paddleocr: read pdf: %w", err)
	}
	fields := p.opts.requestFields(true)
	fields["fileType"] = 0 // 0 is PDF, 1 an image (PaddleX serving schema)
	head, err := json.Marshal(fields)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("paddleocr: encode request: %w", err)
	}

	// The PDF is base64-encoded straight from the file into the request body, so
	// it is never held more than once (a 100 MB PDF would otherwise need the
	// bytes, the base64 string and the marshalled JSON at the same time).
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		defer f.Close()
		_, werr := pw.Write(append(head[:len(head)-1:len(head)-1], `,"file":"`...))
		if werr == nil {
			enc := base64.NewEncoder(base64.StdEncoding, pw)
			_, werr = io.Copy(enc, f)
			if cerr := enc.Close(); werr == nil {
				werr = cerr
			}
		}
		if werr == nil {
			_, werr = pw.Write([]byte(`"}`))
		}
		pw.CloseWithError(werr)
	}()

	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/layout-parsing", pr)
	if err != nil {
		return nil, fmt.Errorf("paddleocr: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("paddleocr: layout-parsing request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, paddleMaxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("paddleocr: read response: %w", err)
	}
	if len(raw) > paddleMaxResponse {
		return nil, fmt.Errorf("%w: paddleocr: response exceeds %d MB", ErrParseRejected, paddleMaxResponse>>20)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, paddleServingError(resp, raw)
	}
	return raw, nil
}

// paddleServingError maps a non-2xx answer of PaddleX serving. Every error has
// the body {"logId","errorCode","errorMsg"} with errorCode equal to the HTTP
// status: 422 for an input the service cannot read (permanent), 500 for an
// internal failure (retried), 503 and 429 from a proxy in front of it.
func paddleServingError(resp *http.Response, body []byte) error {
	var e struct {
		ErrorMsg string `json:"errorMsg"`
	}
	msg := ""
	if json.Unmarshal(body, &e) == nil {
		msg = strings.TrimSpace(e.ErrorMsg)
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if len(msg) > maxErrorResponseBody {
		msg = msg[:maxErrorResponseBody]
	}
	switch resp.StatusCode {
	case http.StatusUnprocessableEntity, http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return fmt.Errorf("%w: paddleocr service refused the PDF (HTTP %d): %s", ErrParseRejected, resp.StatusCode, msg)
	}
	return &HTTPStatusError{
		Service: "paddleocr", Op: "layout-parsing", StatusCode: resp.StatusCode,
		RetryAfter: parseRetryAfterHeader(resp), Body: msg,
	}
}
