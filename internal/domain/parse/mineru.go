package parse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

// MinerUConfig configures a MinerUParser via MinerU's HTTP API or CLI (spec.md §8.4).
type MinerUConfig struct {
	BaseURL          string
	CLIPath          string // Optional path to mineru / magic-pdf executable when using CLI mode.
	Backend          string // e.g. "pipeline", "vlm-transformers", "vlm-mlx-engine"
	AllowNonLoopback bool
	HTTPClient       HTTPDoer
	Timeout          time.Duration
	ConfigHash       string
	// Cloud selects the MinerU cloud backend (mineru.net) instead of a local
	// service or CLI. HTTPClient must then be set and privacy-checked; a nil
	// client makes every parse fail rather than send anything.
	Cloud *MinerUCloudConfig
}

// MinerUParser adapts MinerU HTTP API (/file_parse) or CLI JSON output
// (middle.json / content_list.json) into DocJSON with §5.6 coordinates.
type MinerUParser struct {
	baseURL          string
	cliPath          string
	backend          string
	allowNonLoopback bool
	client           HTTPDoer
	configHash       string
	cloud            *minerUCloud

	// kind caches which HTTP API the configured URL speaks (see mineru_v4.go).
	kindMu         sync.Mutex
	kind           mineruAPIKind
	v4PollInterval time.Duration // tests only; 0 = default
}

// NewMinerUParser creates a MinerUParser from cfg.
func NewMinerUParser(cfg MinerUConfig) *MinerUParser {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" && strings.TrimSpace(cfg.CLIPath) == "" {
		base = DefaultMinerUURL
	}
	base = strings.TrimRight(base, "/")

	if cfg.Cloud != nil {
		cloud := newMinerUCloud(*cfg.Cloud, cfg.HTTPClient)
		hash := strings.TrimSpace(cfg.ConfigHash)
		if hash == "" {
			hash = HashConfig(map[string]string{"backend": "cloud", "model_version": cloud.cfg.ModelVersion})
		}
		return &MinerUParser{cloud: cloud, client: cfg.HTTPClient, configHash: hash}
	}

	client := cfg.HTTPClient
	if client == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = defaultParseTimeout
		}
		client = newCheckedHTTPClient(timeout, cfg.AllowNonLoopback)
	}

	hash := strings.TrimSpace(cfg.ConfigHash)
	if hash == "" {
		hash = HashConfig(map[string]string{
			"backend": strings.TrimSpace(cfg.Backend),
		})
	}

	return &MinerUParser{
		baseURL:          base,
		cliPath:          strings.TrimSpace(cfg.CLIPath),
		backend:          strings.TrimSpace(cfg.Backend),
		allowNonLoopback: cfg.AllowNonLoopback,
		client:           client,
		configHash:       hash,
	}
}

// Name returns "mineru".
func (m *MinerUParser) Name() string { return string(ServiceMinerU) }

// ConfigHash returns the deterministic config hash for parsed_docs deduplication.
func (m *MinerUParser) ConfigHash() string { return m.configHash }

// Capabilities declares the structural features MinerU typically provides (spec.md §8.4).
func (m *MinerUParser) Capabilities() Capabilities {
	return Capabilities{
		HasSections:  true,
		HasCoords:    true,
		HasTables:    true,
		HasEquations: true,
	}
}

// CheckHealth checks the MinerU HTTP API (/health or /openapi.json) or CLI binary.
func (m *MinerUParser) CheckHealth(ctx context.Context) error {
	if m.cloud != nil {
		// No request: the cloud has no cheap authenticated check. A rejected
		// token shows on the first parse.
		_, err := m.cloud.token(ctx)
		return err
	}
	if m.cliPath != "" && m.baseURL == "" {
		if _, err := exec.LookPath(m.cliPath); err != nil {
			return fmt.Errorf("mineru: cli %q not found: %w", m.cliPath, err)
		}
		return nil
	}
	if _, _, err := ValidateServiceURL(m.baseURL, m.allowNonLoopback); err != nil {
		return err
	}
	for _, path := range []string{"/health", "/openapi.json"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+path, nil)
		if err != nil {
			return fmt.Errorf("mineru: build health request: %w", err)
		}
		resp, err := m.client.Do(req)
		if err != nil {
			if path == "/health" {
				return fmt.Errorf("mineru: health request failed: %w", err)
			}
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		if path == "/openapi.json" {
			return newHTTPStatusError("mineru", "health", resp, body)
		}
	}
	return fmt.Errorf("mineru: health endpoint unreachable")
}

// Available reports whether MinerU is reachable or its CLI binary is present.
func (m *MinerUParser) Available(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()
	return m.CheckHealth(pctx) == nil
}

// Version queries the MinerU service version (/version or /openapi.json) or CLI --version.
func (m *MinerUParser) Version(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if m.cloud != nil {
		return "cloud/" + m.cloud.cfg.ModelVersion, nil
	}
	if m.cliPath != "" && m.baseURL == "" {
		cmd := exec.CommandContext(ctx, m.cliPath, "--version")
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("mineru: cli --version: %w", err)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, _, err := ValidateServiceURL(m.baseURL, m.allowNonLoopback); err != nil {
		return "", err
	}
	// A 4.x file-parse-server reports its own API version ("1") in openapi, not
	// MinerU's; label it so the status line does not read "1".
	label := ""
	if kind, err := m.detectAPIKind(ctx); err == nil && kind == mineruAPIV4Sync {
		label = "file-parse/"
	}
	for _, path := range []string{"/version", "/openapi.json"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+path, nil)
		if err != nil {
			return "", fmt.Errorf("mineru: build version request: %w", err)
		}
		resp, err := m.client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			continue
		}
		var payload struct {
			Version string `json:"version"`
			Info    struct {
				Version string `json:"version"`
			} `json:"info"`
		}
		if json.Unmarshal(body, &payload) == nil {
			if v := firstNonEmpty(payload.Version, payload.Info.Version); v != "" {
				return label + v, nil
			}
		}
		if s := strings.TrimSpace(string(body)); s != "" && !strings.HasPrefix(s, "{") {
			return s, nil
		}
	}
	return "", fmt.Errorf("mineru: version unavailable")
}

// Parse runs MinerU on pdfPath and returns the standard parse.Result.
func (m *MinerUParser) Parse(ctx context.Context, pdfPath string) (*Result, error) {
	out, err := m.ParseDetailed(ctx, pdfPath)
	if err != nil {
		return nil, err
	}
	return out.Result, nil
}

// ParseDetailed calls MinerU HTTP /file_parse (or CLI when BaseURL is empty)
// and returns Result and InspectDoc stats.
func (m *MinerUParser) ParseDetailed(ctx context.Context, pdfPath string) (*ParseOutput, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sha, err := sha256File(pdfPath)
	if err != nil {
		return nil, err
	}
	pageBoxes, _ := ReadPDFPageBoxes(pdfPath)

	var rawJSON []byte
	if m.cloud != nil {
		rawJSON, err = m.cloud.parse(ctx, pdfPath, len(pageBoxes))
	} else if m.cliPath != "" && m.baseURL == "" {
		rawJSON, err = m.parseCLI(ctx, pdfPath)
	} else {
		if _, _, verr := ValidateServiceURL(m.baseURL, m.allowNonLoopback); verr != nil {
			return nil, verr
		}
		rawJSON, err = m.parseHTTP(ctx, pdfPath)
	}
	if err != nil {
		return nil, err
	}

	ver := ""
	if m.cloud == nil {
		var verErr error
		if ver, verErr = m.Version(ctx); verErr != nil {
			ver = ""
		}
	}

	out, err := ParseMinerUJSON(rawJSON, sha, ver, m.configHash, pageBoxes)
	if err != nil {
		if m.cloud != nil {
			// The cloud finished and was paid for; the same answer would come
			// back, so retrying would only upload the PDF again.
			return nil, fmt.Errorf("%w: mineru cloud result is unusable: %v", ErrParseRejected, err)
		}
		return nil, err
	}
	out.Result.Raw = rawJSON
	out.Result.RawExt = "json"
	return out, nil
}

func (m *MinerUParser) parseHTTP(ctx context.Context, pdfPath string) ([]byte, error) {
	kind, err := m.detectAPIKind(ctx)
	if err != nil {
		return nil, err
	}
	switch kind {
	case mineruAPIV4Sync:
		return m.parseHTTPV4(ctx, pdfPath)
	case mineruAPIV4Tasks:
		return nil, fmt.Errorf("mineru: %s is the 4.x Tasks API server (/v1/tasks), which has no synchronous route; point the service URL at `mineru-kit file-parse-server` (default port 8003) in front of it", m.baseURL)
	}
	return m.parseHTTPLegacy(ctx, pdfPath)
}

// parseHTTPLegacy posts to the 2.x/3.x /file_parse endpoint.
func (m *MinerUParser) parseHTTPLegacy(ctx context.Context, pdfPath string) ([]byte, error) {
	f, err := os.Open(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("mineru: open pdf %q: %w", pdfPath, err)
	}
	defer f.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	fw, err := mw.CreateFormFile("files", filepath.Base(pdfPath))
	if err != nil {
		return nil, fmt.Errorf("mineru: create multipart file: %w", err)
	}
	if _, err := io.Copy(fw, f); err != nil {
		return nil, fmt.Errorf("mineru: copy pdf: %w", err)
	}
	_ = mw.WriteField("return_middle_json", "true")
	_ = mw.WriteField("return_content_list", "true")
	if m.backend != "" {
		_ = mw.WriteField("backend", m.backend)
	}
	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("mineru: close multipart body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+"/file_parse", &body)
	if err != nil {
		return nil, fmt.Errorf("mineru: build request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mineru: /file_parse failed: %w", err)
	}
	defer resp.Body.Close()

	return readParserResponseBody(resp, "mineru", "/file_parse", mineruMaxResponseBytes)
}

func (m *MinerUParser) parseCLI(ctx context.Context, pdfPath string) ([]byte, error) {
	if cliIsKit(m.cliPath) {
		return m.parseCLIV4(ctx, pdfPath)
	}
	outDir, err := os.MkdirTemp("", "armari-mineru-*")
	if err != nil {
		return nil, fmt.Errorf("mineru: create temp output dir: %w", err)
	}
	defer os.RemoveAll(outDir)

	args := []string{"-p", pdfPath, "-o", outDir}
	if m.backend != "" {
		args = append(args, "-b", m.backend)
	}
	cmd := exec.CommandContext(ctx, m.cliPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("mineru: cli failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	// Prefer middle.json (includes exact PDF point coordinates and page_size),
	// falling back to *_content_list.json.
	var middlePath, contentListPath string
	_ = filepath.WalkDir(outDir, func(path string, d os.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if name == "middle.json" || strings.HasSuffix(name, "_middle.json") {
			middlePath = path
		} else if strings.HasSuffix(name, "content_list.json") {
			contentListPath = path
		}
		return nil
	})
	if middlePath != "" {
		return os.ReadFile(middlePath)
	}
	if contentListPath != "" {
		return os.ReadFile(contentListPath)
	}
	return nil, fmt.Errorf("mineru: cli produced neither middle.json nor content_list.json")
}

// MinerU JSON schema definitions (documented API & file formats).
type mineruAPIEnvelope struct {
	Version string `json:"version"`
	Results map[string]struct {
		MiddleJSON  json.RawMessage `json:"middle_json"`
		ContentList json.RawMessage `json:"content_list"`
		MDContent   string          `json:"md_content"`
	} `json:"results"`
}

type mineruMiddleDoc struct {
	Version string           `json:"_version_name"`
	PDFInfo []mineruPageInfo `json:"pdf_info"`
}

type mineruPageInfo struct {
	PageIdx       int               `json:"page_idx"`
	PageSize      [2]float64        `json:"page_size"`
	PreprocBlocks []mineruMiddleBlk `json:"preproc_blocks"`
	ParaBlocks    []mineruMiddleBlk `json:"para_blocks"`
	Discarded     []mineruMiddleBlk `json:"discarded_blocks"`
}

type mineruMiddleBlk struct {
	Type   string            `json:"type"`
	BBox   []float64         `json:"bbox"`
	Index  int               `json:"index"`
	Level  int               `json:"level"`
	Lines  []mineruLine      `json:"lines"`
	Blocks []mineruMiddleBlk `json:"blocks"`
	HTML   string            `json:"html"`
}

type mineruLine struct {
	BBox  []float64    `json:"bbox"`
	Spans []mineruSpan `json:"spans"`
}

type mineruSpan struct {
	Type    string    `json:"type"`
	Content string    `json:"content"`
	HTML    string    `json:"html"`
	BBox    []float64 `json:"bbox"`
}

type mineruContentItem struct {
	Type          string    `json:"type"`
	Text          string    `json:"text"`
	TextLevel     int       `json:"text_level"`
	TextFormat    string    `json:"text_format"`
	TableBody     string    `json:"table_body"`
	TableCaption  []string  `json:"table_caption"`
	TableFootnote []string  `json:"table_footnote"`
	ImgPath       string    `json:"img_path"`
	ImageCaption  []string  `json:"image_caption"`
	ImageFootnote []string  `json:"image_footnote"`
	PageIdx       int       `json:"page_idx"`
	BBox          []float64 `json:"bbox"` // [x0, y0, x1, y1] normalized 0..1000 top-left in MinerU content_list.json
	SubType       string    `json:"sub_type"`
	ListItems     []string  `json:"list_items"`
	CodeBody      string    `json:"code_body"`
	CodeCaption   []string  `json:"code_caption"`
	CodeFootnote  []string  `json:"code_footnote"`
	ChartCaption  []string  `json:"chart_caption"`
	ChartFootnote []string  `json:"chart_footnote"`
	Content       string    `json:"content"` // chart: the original Markdown table text
}

// ParseMinerUJSON parses MinerU's HTTP /file_parse JSON response, middle.json,
// or content_list.json into DocJSON with §5.6 coordinates. middle.json is
// recognized by its shape: the 2.x/3.x pdf_info document, or the 4.x
// docvortex.middle document (identified by its "schema" key). Both the local
// adapter and the cloud result use this one entry point.
func ParseMinerUJSON(rawJSON []byte, sha256Hex, version, configHash string, pageBoxes []PageBox) (*ParseOutput, error) {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("mineru: empty JSON response")
	}

	// Case 1: content_list.json array at top level.
	if trimmed[0] == '[' {
		var items []mineruContentItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("mineru: decode content_list array: %w", err)
		}
		return convertMinerUContentList(items, sha256Hex, version, configHash, pageBoxes), nil
	}

	// Case 1b: MinerU 4.x docvortex.middle document.
	if id := docvortexSchemaID(trimmed); id != "" {
		if !strings.HasPrefix(id, "docvortex.") {
			return nil, fmt.Errorf("mineru: unrecognized JSON schema %q", id)
		}
		return convertMinerUDocvortex(trimmed, sha256Hex, version, configHash, pageBoxes)
	}

	// Case 2: HTTP /file_parse envelope { "results": { "<doc>": { ... } } }.
	var env mineruAPIEnvelope
	if err := json.Unmarshal(trimmed, &env); err == nil && len(env.Results) > 0 {
		if version == "" {
			version = env.Version
		}
		for _, res := range env.Results {
			if len(bytes.TrimSpace(res.MiddleJSON)) > 0 && string(bytes.TrimSpace(res.MiddleJSON)) != "null" {
				middleBytes := unwrapEmbeddedJSON(res.MiddleJSON)
				if docvortexSchemaID(middleBytes) != "" {
					return convertMinerUDocvortex(middleBytes, sha256Hex, version, configHash, pageBoxes)
				}
				var mid mineruMiddleDoc
				if err := json.Unmarshal(middleBytes, &mid); err == nil && len(mid.PDFInfo) > 0 {
					return convertMinerUMiddle(&mid, sha256Hex, version, configHash, pageBoxes), nil
				}
			}
			if len(bytes.TrimSpace(res.ContentList)) > 0 && string(bytes.TrimSpace(res.ContentList)) != "null" {
				clBytes := unwrapEmbeddedJSON(res.ContentList)
				var items []mineruContentItem
				if err := json.Unmarshal(clBytes, &items); err == nil {
					return convertMinerUContentList(items, sha256Hex, version, configHash, pageBoxes), nil
				}
			}
		}
	}

	// Case 3: direct middle.json object { "pdf_info": [...] }.
	var mid mineruMiddleDoc
	if err := json.Unmarshal(trimmed, &mid); err != nil {
		return nil, fmt.Errorf("mineru: decode JSON: %w", err)
	}
	if len(mid.PDFInfo) == 0 {
		return nil, fmt.Errorf("mineru: unrecognized JSON payload (missing pdf_info, results, or content_list)")
	}
	if version == "" {
		version = mid.Version
	}
	return convertMinerUMiddle(&mid, sha256Hex, version, configHash, pageBoxes), nil
}

func unwrapEmbeddedJSON(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return []byte(s)
		}
	}
	return trimmed
}

func convertMinerUMiddle(mid *mineruMiddleDoc, sha256Hex, version, configHash string, pageBoxes []PageBox) *ParseOutput {
	pages := buildPagesFromBoxes(pageBoxes)
	pagesByIdx := make(map[int]docjson.Page, len(pages))
	for _, p := range pages {
		pagesByIdx[p.Index] = p
	}
	maxIdx := len(pages) - 1
	for _, pi := range mid.PDFInfo {
		if pi.PageIdx > maxIdx {
			maxIdx = pi.PageIdx
		}
		if _, exists := pagesByIdx[pi.PageIdx]; !exists || (pagesByIdx[pi.PageIdx].Width == 0 && pi.PageSize[0] > 0) {
			pagesByIdx[pi.PageIdx] = docjson.Page{
				Index:  pi.PageIdx,
				Label:  strconv.Itoa(pi.PageIdx + 1),
				Width:  pi.PageSize[0],
				Height: pi.PageSize[1],
			}
		}
	}
	pages = make([]docjson.Page, 0, maxIdx+1)
	for i := 0; i <= maxIdx; i++ {
		if p, ok := pagesByIdx[i]; ok {
			pages = append(pages, p)
		} else {
			pages = append(pages, docjson.Page{Index: i, Label: strconv.Itoa(i + 1)})
		}
	}

	doc := &docjson.Document{
		Parser:           string(ServiceMinerU),
		ParserVersion:    version,
		ConfigHash:       configHash,
		AttachmentSHA256: sha256Hex,
		Pages:            pages,
	}

	var sectionPath []string
	seq := 0
	nextID := func() string {
		seq++
		return fmt.Sprintf("b%d", seq)
	}

	for _, pi := range mid.PDFInfo {
		blocks := pi.ParaBlocks
		if len(blocks) == 0 {
			blocks = pi.PreprocBlocks
		}
		for _, blk := range blocks {
			emitMinerUMiddleBlock(doc, nextID, &sectionPath, pi.PageIdx, blk)
		}
	}

	ensureDocPages(doc)
	stats := InspectDoc(doc, 0, DefaultMinTextChars)
	return &ParseOutput{
		Result: &Result{
			Doc:     doc,
			PagesOK: stats.PagesOK,
		},
		Stats: stats,
	}
}

func emitMinerUMiddleBlock(doc *docjson.Document, nextID func() string, sectionPath *[]string, pageIdx int, blk mineruMiddleBlk) {
	var spans []docjson.Span
	if len(blk.BBox) == 4 {
		spans = []docjson.Span{docjson.RectSpan(pageIdx, docjson.NormalizeRect(model.Rect{
			blk.BBox[0], blk.BBox[1], blk.BBox[2], blk.BBox[3],
		}))}
	}

	btype := strings.ToLower(strings.TrimSpace(blk.Type))
	switch btype {
	case "title":
		txt := extractMiddleBlockText(blk)
		if txt == "" {
			return
		}
		lvl := blk.Level
		if lvl <= 0 {
			lvl = 1
		}
		if len(*sectionPath) == 0 && len(doc.Blocks) == 0 {
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:    nextID(),
				Type:  docjson.BlockTitle,
				Text:  txt,
				Spans: spans,
			})
			return
		}
		if lvl <= len(*sectionPath) {
			*sectionPath = append([]string(nil), (*sectionPath)[:lvl-1]...)
		}
		*sectionPath = append(*sectionPath, txt)
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:          nextID(),
			Type:        docjson.BlockHeading,
			Level:       lvl,
			SectionPath: copySlice(*sectionPath),
			Text:        txt,
			Spans:       spans,
		})

	case "table":
		if len(blk.Blocks) > 0 {
			for _, sub := range blk.Blocks {
				emitMinerUMiddleBlock(doc, nextID, sectionPath, pageIdx, sub)
			}
			return
		}
		htmlBody := firstNonEmpty(blk.HTML, extractMiddleBlockHTML(blk))
		md, plain := htmlTableToMarkdown(htmlBody)
		if plain == "" {
			plain = extractMiddleBlockText(blk)
		}
		if plain == "" {
			return
		}
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:          nextID(),
			Type:        docjson.BlockTable,
			SectionPath: copySlice(*sectionPath),
			Text:        plain,
			Markdown:    md,
			Spans:       spans,
		})

	case "table_body":
		htmlBody := firstNonEmpty(blk.HTML, extractMiddleBlockHTML(blk))
		md, plain := htmlTableToMarkdown(htmlBody)
		if plain == "" {
			plain = extractMiddleBlockText(blk)
		}
		if plain == "" {
			return
		}
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:          nextID(),
			Type:        docjson.BlockTable,
			SectionPath: copySlice(*sectionPath),
			Text:        plain,
			Markdown:    md,
			Spans:       spans,
		})

	case "table_caption", "image_caption", "chart_caption", "code_caption", "algorithm_caption",
		"table_footnote", "image_footnote", "chart_footnote", "code_footnote":
		txt := extractMiddleBlockText(blk)
		if txt == "" {
			return
		}
		kind := docjson.BlockCaption
		if strings.HasSuffix(btype, "footnote") {
			kind = docjson.BlockFootnote
		}
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:          nextID(),
			Type:        kind,
			SectionPath: copySlice(*sectionPath),
			Text:        txt,
			Spans:       spans,
		})

	case "image":
		if len(blk.Blocks) > 0 {
			for _, sub := range blk.Blocks {
				emitMinerUMiddleBlock(doc, nextID, sectionPath, pageIdx, sub)
			}
			return
		}
		if len(spans) > 0 {
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockFigure,
				SectionPath: copySlice(*sectionPath),
				Spans:       spans,
			})
		}

	case "image_body":
		if len(spans) > 0 {
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockFigure,
				SectionPath: copySlice(*sectionPath),
				Spans:       spans,
			})
		}

	case "code", "algorithm", "chart":
		// MinerU >= 2.5 (VLM) and 3.x group these like tables: a body block
		// plus caption/footnote blocks nested under the parent.
		for _, sub := range blk.Blocks {
			emitMinerUMiddleBlock(doc, nextID, sectionPath, pageIdx, sub)
		}

	case "code_body", "algorithm_body":
		code := extractMiddleBlockLines(blk)
		if code == "" {
			return
		}
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:          nextID(),
			Type:        docjson.BlockParagraph,
			SectionPath: copySlice(*sectionPath),
			Text:        code,
			Markdown:    fencedCode(code),
			Spans:       spans,
		})

	case "chart_body":
		if len(spans) > 0 {
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockFigure,
				SectionPath: copySlice(*sectionPath),
				Text:        extractMiddleBlockText(blk),
				Spans:       spans,
			})
		}

	case "interline_equation":
		txt := extractMiddleBlockText(blk)
		if txt == "" {
			return
		}
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:          nextID(),
			Type:        docjson.BlockEquation,
			SectionPath: copySlice(*sectionPath),
			Text:        txt,
			Markdown:    txt,
			Spans:       spans,
		})

	case "list":
		txt := extractMiddleBlockText(blk)
		if txt == "" && len(blk.Blocks) > 0 {
			var lines []string
			for _, sub := range blk.Blocks {
				if st := extractMiddleBlockText(sub); st != "" {
					lines = append(lines, "- "+st)
				}
			}
			txt = strings.Join(lines, "\n")
		}
		if txt == "" {
			return
		}
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:          nextID(),
			Type:        docjson.BlockList,
			SectionPath: copySlice(*sectionPath),
			Text:        txt,
			Spans:       spans,
		})

	default:
		txt := extractMiddleBlockText(blk)
		if txt == "" {
			return
		}
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:          nextID(),
			Type:        docjson.BlockParagraph,
			SectionPath: copySlice(*sectionPath),
			Text:        txt,
			Spans:       spans,
		})
	}
}

func extractMiddleBlockText(blk mineruMiddleBlk) string {
	var lineTexts []string
	for _, line := range blk.Lines {
		var spanTexts []string
		for _, sp := range line.Spans {
			if s := cleanText(sp.Content); s != "" {
				spanTexts = append(spanTexts, s)
			}
		}
		if len(spanTexts) > 0 {
			lineTexts = append(lineTexts, strings.Join(spanTexts, " "))
		}
	}
	return cleanText(strings.Join(lineTexts, " "))
}

// extractMiddleBlockLines joins a block's lines with newlines, which code and
// algorithm bodies need to stay readable (extractMiddleBlockText joins with spaces).
func extractMiddleBlockLines(blk mineruMiddleBlk) string {
	var lines []string
	for _, line := range blk.Lines {
		var parts []string
		for _, sp := range line.Spans {
			if c := strings.TrimRight(sp.Content, " \t\r\n"); strings.TrimSpace(c) != "" {
				parts = append(parts, c)
			}
		}
		if len(parts) > 0 {
			lines = append(lines, strings.Join(parts, " "))
		}
	}
	code := strings.Trim(strings.Join(lines, "\n"), "\r\n")
	if strings.TrimSpace(code) == "" {
		return ""
	}
	return code
}

// fencedCode wraps code in a Markdown fence longer than any backtick run it
// contains, so code that itself holds ``` cannot close the fence early.
func fencedCode(code string) string {
	longest, run := 0, 0
	for _, r := range code {
		if r == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "\n" + code + "\n" + fence
}

func extractMiddleBlockHTML(blk mineruMiddleBlk) string {
	for _, line := range blk.Lines {
		for _, sp := range line.Spans {
			if strings.TrimSpace(sp.HTML) != "" {
				return sp.HTML
			}
		}
	}
	return ""
}

func convertMinerUContentList(items []mineruContentItem, sha256Hex, version, configHash string, pageBoxes []PageBox) *ParseOutput {
	pages := buildPagesFromBoxes(pageBoxes)
	pagesByIdx := make(map[int]docjson.Page, len(pages))
	for _, p := range pages {
		pagesByIdx[p.Index] = p
	}
	maxIdx := len(pages) - 1
	for _, it := range items {
		if it.PageIdx > maxIdx {
			maxIdx = it.PageIdx
		}
	}
	pages = make([]docjson.Page, 0, maxIdx+1)
	for i := 0; i <= maxIdx; i++ {
		if p, ok := pagesByIdx[i]; ok {
			pages = append(pages, p)
		} else {
			pages = append(pages, docjson.Page{Index: i, Label: strconv.Itoa(i + 1)})
		}
	}

	doc := &docjson.Document{
		Parser:           string(ServiceMinerU),
		ParserVersion:    version,
		ConfigHash:       configHash,
		AttachmentSHA256: sha256Hex,
		Pages:            pages,
	}

	var sectionPath []string
	seq := 0
	nextID := func() string {
		seq++
		return fmt.Sprintf("b%d", seq)
	}

	scaleSpan := func(pageIdx int, bbox []float64) []docjson.Span {
		if len(bbox) != 4 || pageIdx < 0 {
			return nil
		}
		var pw, ph float64
		if pageIdx < len(pages) {
			pw, ph = pages[pageIdx].Width, pages[pageIdx].Height
		}
		var rect model.Rect
		if pw > 0 && ph > 0 {
			rect = NormalizedTopLeftToPageRect(pw, ph, bbox[0], bbox[1], bbox[2], bbox[3])
		} else {
			rect = docjson.NormalizeRect(model.Rect{bbox[0], bbox[1], bbox[2], bbox[3]})
		}
		return []docjson.Span{docjson.RectSpan(pageIdx, rect)}
	}

	for _, it := range items {
		spans := scaleSpan(it.PageIdx, it.BBox)
		switch strings.ToLower(strings.TrimSpace(it.Type)) {
		case "text":
			txt := cleanText(it.Text)
			if txt == "" {
				continue
			}
			if it.TextLevel > 0 {
				if len(sectionPath) == 0 && it.TextLevel == 1 && len(doc.Blocks) == 0 {
					doc.Blocks = append(doc.Blocks, docjson.Block{
						ID:    nextID(),
						Type:  docjson.BlockTitle,
						Text:  txt,
						Spans: spans,
					})
					continue
				}
				if it.TextLevel <= len(sectionPath) {
					sectionPath = append([]string(nil), sectionPath[:it.TextLevel-1]...)
				}
				sectionPath = append(sectionPath, txt)
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockHeading,
					Level:       it.TextLevel,
					SectionPath: copySlice(sectionPath),
					Text:        txt,
					Spans:       spans,
				})
			} else {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockParagraph,
					SectionPath: copySlice(sectionPath),
					Text:        txt,
					Spans:       spans,
				})
			}

		case "equation":
			txt := cleanText(it.Text)
			if txt == "" {
				continue
			}
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockEquation,
				SectionPath: copySlice(sectionPath),
				Text:        txt,
				Markdown:    txt,
				Spans:       spans,
			})

		case "table":
			md, plain := htmlTableToMarkdown(it.TableBody)
			if plain == "" {
				plain = cleanText(it.Text)
			}
			if plain != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockTable,
					SectionPath: copySlice(sectionPath),
					Text:        plain,
					Markdown:    md,
					Spans:       spans,
				})
			}
			if capTxt := cleanText(strings.Join(it.TableCaption, " ")); capTxt != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockCaption,
					SectionPath: copySlice(sectionPath),
					Text:        capTxt,
					Spans:       spans,
				})
			}
			if fnTxt := cleanText(strings.Join(it.TableFootnote, " ")); fnTxt != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockFootnote,
					SectionPath: copySlice(sectionPath),
					Text:        fnTxt,
				})
			}

		case "image":
			if len(spans) > 0 {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockFigure,
					SectionPath: copySlice(sectionPath),
					Spans:       spans,
				})
			}
			if capTxt := cleanText(strings.Join(it.ImageCaption, " ")); capTxt != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockCaption,
					SectionPath: copySlice(sectionPath),
					Text:        capTxt,
					Spans:       spans,
				})
			}

		case "code", "algorithm":
			if code := strings.Trim(it.CodeBody, "\r\n"); strings.TrimSpace(code) != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockParagraph,
					SectionPath: copySlice(sectionPath),
					Text:        code,
					Markdown:    fencedCode(code),
					Spans:       spans,
				})
			}
			if capTxt := cleanText(strings.Join(it.CodeCaption, " ")); capTxt != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockCaption,
					SectionPath: copySlice(sectionPath),
					Text:        capTxt,
					Spans:       spans,
				})
			}
			if fnTxt := cleanText(strings.Join(it.CodeFootnote, " ")); fnTxt != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockFootnote,
					SectionPath: copySlice(sectionPath),
					Text:        fnTxt,
				})
			}

		case "chart":
			if len(spans) > 0 {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockFigure,
					SectionPath: copySlice(sectionPath),
					Text:        cleanText(it.Content),
					Spans:       spans,
				})
			}
			if capTxt := cleanText(strings.Join(it.ChartCaption, " ")); capTxt != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockCaption,
					SectionPath: copySlice(sectionPath),
					Text:        capTxt,
					Spans:       spans,
				})
			}
			if fnTxt := cleanText(strings.Join(it.ChartFootnote, " ")); fnTxt != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockFootnote,
					SectionPath: copySlice(sectionPath),
					Text:        fnTxt,
				})
			}

		case "list":
			txt := cleanText(it.Text)
			if txt == "" && len(it.ListItems) > 0 {
				var lines []string
				for _, li := range it.ListItems {
					if c := cleanText(li); c != "" {
						lines = append(lines, "- "+c)
					}
				}
				txt = strings.Join(lines, "\n")
			}
			if txt != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockList,
					SectionPath: copySlice(sectionPath),
					Text:        txt,
					Spans:       spans,
				})
			}
		}
	}

	ensureDocPages(doc)
	stats := InspectDoc(doc, 0, DefaultMinTextChars)
	return &ParseOutput{
		Result: &Result{
			Doc:     doc,
			PagesOK: stats.PagesOK,
		},
		Stats: stats,
	}
}

var (
	reHTMLRow  = regexp.MustCompile(`(?is)<tr[^>]*>(.*?)</tr>`)
	reHTMLCell = regexp.MustCompile(`(?is)<t[dh][^>]*>(.*?)</t[dh]>`)
	reHTMLTag  = regexp.MustCompile(`(?is)<[^>]+>`)
)

func htmlTableToMarkdown(rawHTML string) (markdown, plain string) {
	if strings.TrimSpace(rawHTML) == "" {
		return "", ""
	}
	rowMatches := reHTMLRow.FindAllStringSubmatch(rawHTML, -1)
	if len(rowMatches) == 0 {
		p := cleanText(html.UnescapeString(reHTMLTag.ReplaceAllString(rawHTML, " ")))
		return p, p
	}
	var grid [][]string
	maxCols := 0
	for _, rm := range rowMatches {
		cellMatches := reHTMLCell.FindAllStringSubmatch(rm[1], -1)
		if len(cellMatches) == 0 {
			continue
		}
		row := make([]string, 0, len(cellMatches))
		for _, cm := range cellMatches {
			txt := cleanText(html.UnescapeString(reHTMLTag.ReplaceAllString(cm[1], " ")))
			row = append(row, txt)
		}
		if len(row) > maxCols {
			maxCols = len(row)
		}
		grid = append(grid, row)
	}
	if len(grid) == 0 || maxCols == 0 {
		return "", ""
	}
	return renderMarkdownTable(grid, maxCols)
}
