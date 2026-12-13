package parse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

// DoclingConfig configures a DoclingParser against docling-serve (spec.md §8.4).
type DoclingConfig struct {
	BaseURL          string
	AllowNonLoopback bool
	HTTPClient       HTTPDoer
	Timeout          time.Duration
	DoOCR            *bool
	TableMode        string // "accurate" or "fast"
	ConfigHash       string
}

// DoclingParser adapts docling-serve's /v1/convert/file JSON output into DocJSON.
type DoclingParser struct {
	baseURL          string
	allowNonLoopback bool
	client           HTTPDoer
	doOCR            *bool
	tableMode        string
	configHash       string
}

// NewDoclingParser creates a DoclingParser from cfg.
func NewDoclingParser(cfg DoclingConfig) *DoclingParser {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = DefaultDoclingURL
	}
	base = strings.TrimRight(base, "/")

	client := cfg.HTTPClient
	if client == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = defaultParseTimeout
		}
		client = newCheckedHTTPClient(timeout, cfg.AllowNonLoopback)
	}

	ocrVal := "default"
	if cfg.DoOCR != nil {
		ocrVal = strconv.FormatBool(*cfg.DoOCR)
	}
	hash := strings.TrimSpace(cfg.ConfigHash)
	if hash == "" {
		hash = HashConfig(map[string]string{
			"do_ocr":     ocrVal,
			"table_mode": cfg.TableMode,
		})
	}

	return &DoclingParser{
		baseURL:          base,
		allowNonLoopback: cfg.AllowNonLoopback,
		client:           client,
		doOCR:            cfg.DoOCR,
		tableMode:        strings.TrimSpace(cfg.TableMode),
		configHash:       hash,
	}
}

// Name returns "docling".
func (d *DoclingParser) Name() string { return string(ServiceDocling) }

// ConfigHash returns the deterministic config hash for parsed_docs deduplication.
func (d *DoclingParser) ConfigHash() string { return d.configHash }

// Capabilities declares the structural features Docling typically provides (spec.md §8.4).
func (d *DoclingParser) Capabilities() Capabilities {
	return Capabilities{
		HasSections:  true,
		HasCoords:    true,
		HasTables:    true,
		HasEquations: true,
	}
}

// CheckHealth queries GET /health on docling-serve.
func (d *DoclingParser) CheckHealth(ctx context.Context) error {
	if _, _, err := ValidateServiceURL(d.baseURL, d.allowNonLoopback); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/health", nil)
	if err != nil {
		return fmt.Errorf("docling: build health request: %w", err)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("docling: health request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newHTTPStatusError("docling", "health", resp, body)
	}
	return nil
}

// Available reports whether docling-serve is reachable and healthy.
func (d *DoclingParser) Available(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()
	return d.CheckHealth(pctx) == nil
}

// Version queries GET /version (falling back to /openapi.json info.version).
func (d *DoclingParser) Version(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, _, err := ValidateServiceURL(d.baseURL, d.allowNonLoopback); err != nil {
		return "", err
	}

	if v, ok := d.tryVersionEndpoint(ctx); ok {
		return v, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/openapi.json", nil)
	if err != nil {
		return "", fmt.Errorf("docling: build openapi request: %w", err)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("docling: version probe failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", newHTTPStatusError("docling", "openapi", resp, nil)
	}
	var openapi struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&openapi); err != nil {
		return "", fmt.Errorf("docling: decode openapi: %w", err)
	}
	return strings.TrimSpace(openapi.Info.Version), nil
}

func (d *DoclingParser) tryVersionEndpoint(ctx context.Context) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/version", nil)
	if err != nil {
		return "", false
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
	if err != nil {
		return "", false
	}
	var payload struct {
		Version        string `json:"version"`
		DoclingVersion string `json:"docling_version"`
		DoclingServe   string `json:"docling-serve"`
	}
	if json.Unmarshal(body, &payload) == nil {
		if v := firstNonEmpty(payload.DoclingVersion, payload.Version, payload.DoclingServe); v != "" {
			return v, true
		}
	}
	if s := strings.TrimSpace(string(body)); s != "" && !strings.HasPrefix(s, "{") {
		return s, true
	}
	return "", false
}

// Parse runs docling-serve conversion on pdfPath and returns the standard parse.Result.
func (d *DoclingParser) Parse(ctx context.Context, pdfPath string) (*Result, error) {
	out, err := d.ParseDetailed(ctx, pdfPath)
	if err != nil {
		return nil, err
	}
	return out.Result, nil
}

// ParseDetailed calls POST /v1/convert/file and returns Result and InspectDoc stats.
func (d *DoclingParser) ParseDetailed(ctx context.Context, pdfPath string) (*ParseOutput, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, _, err := ValidateServiceURL(d.baseURL, d.allowNonLoopback); err != nil {
		return nil, err
	}

	sha, err := sha256File(pdfPath)
	if err != nil {
		return nil, err
	}
	pageBoxes, _ := ReadPDFPageBoxes(pdfPath)

	rawJSON, err := d.convertFile(ctx, pdfPath)
	if err != nil {
		return nil, err
	}

	ver, verErr := d.Version(ctx)
	if verErr != nil {
		ver = ""
	}

	out, err := ParseDoclingJSON(rawJSON, sha, ver, d.configHash, pageBoxes)
	if err != nil {
		return nil, err
	}
	out.Result.Raw = rawJSON
	out.Result.RawExt = "json"
	return out, nil
}

func (d *DoclingParser) convertFile(ctx context.Context, pdfPath string) ([]byte, error) {
	f, err := os.Open(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("docling: open pdf %q: %w", pdfPath, err)
	}
	defer f.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	fw, err := mw.CreateFormFile("files", filepath.Base(pdfPath))
	if err != nil {
		return nil, fmt.Errorf("docling: create multipart file: %w", err)
	}
	if _, err := io.Copy(fw, f); err != nil {
		return nil, fmt.Errorf("docling: copy pdf: %w", err)
	}
	_ = mw.WriteField("to_formats", "json")
	if d.doOCR != nil {
		_ = mw.WriteField("do_ocr", strconv.FormatBool(*d.doOCR))
	}
	if d.tableMode != "" {
		_ = mw.WriteField("table_mode", d.tableMode)
	}
	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("docling: close multipart body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/v1/convert/file", &body)
	if err != nil {
		return nil, fmt.Errorf("docling: build request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docling: convert request failed: %w", err)
	}
	defer resp.Body.Close()

	return readParserResponseBody(resp, "docling", "convert", doclingMaxResponseBytes)
}

// Docling JSON schema structures (supports both docling-serve envelope and raw DoclingDocument).
type doclingServeResponse struct {
	Document *struct {
		Filename    string           `json:"filename"`
		JSONContent *doclingDocument `json:"json_content"`
	} `json:"document"`
	Status string `json:"status"`
	Errors []any  `json:"errors"`
}

type doclingDocument struct {
	SchemaName string                 `json:"schema_name"`
	Version    string                 `json:"version"`
	Name       string                 `json:"name"`
	Pages      map[string]doclingPage `json:"pages"`
	Body       *doclingNode           `json:"body"`
	Groups     []doclingGroup         `json:"groups"`
	Texts      []doclingText          `json:"texts"`
	Tables     []doclingTable         `json:"tables"`
	Pictures   []doclingPicture       `json:"pictures"`
}

type doclingPage struct {
	PageNo int `json:"page_no"`
	Size   struct {
		Width  float64 `json:"width"`
		Height float64 `json:"height"`
	} `json:"size"`
}

type doclingRef struct {
	Ref string `json:"$ref"`
}

type doclingNode struct {
	SelfRef  string       `json:"self_ref"`
	Children []doclingRef `json:"children"`
}

type doclingGroup struct {
	SelfRef  string       `json:"self_ref"`
	Label    string       `json:"label"`
	Name     string       `json:"name"`
	Children []doclingRef `json:"children"`
}

type doclingProv struct {
	PageNo int `json:"page_no"`
	BBox   struct {
		L           float64 `json:"l"`
		T           float64 `json:"t"`
		R           float64 `json:"r"`
		B           float64 `json:"b"`
		CoordOrigin string  `json:"coord_origin"`
	} `json:"bbox"`
}

type doclingText struct {
	SelfRef      string        `json:"self_ref"`
	Label        string        `json:"label"`
	ContentLayer string        `json:"content_layer"`
	Text         string        `json:"text"`
	Orig         string        `json:"orig"`
	Level        int           `json:"level"`
	Prov         []doclingProv `json:"prov"`
	Children     []doclingRef  `json:"children"`
}

type doclingTableCell struct {
	StartRow int    `json:"start_row_offset_idx"`
	StartCol int    `json:"start_col_offset_idx"`
	Text     string `json:"text"`
}

type doclingTable struct {
	SelfRef  string        `json:"self_ref"`
	Label    string        `json:"label"`
	Prov     []doclingProv `json:"prov"`
	Captions []doclingRef  `json:"captions"`
	Data     struct {
		NumRows    int                  `json:"num_rows"`
		NumCols    int                  `json:"num_cols"`
		Grid       [][]doclingTableCell `json:"grid"`
		TableCells []doclingTableCell   `json:"table_cells"`
	} `json:"data"`
}

type doclingPicture struct {
	SelfRef  string        `json:"self_ref"`
	Label    string        `json:"label"`
	Prov     []doclingProv `json:"prov"`
	Captions []doclingRef  `json:"captions"`
	Children []doclingRef  `json:"children"`
}

// ParseDoclingJSON parses either a docling-serve ConvertDocumentResponse JSON
// payload or a raw DoclingDocument JSON into DocJSON with §5.6 coordinates.
func ParseDoclingJSON(rawJSON []byte, sha256Hex, version, configHash string, pageBoxes []PageBox) (*ParseOutput, error) {
	if len(bytes.TrimSpace(rawJSON)) == 0 {
		return nil, fmt.Errorf("docling: empty JSON response")
	}

	var env doclingServeResponse
	if err := json.Unmarshal(rawJSON, &env); err != nil {
		return nil, fmt.Errorf("docling: decode JSON response: %w", err)
	}

	var dlDoc *doclingDocument
	if env.Document != nil && env.Document.JSONContent != nil {
		dlDoc = env.Document.JSONContent
	} else {
		var direct doclingDocument
		if err := json.Unmarshal(rawJSON, &direct); err != nil {
			return nil, fmt.Errorf("docling: decode DoclingDocument: %w", err)
		}
		if direct.SchemaName != "" || len(direct.Texts) > 0 || len(direct.Pages) > 0 || direct.Body != nil {
			dlDoc = &direct
		}
	}
	if dlDoc == nil {
		return nil, fmt.Errorf("docling: response missing document.json_content")
	}

	if version == "" {
		version = dlDoc.Version
	}

	pages, pageHeights := buildDoclingPages(dlDoc.Pages, pageBoxes)
	doc := &docjson.Document{
		Parser:           string(ServiceDocling),
		ParserVersion:    version,
		ConfigHash:       configHash,
		AttachmentSHA256: sha256Hex,
		Pages:            pages,
	}

	blockSeq := 0
	nextID := func() string {
		blockSeq++
		return fmt.Sprintf("b%d", blockSeq)
	}

	type headingLevel struct {
		level int
		title string
	}
	var headingStack []headingLevel
	currentSectionPath := func() []string {
		if len(headingStack) == 0 {
			return nil
		}
		out := make([]string, len(headingStack))
		for i, h := range headingStack {
			out[i] = h.title
		}
		return out
	}

	visited := make(map[string]bool)
	inReferencesSection := func() bool {
		if len(headingStack) == 0 {
			return false
		}
		last := strings.ToLower(strings.TrimSpace(headingStack[len(headingStack)-1].title))
		return last == "references" || last == "bibliography" || strings.HasSuffix(last, " references")
	}
	emitText := func(t doclingText) {
		if strings.EqualFold(strings.TrimSpace(t.ContentLayer), "furniture") {
			return
		}
		txt := cleanText(firstNonEmpty(t.Text, t.Orig))
		if txt == "" {
			return
		}
		spans := convertDoclingProv(t.Prov, pageHeights)
		label := strings.ToLower(strings.TrimSpace(t.Label))
		switch label {
		case "page_header", "page_footer":
			return
		case "title":
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:    nextID(),
				Type:  docjson.BlockTitle,
				Text:  txt,
				Spans: spans,
			})
		case "section_header":
			lvl := t.Level
			if lvl <= 0 {
				lvl = 1
			}
			for len(headingStack) > 0 && headingStack[len(headingStack)-1].level >= lvl {
				headingStack = headingStack[:len(headingStack)-1]
			}
			headingStack = append(headingStack, headingLevel{level: lvl, title: txt})
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockHeading,
				Level:       lvl,
				SectionPath: currentSectionPath(),
				Text:        txt,
				Spans:       spans,
			})
		case "formula":
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockEquation,
				SectionPath: currentSectionPath(),
				Text:        txt,
				Markdown:    txt,
				Spans:       spans,
			})
		case "caption":
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockCaption,
				SectionPath: currentSectionPath(),
				Text:        txt,
				Spans:       spans,
			})
		case "footnote":
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockFootnote,
				SectionPath: currentSectionPath(),
				Text:        txt,
				Spans:       spans,
			})
		case "list_item":
			btype := docjson.BlockList
			if inReferencesSection() {
				btype = docjson.BlockReference
			}
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        btype,
				SectionPath: currentSectionPath(),
				Text:        txt,
				Spans:       spans,
			})
		case "reference":
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockReference,
				SectionPath: currentSectionPath(),
				Text:        txt,
				Spans:       spans,
			})
		case "code":
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockParagraph,
				SectionPath: currentSectionPath(),
				Text:        txt,
				Markdown:    "```\n" + txt + "\n```",
				Spans:       spans,
			})
		default:
			btype := docjson.BlockParagraph
			if inReferencesSection() {
				btype = docjson.BlockReference
			}
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        btype,
				SectionPath: currentSectionPath(),
				Text:        txt,
				Spans:       spans,
			})
		}
	}

	var walkRef func(ref string)
	walkRef = func(ref string) {
		if ref == "" || visited[ref] {
			return
		}
		visited[ref] = true

		kind, idx, ok := parseJSONPointerRef(ref)
		if !ok {
			return
		}
		switch kind {
		case "texts":
			if idx >= 0 && idx < len(dlDoc.Texts) {
				t := dlDoc.Texts[idx]
				emitText(t)
				for _, ch := range t.Children {
					walkRef(ch.Ref)
				}
			}
		case "groups":
			if idx >= 0 && idx < len(dlDoc.Groups) {
				g := dlDoc.Groups[idx]
				if (strings.EqualFold(g.Label, "list") || strings.EqualFold(g.Label, "ordered_list")) && !inReferencesSection() {
					var items []string
					var spans []docjson.Span
					for _, ch := range g.Children {
						ckind, cidx, cok := parseJSONPointerRef(ch.Ref)
						if cok && ckind == "texts" && cidx >= 0 && cidx < len(dlDoc.Texts) && !visited[ch.Ref] {
							visited[ch.Ref] = true
							ct := dlDoc.Texts[cidx]
							if s := cleanText(firstNonEmpty(ct.Text, ct.Orig)); s != "" {
								items = append(items, "- "+s)
							}
							spans = append(spans, convertDoclingProv(ct.Prov, pageHeights)...)
						} else {
							walkRef(ch.Ref)
						}
					}
					if len(items) > 0 {
						doc.Blocks = append(doc.Blocks, docjson.Block{
							ID:          nextID(),
							Type:        docjson.BlockList,
							SectionPath: currentSectionPath(),
							Text:        strings.Join(items, "\n"),
							Spans:       spans,
						})
					}
				} else {
					for _, ch := range g.Children {
						walkRef(ch.Ref)
					}
				}
			}
		case "tables":
			if idx >= 0 && idx < len(dlDoc.Tables) {
				tbl := dlDoc.Tables[idx]
				md, plain := extractDoclingTable(tbl)
				spans := convertDoclingProv(tbl.Prov, pageHeights)
				if plain != "" {
					doc.Blocks = append(doc.Blocks, docjson.Block{
						ID:          nextID(),
						Type:        docjson.BlockTable,
						SectionPath: currentSectionPath(),
						Text:        plain,
						Markdown:    md,
						Spans:       spans,
					})
				}
				for _, capRef := range tbl.Captions {
					walkRef(capRef.Ref)
				}
			}
		case "pictures":
			if idx >= 0 && idx < len(dlDoc.Pictures) {
				pic := dlDoc.Pictures[idx]
				spans := convertDoclingProv(pic.Prov, pageHeights)
				if len(spans) > 0 {
					doc.Blocks = append(doc.Blocks, docjson.Block{
						ID:          nextID(),
						Type:        docjson.BlockFigure,
						SectionPath: currentSectionPath(),
						Spans:       spans,
					})
				}
				for _, capRef := range pic.Captions {
					walkRef(capRef.Ref)
				}
				for _, ch := range pic.Children {
					walkRef(ch.Ref)
				}
			}
		}
	}

	if dlDoc.Body != nil && len(dlDoc.Body.Children) > 0 {
		for _, ch := range dlDoc.Body.Children {
			walkRef(ch.Ref)
		}
	} else {
		for _, t := range dlDoc.Texts {
			emitText(t)
		}
		for _, tbl := range dlDoc.Tables {
			md, plain := extractDoclingTable(tbl)
			if plain != "" {
				doc.Blocks = append(doc.Blocks, docjson.Block{
					ID:          nextID(),
					Type:        docjson.BlockTable,
					SectionPath: currentSectionPath(),
					Text:        plain,
					Markdown:    md,
					Spans:       convertDoclingProv(tbl.Prov, pageHeights),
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
	}, nil
}

func ensureDocPages(doc *docjson.Document) {
	if doc == nil {
		return
	}
	maxIdx := len(doc.Pages) - 1
	seen := make(map[int]bool, len(doc.Pages))
	for _, p := range doc.Pages {
		seen[p.Index] = true
		if p.Index > maxIdx {
			maxIdx = p.Index
		}
	}
	for _, b := range doc.Blocks {
		for _, sp := range b.Spans {
			if sp.Page > maxIdx {
				maxIdx = sp.Page
			}
		}
	}
	for i := 0; i <= maxIdx; i++ {
		if !seen[i] {
			doc.Pages = append(doc.Pages, docjson.Page{
				Index: i,
				Label: strconv.Itoa(i + 1),
			})
		}
	}
}

func buildDoclingPages(rawPages map[string]doclingPage, pageBoxes []PageBox) ([]docjson.Page, map[int]float64) {
	heights := make(map[int]float64)
	pagesByIdx := make(map[int]docjson.Page)

	for _, b := range pageBoxes {
		nb := b.Normalize()
		pagesByIdx[nb.Index] = docjson.Page{
			Index:  nb.Index,
			Label:  strconv.Itoa(nb.Index + 1),
			Width:  nb.RotatedWidth,
			Height: nb.RotatedHeight,
		}
		if nb.RotatedHeight > 0 {
			heights[nb.Index] = nb.RotatedHeight
		}
	}

	for key, p := range rawPages {
		pageNo := p.PageNo
		if pageNo <= 0 {
			if parsed, err := strconv.Atoi(key); err == nil {
				pageNo = parsed
			}
		}
		if pageNo <= 0 {
			continue
		}
		idx := pageNo - 1
		existing, ok := pagesByIdx[idx]
		w := p.Size.Width
		h := p.Size.Height
		if ok && existing.Width > 0 && w == 0 {
			w = existing.Width
		}
		if ok && existing.Height > 0 && h == 0 {
			h = existing.Height
		}
		pagesByIdx[idx] = docjson.Page{
			Index:  idx,
			Label:  strconv.Itoa(pageNo),
			Width:  w,
			Height: h,
		}
		if h > 0 {
			heights[idx] = h
		}
	}

	indices := make([]int, 0, len(pagesByIdx))
	for idx := range pagesByIdx {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	pages := make([]docjson.Page, 0, len(indices))
	for _, idx := range indices {
		pages = append(pages, pagesByIdx[idx])
	}
	return pages, heights
}

func convertDoclingProv(provs []doclingProv, pageHeights map[int]float64) []docjson.Span {
	if len(provs) == 0 {
		return nil
	}
	spans := make([]docjson.Span, 0, len(provs))
	for _, p := range provs {
		if p.PageNo <= 0 {
			continue
		}
		pageIdx := p.PageNo - 1
		origin := strings.ToUpper(strings.TrimSpace(p.BBox.CoordOrigin))
		if origin == "TOPLEFT" {
			spans = append(spans, docjson.RectSpan(pageIdx, docjson.NormalizeRect(model.Rect{
				p.BBox.L, p.BBox.T, p.BBox.R, p.BBox.B,
			})))
			continue
		}
		// Docling default for PDFs is BOTTOMLEFT on the rotated/cropped page.
		h, ok := pageHeights[pageIdx]
		if !ok || h <= 0 {
			continue
		}
		spans = append(spans, docjson.RectSpan(
			pageIdx,
			docjson.FromBottomLeftRect(p.BBox.L, p.BBox.B, p.BBox.R, p.BBox.T, h),
		))
	}
	return spans
}

func extractDoclingTable(tbl doclingTable) (markdown, plain string) {
	if len(tbl.Data.Grid) > 0 {
		grid := make([][]string, 0, len(tbl.Data.Grid))
		maxCols := 0
		for _, row := range tbl.Data.Grid {
			cells := make([]string, len(row))
			for i, cell := range row {
				cells[i] = cleanText(cell.Text)
			}
			if len(cells) > maxCols {
				maxCols = len(cells)
			}
			grid = append(grid, cells)
		}
		return renderMarkdownTable(grid, maxCols)
	}
	if tbl.Data.NumRows > 0 && tbl.Data.NumCols > 0 && len(tbl.Data.TableCells) > 0 {
		grid := make([][]string, tbl.Data.NumRows)
		for i := range grid {
			grid[i] = make([]string, tbl.Data.NumCols)
		}
		for _, cell := range tbl.Data.TableCells {
			if cell.StartRow >= 0 && cell.StartRow < tbl.Data.NumRows &&
				cell.StartCol >= 0 && cell.StartCol < tbl.Data.NumCols {
				grid[cell.StartRow][cell.StartCol] = cleanText(cell.Text)
			}
		}
		return renderMarkdownTable(grid, tbl.Data.NumCols)
	}
	return "", ""
}

func parseJSONPointerRef(ref string) (collection string, idx int, ok bool) {
	trimmed := strings.TrimPrefix(ref, "#/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return "", 0, false
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil || n < 0 {
		return "", 0, false
	}
	return parts[0], n, true
}
