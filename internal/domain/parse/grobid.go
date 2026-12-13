package parse

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
)

// GROBIDConfig configures a GROBIDParser against GROBID's REST API (spec.md §8.4).
type GROBIDConfig struct {
	BaseURL              string
	AllowNonLoopback     bool
	HTTPClient           HTTPDoer
	Timeout              time.Duration
	ConsolidateHeader    int // 0 (default), 1, or 2
	ConsolidateCitations int // 0 (default) or 1
	SegmentSentences     bool
	ConfigHash           string
}

// GROBIDParser adapts GROBID's /api/processFulltextDocument TEI XML endpoint
// into DocJSON, front-matter metadata, and structured references (spec.md §8.3, §8.4).
type GROBIDParser struct {
	baseURL              string
	allowNonLoopback     bool
	client               HTTPDoer
	consolidateHeader    int
	consolidateCitations int
	segmentSentences     bool
	configHash           string
}

// NewGROBIDParser creates a GROBIDParser from cfg.
func NewGROBIDParser(cfg GROBIDConfig) *GROBIDParser {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = DefaultGROBIDURL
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

	hash := strings.TrimSpace(cfg.ConfigHash)
	if hash == "" {
		hash = HashConfig(map[string]string{
			"consolidateHeader":    strconv.Itoa(cfg.ConsolidateHeader),
			"consolidateCitations": strconv.Itoa(cfg.ConsolidateCitations),
			"segmentSentences":     strconv.FormatBool(cfg.SegmentSentences),
		})
	}

	return &GROBIDParser{
		baseURL:              base,
		allowNonLoopback:     cfg.AllowNonLoopback,
		client:               client,
		consolidateHeader:    cfg.ConsolidateHeader,
		consolidateCitations: cfg.ConsolidateCitations,
		segmentSentences:     cfg.SegmentSentences,
		configHash:           hash,
	}
}

// Name returns "grobid".
func (g *GROBIDParser) Name() string { return string(ServiceGROBID) }

// ConfigHash returns the deterministic config hash for parsed_docs deduplication.
func (g *GROBIDParser) ConfigHash() string { return g.configHash }

// Capabilities declares the structural features GROBID typically provides (spec.md §8.4).
func (g *GROBIDParser) Capabilities() Capabilities {
	return Capabilities{
		HasSections:  true,
		HasCoords:    true,
		HasTables:    true,
		HasEquations: true,
	}
}

// CheckAlive queries GET /api/isalive and verifies GROBID responds 200 with "true".
func (g *GROBIDParser) CheckAlive(ctx context.Context) error {
	if _, _, err := ValidateServiceURL(g.baseURL, g.allowNonLoopback); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.baseURL+"/api/isalive", nil)
	if err != nil {
		return fmt.Errorf("grobid: build isalive request: %w", err)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return fmt.Errorf("grobid: isalive request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
	if resp.StatusCode != http.StatusOK {
		return newHTTPStatusError("grobid", "isalive", resp, body)
	}
	if strings.ToLower(strings.TrimSpace(string(body))) != "true" {
		return fmt.Errorf("grobid: isalive returned %q", strings.TrimSpace(string(body)))
	}
	return nil
}

// Available reports whether GROBID is reachable and healthy.
func (g *GROBIDParser) Available(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()
	return g.CheckAlive(pctx) == nil
}

// Version queries GET /api/version and returns the GROBID version string.
// GROBID 0.9.x returns JSON `{"version":"0.9.1","revision":"0.9.1"}`, while
// older versions may return plain text.
func (g *GROBIDParser) Version(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, _, err := ValidateServiceURL(g.baseURL, g.allowNonLoopback); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.baseURL+"/api/version", nil)
	if err != nil {
		return "", fmt.Errorf("grobid: build version request: %w", err)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("grobid: version request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
	if err != nil {
		return "", fmt.Errorf("grobid: read version response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", newHTTPStatusError("grobid", "version", resp, body)
	}
	var payload struct {
		Version  string `json:"version"`
		Revision string `json:"revision"`
	}
	if json.Unmarshal(body, &payload) == nil {
		if v := firstNonEmpty(payload.Version, payload.Revision); v != "" {
			return v, nil
		}
	}
	return strings.TrimSpace(string(body)), nil
}

// Parse runs processFulltextDocument on pdfPath and returns the standard parse.Result.
func (g *GROBIDParser) Parse(ctx context.Context, pdfPath string) (*Result, error) {
	out, err := g.ParseDetailed(ctx, pdfPath)
	if err != nil {
		return nil, err
	}
	return out.Result, nil
}

// ParseDetailed runs processFulltextDocument and returns Result along with
// front-matter metadata, extracted references, and InspectDoc stats.
func (g *GROBIDParser) ParseDetailed(ctx context.Context, pdfPath string) (*ParseOutput, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, _, err := ValidateServiceURL(g.baseURL, g.allowNonLoopback); err != nil {
		return nil, err
	}

	sha, err := sha256File(pdfPath)
	if err != nil {
		return nil, err
	}
	pageBoxes, _ := ReadPDFPageBoxes(pdfPath)

	rawXML, err := g.post(ctx, pdfPath, "processFulltextDocument")
	if err != nil {
		return nil, err
	}

	ver, verErr := g.Version(ctx)
	if verErr != nil {
		ver = ""
	}

	out, err := ParseGROBIDTEI(rawXML, sha, ver, g.configHash, pageBoxes)
	if err != nil {
		return nil, err
	}
	out.Result.Raw = rawXML
	out.Result.RawExt = "tei.xml"
	return out, nil
}

// HeaderMetadata is the front matter of a header-only GROBID parse plus the
// arXiv identifier GROBID found in the header, if any.
type HeaderMetadata struct {
	FrontMetadata
	ArXivID string `json:"arxivId,omitempty"`
}

// ParseHeader runs GROBID's header-only endpoint (processHeaderDocument) on
// pdfPath and returns the front matter (spec.md §6.2 identify step 4).
func (g *GROBIDParser) ParseHeader(ctx context.Context, pdfPath string) (*HeaderMetadata, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, _, err := ValidateServiceURL(g.baseURL, g.allowNonLoopback); err != nil {
		return nil, err
	}
	raw, err := g.post(ctx, pdfPath, "processHeaderDocument")
	if err != nil {
		return nil, err
	}
	return ParseGROBIDHeaderTEI(raw)
}

// ParseGROBIDHeaderTEI parses the <teiHeader> of a GROBID TEI document.
func ParseGROBIDHeaderTEI(xmlData []byte) (*HeaderMetadata, error) {
	root, err := parseXMLTree(xmlData)
	if err != nil {
		return nil, fmt.Errorf("grobid: parse TEI XML: %w", err)
	}
	if root.Name.Local != "TEI" {
		return nil, fmt.Errorf("grobid: unexpected root element <%s>, want <TEI>", root.Name.Local)
	}
	header := root.findChild("teiHeader")
	if header == nil {
		return nil, fmt.Errorf("grobid: TEI has no teiHeader")
	}
	meta, _ := extractGROBIDHeader(header, nil)
	out := &HeaderMetadata{FrontMetadata: meta}
	for _, idno := range header.findAll("idno") {
		if strings.EqualFold(idno.attr("type"), "arXiv") {
			out.ArXivID = strings.TrimSpace(idno.innerText())
			break
		}
	}
	return out, nil
}

// post uploads pdfPath to the given GROBID /api/<endpoint> and returns the TEI body.
func (g *GROBIDParser) post(ctx context.Context, pdfPath, endpoint string) ([]byte, error) {
	f, err := os.Open(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("grobid: open pdf %q: %w", pdfPath, err)
	}
	defer f.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	fw, err := mw.CreateFormFile("input", filepath.Base(pdfPath))
	if err != nil {
		return nil, fmt.Errorf("grobid: create multipart file: %w", err)
	}
	if _, err := io.Copy(fw, f); err != nil {
		return nil, fmt.Errorf("grobid: copy pdf into multipart body: %w", err)
	}

	_ = mw.WriteField("consolidateHeader", strconv.Itoa(g.consolidateHeader))
	_ = mw.WriteField("consolidateCitations", strconv.Itoa(g.consolidateCitations))
	_ = mw.WriteField("includeRawCitations", "1")
	_ = mw.WriteField("includeRawAffiliations", "1")
	if g.segmentSentences {
		_ = mw.WriteField("segmentSentences", "1")
	}
	for _, coordType := range []string{"persName", "figure", "ref", "biblStruct", "formula", "s", "p", "head", "note", "listItem"} {
		_ = mw.WriteField("teiCoordinates", coordType)
	}

	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("grobid: close multipart body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.baseURL+"/api/"+endpoint, &body)
	if err != nil {
		return nil, fmt.Errorf("grobid: build request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/xml")

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("grobid: %s failed: %w", endpoint, err)
	}
	defer resp.Body.Close()

	return readParserResponseBody(resp, "grobid", endpoint, grobidMaxResponseBytes)
}

// ParseGROBIDTEI parses a GROBID TEI XML document into DocJSON, front-matter
// metadata, and structured references. pageBoxes may be nil when replaying
// TEI fixtures; <facsimile><surface> dimensions from the TEI are used as fallback.
func ParseGROBIDTEI(xmlData []byte, sha256Hex, version, configHash string, pageBoxes []PageBox) (*ParseOutput, error) {
	if len(bytes.TrimSpace(xmlData)) == 0 {
		return nil, fmt.Errorf("grobid: empty TEI XML response")
	}

	root, err := parseXMLTree(xmlData)
	if err != nil {
		return nil, fmt.Errorf("grobid: parse TEI XML: %w", err)
	}
	if root.Name.Local != "TEI" {
		return nil, fmt.Errorf("grobid: unexpected root element <%s>, want <TEI>", root.Name.Local)
	}

	pages := mergeGROBIDPages(pageBoxes, root.findChild("facsimile"))
	doc := &docjson.Document{
		Parser:           string(ServiceGROBID),
		ParserVersion:    version,
		ConfigHash:       configHash,
		AttachmentSHA256: sha256Hex,
		Pages:            pages,
	}

	var meta FrontMetadata
	var refs []RefEntry
	blockSeq := 0
	nextID := func() string {
		blockSeq++
		return fmt.Sprintf("b%d", blockSeq)
	}

	maxPageIdx := len(doc.Pages) - 1
	trackMaxPage := func(spans []docjson.Span) {
		for _, sp := range spans {
			if sp.Page > maxPageIdx {
				maxPageIdx = sp.Page
			}
		}
	}

	if header := root.findChild("teiHeader"); header != nil {
		var absSpans []docjson.Span
		meta, absSpans = extractGROBIDHeader(header, pageBoxes)
		if version == "" {
			if app := header.findFirst("application"); app != nil {
				if v := app.attr("version"); v != "" {
					doc.ParserVersion = v
				}
			}
		}
		if meta.Title != "" {
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:   nextID(),
				Type: docjson.BlockTitle,
				Text: meta.Title,
			})
		}
		if meta.Abstract != "" {
			trackMaxPage(absSpans)
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:          nextID(),
				Type:        docjson.BlockParagraph,
				SectionPath: []string{"Abstract"},
				Text:        meta.Abstract,
				Spans:       absSpans,
			})
		}
	}

	type headingLevel struct {
		level int
		title string
	}
	var sectionStack []headingLevel
	lastNumberedLevel := 0
	currentPath := func() []string {
		if len(sectionStack) == 0 {
			return nil
		}
		out := make([]string, len(sectionStack))
		for i, h := range sectionStack {
			out[i] = h.title
		}
		return out
	}
	pushHeading := func(head *xmlNode) []string {
		headText := cleanText(head.innerText())
		if headText == "" {
			return currentPath()
		}
		nAttr := strings.TrimSpace(head.attr("n"))
		lvl := 1
		if nAttr != "" {
			trimmedN := strings.TrimRight(nAttr, ".")
			if trimmedN != "" {
				lvl = strings.Count(trimmedN, ".") + 1
			}
			lastNumberedLevel = lvl
			if !strings.HasPrefix(headText, nAttr) && !strings.HasPrefix(headText, trimmedN) {
				headText = nAttr + " " + headText
			}
		} else if lastNumberedLevel > 0 {
			lvl = lastNumberedLevel + 1
		}

		for len(sectionStack) > 0 && sectionStack[len(sectionStack)-1].level >= lvl {
			sectionStack = sectionStack[:len(sectionStack)-1]
		}
		sectionStack = append(sectionStack, headingLevel{level: lvl, title: headText})
		path := currentPath()
		spans := parseGROBIDCoords(head.attr("coords"), pageBoxes)
		trackMaxPage(spans)
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:          nextID(),
			Type:        docjson.BlockHeading,
			Level:       lvl,
			SectionPath: path,
			Text:        headText,
			Spans:       spans,
		})
		return path
	}

	if textEl := root.findChild("text"); textEl != nil {
		if bodyEl := textEl.findChild("body"); bodyEl != nil {
			var walkBody func(el *xmlNode)
			walkBody = func(el *xmlNode) {
				for _, ch := range el.Children {
					switch ch.Name.Local {
					case "div":
						// GROBID emits flat sibling <div> elements under <body> using
						// `head/@n` (e.g. "2", "2.1") to indicate section nesting.
						if head := ch.findChild("head"); head != nil {
							pushHeading(head)
						}
						walkBody(ch)

					case "head":
						if el.Name.Local != "div" {
							pushHeading(ch)
						}

					case "p":
						txt := cleanText(ch.innerText())
						if txt == "" {
							continue
						}
						spans := parseGROBIDCoords(ch.attr("coords"), pageBoxes)
						if len(spans) == 0 {
							spans = collectChildCoords(ch, pageBoxes)
						}
						trackMaxPage(spans)
						doc.Blocks = append(doc.Blocks, docjson.Block{
							ID:          nextID(),
							Type:        docjson.BlockParagraph,
							SectionPath: currentPath(),
							Text:        txt,
							Spans:       spans,
						})

					case "formula":
						txt := cleanText(ch.innerText())
						if txt == "" {
							continue
						}
						spans := parseGROBIDCoords(ch.attr("coords"), pageBoxes)
						trackMaxPage(spans)
						doc.Blocks = append(doc.Blocks, docjson.Block{
							ID:          nextID(),
							Type:        docjson.BlockEquation,
							SectionPath: currentPath(),
							Text:        txt,
							Spans:       spans,
						})

					case "list":
						var items []string
						var spans []docjson.Span
						for _, item := range ch.findChildren("item") {
							if it := cleanText(item.innerText()); it != "" {
								items = append(items, "- "+it)
							}
							spans = append(spans, parseGROBIDCoords(item.attr("coords"), pageBoxes)...)
						}
						if len(spans) == 0 {
							spans = parseGROBIDCoords(ch.attr("coords"), pageBoxes)
						}
						if len(items) > 0 {
							trackMaxPage(spans)
							doc.Blocks = append(doc.Blocks, docjson.Block{
								ID:          nextID(),
								Type:        docjson.BlockList,
								SectionPath: currentPath(),
								Text:        strings.Join(items, "\n"),
								Spans:       spans,
							})
						}

					case "figure":
						spans := parseGROBIDCoords(ch.attr("coords"), pageBoxes)
						trackMaxPage(spans)
						figType := ch.attr("type")
						headTxt := ""
						if head := ch.findChild("head"); head != nil {
							headTxt = cleanText(head.innerText())
						}
						descTxt := ""
						if desc := ch.findChild("figDesc"); desc != nil {
							descTxt = cleanText(desc.innerText())
						}
						caption := strings.TrimSpace(strings.Join(nonEmpty(headTxt, descTxt), " "))

						if figType == "table" {
							if tbl := ch.findChild("table"); tbl != nil {
								tblSpans := parseGROBIDCoords(tbl.attr("coords"), pageBoxes)
								if len(tblSpans) == 0 {
									tblSpans = spans
								}
								trackMaxPage(tblSpans)
								md, plain := extractTEITable(tbl)
								if plain != "" {
									doc.Blocks = append(doc.Blocks, docjson.Block{
										ID:          nextID(),
										Type:        docjson.BlockTable,
										SectionPath: currentPath(),
										Text:        plain,
										Markdown:    md,
										Spans:       tblSpans,
									})
								}
							}
							if caption != "" {
								doc.Blocks = append(doc.Blocks, docjson.Block{
									ID:          nextID(),
									Type:        docjson.BlockCaption,
									SectionPath: currentPath(),
									Text:        caption,
									Spans:       spans,
								})
							}
						} else {
							if caption != "" {
								doc.Blocks = append(doc.Blocks, docjson.Block{
									ID:          nextID(),
									Type:        docjson.BlockCaption,
									SectionPath: currentPath(),
									Text:        caption,
									Spans:       spans,
								})
							} else if len(spans) > 0 {
								doc.Blocks = append(doc.Blocks, docjson.Block{
									ID:          nextID(),
									Type:        docjson.BlockFigure,
									SectionPath: currentPath(),
									Spans:       spans,
								})
							}
						}

					case "note":
						txt := cleanText(ch.innerText())
						if txt == "" {
							continue
						}
						spans := parseGROBIDCoords(ch.attr("coords"), pageBoxes)
						if len(spans) == 0 {
							spans = collectChildCoords(ch, pageBoxes)
						}
						trackMaxPage(spans)
						doc.Blocks = append(doc.Blocks, docjson.Block{
							ID:          nextID(),
							Type:        docjson.BlockFootnote,
							SectionPath: currentPath(),
							Text:        txt,
							Spans:       spans,
						})

					default:
						if len(ch.Children) > 0 {
							walkBody(ch)
						}
					}
				}
			}
			walkBody(bodyEl)
		}

		if backEl := textEl.findChild("back"); backEl != nil {
			ordinal := 0
			for _, bibl := range backEl.findAll("biblStruct") {
				ordinal++
				ref := extractGROBIDRef(bibl, ordinal)
				refs = append(refs, ref)
				spans := parseGROBIDCoords(bibl.attr("coords"), pageBoxes)
				trackMaxPage(spans)
				refText := ref.Raw
				if refText == "" {
					refText = formatRefFallback(ref)
				}
				if refText != "" {
					doc.Blocks = append(doc.Blocks, docjson.Block{
						ID:          nextID(),
						Type:        docjson.BlockReference,
						SectionPath: []string{"References"},
						Text:        refText,
						Spans:       spans,
					})
				}
			}
		}
	}

	if maxPageIdx >= len(doc.Pages) {
		for idx := len(doc.Pages); idx <= maxPageIdx; idx++ {
			doc.Pages = append(doc.Pages, docjson.Page{
				Index: idx,
				Label: strconv.Itoa(idx + 1),
			})
		}
	}

	stats := InspectDoc(doc, 0, DefaultMinTextChars)
	return &ParseOutput{
		Result: &Result{
			Doc:     doc,
			PagesOK: stats.PagesOK,
		},
		Metadata:   &meta,
		References: refs,
		Stats:      stats,
	}, nil
}

func mergeGROBIDPages(pageBoxes []PageBox, facsimile *xmlNode) []docjson.Page {
	pagesByIdx := make(map[int]docjson.Page)
	maxIdx := -1
	for _, b := range pageBoxes {
		nb := b.Normalize()
		pagesByIdx[nb.Index] = docjson.Page{
			Index:  nb.Index,
			Label:  strconv.Itoa(nb.Index + 1),
			Width:  nb.RotatedWidth,
			Height: nb.RotatedHeight,
		}
		if nb.Index > maxIdx {
			maxIdx = nb.Index
		}
	}
	if facsimile != nil {
		for _, surf := range facsimile.findChildren("surface") {
			n, err := strconv.Atoi(strings.TrimSpace(surf.attr("n")))
			if err != nil || n <= 0 {
				continue
			}
			idx := n - 1
			if idx > maxIdx {
				maxIdx = idx
			}
			ulx, err1 := strconv.ParseFloat(strings.TrimSpace(surf.attr("ulx")), 64)
			uly, err2 := strconv.ParseFloat(strings.TrimSpace(surf.attr("uly")), 64)
			lrx, err3 := strconv.ParseFloat(strings.TrimSpace(surf.attr("lrx")), 64)
			lry, err4 := strconv.ParseFloat(strings.TrimSpace(surf.attr("lry")), 64)
			existing := pagesByIdx[idx]
			if existing.Width == 0 && existing.Height == 0 && err1 == nil && err2 == nil && err3 == nil && err4 == nil {
				pagesByIdx[idx] = docjson.Page{
					Index:  idx,
					Label:  strconv.Itoa(n),
					Width:  lrx - ulx,
					Height: lry - uly,
				}
			} else if existing.Label == "" {
				pagesByIdx[idx] = docjson.Page{Index: idx, Label: strconv.Itoa(n)}
			}
		}
	}
	if maxIdx < 0 {
		return nil
	}
	out := make([]docjson.Page, maxIdx+1)
	for i := 0; i <= maxIdx; i++ {
		if p, ok := pagesByIdx[i]; ok {
			out[i] = p
		} else {
			out[i] = docjson.Page{Index: i, Label: strconv.Itoa(i + 1)}
		}
	}
	return out
}

// parseGROBIDCoords parses GROBID's `coords` attribute ("page,x,y,w,h;...")
// into spec.md §5.6 Span entries (0-based page index, CropBox top-left coords).
// GROBID/pdfalto emits coordinates already relative to the cropped, rotated
// display page (<facsimile><surface>) with top-left origin in PDF points.
func parseGROBIDCoords(raw string, _ []PageBox) []docjson.Span {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ";")
	spans := make([]docjson.Span, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Split(part, ",")
		if len(fields) != 5 {
			continue
		}
		page1, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil || page1 <= 0 {
			continue
		}
		x, err1 := strconv.ParseFloat(strings.TrimSpace(fields[1]), 64)
		y, err2 := strconv.ParseFloat(strings.TrimSpace(fields[2]), 64)
		w, err3 := strconv.ParseFloat(strings.TrimSpace(fields[3]), 64)
		h, err4 := strconv.ParseFloat(strings.TrimSpace(fields[4]), 64)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			continue
		}
		spans = append(spans, docjson.RectSpan(page1-1, docjson.FromTopLeftWH(x, y, w, h)))
	}
	return spans
}

func collectChildCoords(el *xmlNode, pageBoxes []PageBox) []docjson.Span {
	var spans []docjson.Span
	for _, ch := range el.Children {
		if c := ch.attr("coords"); c != "" {
			spans = append(spans, parseGROBIDCoords(c, pageBoxes)...)
		}
		if len(ch.Children) > 0 {
			spans = append(spans, collectChildCoords(ch, pageBoxes)...)
		}
	}
	return spans
}

func extractGROBIDHeader(header *xmlNode, pageBoxes []PageBox) (FrontMetadata, []docjson.Span) {
	var meta FrontMetadata
	var absSpans []docjson.Span
	if fileDesc := header.findChild("fileDesc"); fileDesc != nil {
		if titleStmt := fileDesc.findChild("titleStmt"); titleStmt != nil {
			if t := titleStmt.findChild("title"); t != nil {
				meta.Title = cleanText(t.innerText())
			}
		}
		if pubStmt := fileDesc.findChild("publicationStmt"); pubStmt != nil {
			if pub := pubStmt.findChild("publisher"); pub != nil {
				meta.Publisher = cleanText(pub.innerText())
			}
			if d := pubStmt.findChild("date"); d != nil {
				meta.Date = firstNonEmpty(d.attr("when"), cleanText(d.innerText()))
			}
		}
		if src := fileDesc.findChild("sourceDesc"); src != nil {
			if bibl := src.findChild("biblStruct"); bibl != nil {
				if analytic := bibl.findChild("analytic"); analytic != nil {
					if meta.Title == "" {
						if t := analytic.findChild("title"); t != nil {
							meta.Title = cleanText(t.innerText())
						}
					}
					meta.Authors = extractGROBIDAuthors(analytic)
					for _, idno := range analytic.findChildren("idno") {
						if strings.EqualFold(idno.attr("type"), "DOI") {
							meta.DOI = strings.TrimSpace(idno.innerText())
						}
					}
				}
				if monogr := bibl.findChild("monogr"); monogr != nil {
					if t := monogr.findChild("title"); t != nil {
						meta.Venue = cleanText(t.innerText())
					}
					if imp := monogr.findChild("imprint"); imp != nil {
						if meta.Publisher == "" {
							if pub := imp.findChild("publisher"); pub != nil {
								meta.Publisher = cleanText(pub.innerText())
							}
						}
						if d := imp.findChild("date"); d != nil && meta.Date == "" {
							meta.Date = firstNonEmpty(d.attr("when"), cleanText(d.innerText()))
						}
						for _, bs := range imp.findChildren("biblScope") {
							switch bs.attr("unit") {
							case "volume":
								meta.Volume = cleanText(bs.innerText())
							case "issue":
								meta.Issue = cleanText(bs.innerText())
							case "page":
								from := bs.attr("from")
								to := bs.attr("to")
								if from != "" && to != "" {
									meta.Pages = from + "-" + to
								} else {
									meta.Pages = cleanText(bs.innerText())
								}
							}
						}
					}
				}
				if meta.DOI == "" {
					for _, idno := range bibl.findChildren("idno") {
						if strings.EqualFold(idno.attr("type"), "DOI") {
							meta.DOI = strings.TrimSpace(idno.innerText())
						}
					}
				}
			}
		}
	}
	if meta.Date != "" {
		if y := parseYearPrefix(meta.Date); y > 0 {
			meta.Year = &y
		}
	}
	if prof := header.findChild("profileDesc"); prof != nil {
		if abs := prof.findChild("abstract"); abs != nil {
			var parts []string
			for _, p := range abs.findAll("p") {
				if txt := cleanText(p.innerText()); txt != "" {
					parts = append(parts, txt)
					absSpans = append(absSpans, parseGROBIDCoords(p.attr("coords"), pageBoxes)...)
				}
			}
			if len(parts) > 0 {
				meta.Abstract = strings.Join(parts, "\n\n")
			} else {
				meta.Abstract = cleanText(abs.innerText())
				absSpans = parseGROBIDCoords(abs.attr("coords"), pageBoxes)
			}
		}
		if tc := prof.findChild("textClass"); tc != nil {
			for _, kwEl := range tc.findChildren("keywords") {
				terms := kwEl.findAll("term")
				if len(terms) > 0 {
					for _, term := range terms {
						if kw := cleanText(term.innerText()); kw != "" {
							meta.Keywords = append(meta.Keywords, kw)
						}
					}
				} else if raw := cleanText(kwEl.innerText()); raw != "" {
					meta.Keywords = append(meta.Keywords, raw)
				}
			}
		}
	}
	return meta, absSpans
}

func extractGROBIDAuthors(parent *xmlNode) []Creator {
	var out []Creator
	for _, a := range parent.findChildren("author") {
		if pers := a.findChild("persName"); pers != nil {
			var fores []string
			for _, fn := range pers.findChildren("forename") {
				if t := cleanText(fn.innerText()); t != "" {
					fores = append(fores, t)
				}
			}
			sur := ""
			if sn := pers.findChild("surname"); sn != nil {
				sur = cleanText(sn.innerText())
			}
			c := Creator{
				Given:  strings.Join(fores, " "),
				Family: sur,
				Role:   "author",
			}
			for _, idno := range pers.findChildren("idno") {
				if strings.EqualFold(idno.attr("type"), "ORCID") {
					c.ORCID = strings.TrimSpace(idno.innerText())
				}
			}
			if c.Given == "" && c.Family == "" {
				c.Literal = cleanText(pers.innerText())
			}
			if c.Given != "" || c.Family != "" || c.Literal != "" {
				out = append(out, c)
			}
		} else if org := a.findChild("orgName"); org != nil {
			if lit := cleanText(org.innerText()); lit != "" {
				out = append(out, Creator{Literal: lit, Role: "author"})
			}
		}
	}
	return out
}

func extractGROBIDRef(bibl *xmlNode, ordinal int) RefEntry {
	ref := RefEntry{Ordinal: ordinal}
	var authors []Creator
	if analytic := bibl.findChild("analytic"); analytic != nil {
		if t := analytic.findChild("title"); t != nil {
			ref.Title = cleanText(t.innerText())
		}
		authors = extractGROBIDAuthors(analytic)
		for _, idno := range analytic.findChildren("idno") {
			if strings.EqualFold(idno.attr("type"), "DOI") {
				ref.DOI = strings.TrimSpace(idno.innerText())
			}
		}
	}
	if monogr := bibl.findChild("monogr"); monogr != nil {
		if ref.Title == "" {
			if t := monogr.findChild("title"); t != nil {
				ref.Title = cleanText(t.innerText())
			}
		}
		if len(authors) == 0 {
			authors = extractGROBIDAuthors(monogr)
		}
		if imp := monogr.findChild("imprint"); imp != nil {
			if d := imp.findChild("date"); d != nil {
				dateStr := firstNonEmpty(d.attr("when"), cleanText(d.innerText()))
				if y := parseYearPrefix(dateStr); y > 0 {
					ref.Year = &y
				}
			}
		}
	}
	if ref.DOI == "" {
		for _, idno := range bibl.findChildren("idno") {
			if strings.EqualFold(idno.attr("type"), "DOI") {
				ref.DOI = strings.TrimSpace(idno.innerText())
			}
		}
	}
	for _, note := range bibl.findChildren("note") {
		if note.attr("type") == "raw_reference" {
			ref.Raw = cleanText(note.innerText())
			break
		}
	}
	if len(authors) > 0 {
		names := make([]string, 0, len(authors))
		for _, a := range authors {
			if a.Literal != "" {
				names = append(names, a.Literal)
			} else if a.Family != "" && a.Given != "" {
				names = append(names, a.Family+", "+a.Given)
			} else if a.Family != "" {
				names = append(names, a.Family)
			} else if a.Given != "" {
				names = append(names, a.Given)
			}
		}
		ref.Authors = strings.Join(names, "; ")
	}
	if ref.Raw == "" {
		ref.Raw = formatRefFallback(ref)
	}
	return ref
}

func formatRefFallback(ref RefEntry) string {
	var parts []string
	if ref.Authors != "" {
		parts = append(parts, ref.Authors)
	}
	if ref.Year != nil {
		parts = append(parts, fmt.Sprintf("(%d)", *ref.Year))
	}
	if ref.Title != "" {
		parts = append(parts, ref.Title)
	}
	if ref.DOI != "" {
		parts = append(parts, "doi:"+ref.DOI)
	}
	return strings.Join(parts, ". ")
}

func extractTEITable(tbl *xmlNode) (markdown string, plain string) {
	rows := tbl.findChildren("row")
	if len(rows) == 0 {
		p := cleanText(tbl.innerText())
		return p, p
	}
	var grid [][]string
	maxCols := 0
	for _, r := range rows {
		var rowCells []string
		for _, c := range r.findChildren("cell") {
			cellTxt := cleanText(c.innerText())
			rowCells = append(rowCells, cellTxt)
			if colsStr := strings.TrimSpace(c.attr("cols")); colsStr != "" {
				if span, err := strconv.Atoi(colsStr); err == nil && span > 1 {
					for i := 1; i < span; i++ {
						rowCells = append(rowCells, "")
					}
				}
			}
		}
		if len(rowCells) > maxCols {
			maxCols = len(rowCells)
		}
		if len(rowCells) > 0 {
			grid = append(grid, rowCells)
		}
	}
	if len(grid) == 0 || maxCols == 0 {
		return "", ""
	}
	return renderMarkdownTable(grid, maxCols)
}

func renderMarkdownTable(grid [][]string, cols int) (markdown string, plain string) {
	if len(grid) == 0 || cols == 0 {
		return "", ""
	}
	var md strings.Builder
	var pl strings.Builder
	for rIdx, row := range grid {
		padded := make([]string, cols)
		for cIdx := 0; cIdx < cols; cIdx++ {
			if cIdx < len(row) {
				padded[cIdx] = strings.ReplaceAll(row[cIdx], "|", "\\|")
			}
		}
		md.WriteString("| ")
		md.WriteString(strings.Join(padded, " | "))
		md.WriteString(" |\n")
		pl.WriteString(strings.Join(padded, "\t"))
		pl.WriteByte('\n')
		if rIdx == 0 {
			sep := make([]string, cols)
			for i := range sep {
				sep[i] = "---"
			}
			md.WriteString("| ")
			md.WriteString(strings.Join(sep, " | "))
			md.WriteString(" |\n")
		}
	}
	return strings.TrimSpace(md.String()), strings.TrimSpace(pl.String())
}

// Lightweight DOM-like XML node for lossless mixed-content TEI extraction.
type xmlNode struct {
	Name     xml.Name
	Attrs    []xml.Attr
	Text     string
	Children []*xmlNode
}

func parseXMLTree(data []byte) (*xmlNode, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var stack []*xmlNode
	var root *xmlNode

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			node := &xmlNode{Name: t.Name, Attrs: t.Attr}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, node)
			} else {
				root = node
			}
			stack = append(stack, node)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 0 {
				cur := stack[len(stack)-1]
				txt := string(t)
				if len(cur.Children) == 0 {
					cur.Text += txt
				} else {
					cur.Children = append(cur.Children, &xmlNode{Text: txt})
				}
			}
		}
	}
	if root == nil {
		return nil, fmt.Errorf("no root XML element found")
	}
	return root, nil
}

func (n *xmlNode) attr(name string) string {
	for _, a := range n.Attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func (n *xmlNode) findChild(local string) *xmlNode {
	for _, ch := range n.Children {
		if ch.Name.Local == local {
			return ch
		}
	}
	return nil
}

func (n *xmlNode) findChildren(local string) []*xmlNode {
	var out []*xmlNode
	for _, ch := range n.Children {
		if ch.Name.Local == local {
			out = append(out, ch)
		}
	}
	return out
}

func (n *xmlNode) findFirst(local string) *xmlNode {
	for _, ch := range n.Children {
		if ch.Name.Local == local {
			return ch
		}
		if found := ch.findFirst(local); found != nil {
			return found
		}
	}
	return nil
}

func (n *xmlNode) findAll(local string) []*xmlNode {
	var out []*xmlNode
	for _, ch := range n.Children {
		if ch.Name.Local == local {
			out = append(out, ch)
		}
		if len(ch.Children) > 0 {
			out = append(out, ch.findAll(local)...)
		}
	}
	return out
}

func (n *xmlNode) innerText() string {
	var b strings.Builder
	writeNodeText(&b, n)
	return b.String()
}

func writeNodeText(b *strings.Builder, n *xmlNode) {
	if n.Name.Local == "ref" && n.attr("type") == "foot" {
		if strings.HasPrefix(strings.TrimSpace(n.Text), "foot_") && len(n.Children) == 0 {
			return
		}
	}
	if n.Text != "" {
		b.WriteString(n.Text)
	}
	for _, ch := range n.Children {
		if (ch.Name.Local == "s" || ch.Name.Local == "p" || ch.Name.Local == "label") && b.Len() > 0 {
			last := b.String()[b.Len()-1]
			if last != ' ' && last != '\n' && last != '\t' {
				b.WriteByte(' ')
			}
		}
		writeNodeText(b, ch)
	}
}

func cleanText(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func nonEmpty(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

func copySlice(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}

func parseYearPrefix(s string) int {
	s = strings.TrimSpace(s)
	if len(s) < 4 {
		return 0
	}
	y, err := strconv.Atoi(s[:4])
	if err != nil || y < 1000 || y > 2999 {
		return 0
	}
	return y
}
