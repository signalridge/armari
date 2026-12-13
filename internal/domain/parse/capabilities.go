package parse

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// Capability discovery.
//
// None of the services publishes a machine-readable feature list. What they do
// reveal is limited and differs per engine, so armari combines two sources:
//
//   - the probe: GROBID answers /api/version, Docling /version, MinerU's
//     /openapi.json tells the API generation (2.x-3.x /file_parse, 4.x
//     /v1/file_parse) and PaddleX serving's /openapi.json names the pipeline by
//     its routes (/restructure-pages) and request fields (useLayoutDetection,
//     useTableRecognition); a PaddleX service has no version endpoint at all;
//   - static knowledge per engine: what the adapter extracts from that engine's
//     output (docs/subsystems/parse-fields.md is the source of truth).
//
// ServiceCapabilities is the merge of both, shown in Settings. It is
// informational: no stage routes by it.

// Feature keys a parser service can list in model.ServiceCapabilities.Provides. They
// name what armari gets from the engine after conversion to DocJSON (see
// docs/subsystems/parse-fields.md), not what the engine could do in general.
const (
	CapMetadata      = "metadata"       // bibliographic header: title, DOI, venue, year
	CapAuthors       = "authors"        // author names (ORCID when the engine reads it)
	CapAbstract      = "abstract"       // abstract text
	CapReferences    = "references"     // parsed reference entries (title, authors, year, DOI)
	CapReferencesRaw = "references_raw" // reference strings or blocks without parsing
	CapSections      = "sections"       // headings with levels and a section path
	CapTables        = "tables"         // tables as Markdown
	CapFormulasLaTeX = "formulas_latex" // formulas recognised as LaTeX
	CapFormulas      = "formulas"       // formula blocks located, text as found in the PDF
	CapFigures       = "figures"        // figure blocks with captions
	CapCode          = "code"           // code and algorithm blocks
	CapCharts        = "charts"         // chart blocks, with data when the engine reads it
	CapFootnotes     = "footnotes"      // footnote blocks
	CapOCR           = "ocr"            // reads scanned pages without a text layer
)

// Coordinate quality values of ServiceCapabilities.Coords.
const (
	CoordsBlock    = "block"    // one box per layout block
	CoordsSentence = "sentence" // one box per sentence or line
)

// Sources of model.ServiceCapabilities: how the list was obtained.
const (
	CapSourceStatic = "static" // armari's knowledge of the engine; the service did not say
	CapSourceProbe  = "probe"  // read from the service's own responses
)

// StaticServiceCapabilities returns what the adapter of service extracts, from
// armari's own knowledge of the engine. mode is the service mode (cloud or
// local), version the version string the probe read ("" when unknown).
func StaticServiceCapabilities(service ServiceKind, mode, version string, opts PaddleOCROptions) model.ServiceCapabilities {
	caps := model.ServiceCapabilities{Engine: string(service), Source: CapSourceStatic}
	switch service {
	case ServiceGROBID:
		caps.Provides = []string{
			CapMetadata, CapAuthors, CapAbstract, CapReferences,
			CapReferencesRaw, CapSections, CapTables, CapFormulas,
			CapFigures, CapFootnotes,
		}
		caps.Coords = CoordsSentence
	case ServiceDocling:
		caps.Provides = []string{
			CapSections, CapTables, CapFormulas, CapFigures,
			CapCode, CapFootnotes, CapReferencesRaw, CapOCR,
		}
		caps.Coords = CoordsBlock
	case ServiceMinerU:
		caps.Provides = []string{
			CapSections, CapTables, CapFormulasLaTeX, CapFigures,
			CapFootnotes, CapOCR,
		}
		caps.Coords = CoordsBlock
		// code and algorithm blocks arrived with the 2.5 VLM backend, charts
		// with 3.x; the 4.x line and the cloud (VLM) have both.
		major, minor, ok := parseSemverPrefix(version)
		switch {
		case mode == ServiceModeCloud, strings.HasPrefix(version, "file-parse/"):
			caps.Provides = append(caps.Provides, CapCode, CapCharts)
		case ok && major >= 3:
			caps.Provides = append(caps.Provides, CapCode, CapCharts)
		case ok && major == 2 && minor >= 5:
			caps.Provides = append(caps.Provides, CapCode)
		}
		caps.Languages = "multilingual OCR"
	case ServicePaddleOCR:
		caps.Provides = []string{
			CapAbstract, CapReferencesRaw, CapSections, CapTables,
			CapFormulasLaTeX, CapFigures, CapCode, CapFootnotes, CapOCR,
		}
		if opts.ChartRecognition {
			caps.Provides = append(caps.Provides, CapCharts)
		}
		caps.Coords = CoordsBlock
		caps.Languages = "109 languages (PaddleOCR-VL)"
	}
	return caps
}

// parseSemverPrefix reads "major.minor" from the start of v ("2.7.6", "3.4.5").
func parseSemverPrefix(v string) (major, minor int, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(v), ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	ma, err1 := strconv.Atoi(parts[0])
	mi, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return ma, mi, true
}

// paddleOpenAPI is the part of a PaddleX serving /openapi.json that names the
// pipeline: FastAPI publishes every route and the request model fields.
type paddleOpenAPI struct {
	Paths      map[string]json.RawMessage `json:"paths"`
	Components struct {
		Schemas map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"schemas"`
	} `json:"components"`
}

// paddlePipelineFromOpenAPI names the pipeline behind a PaddleX serving address
// from its OpenAPI document: "paddleocr-vl", "pp-structurev3" or "" when the
// routes and fields match neither. fields are the request fields of the
// layout-parsing route (useChartRecognition, restructurePages, ...).
func paddlePipelineFromOpenAPI(raw []byte) (pipeline string, fields map[string]bool) {
	var doc paddleOpenAPI
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&doc); err != nil {
		return "", nil
	}
	if _, ok := doc.Paths["/layout-parsing"]; !ok {
		return "", nil
	}
	fields = map[string]bool{}
	for name, sch := range doc.Components.Schemas {
		if !strings.Contains(name, "InferRequest") {
			continue
		}
		for f := range sch.Properties {
			fields[f] = true
		}
	}
	_, restructure := doc.Paths["/restructure-pages"]
	switch {
	case fields["useLayoutDetection"] || restructure:
		return "paddleocr-vl", fields
	case fields["useTableRecognition"] || fields["useRegionDetection"]:
		return "pp-structurev3", fields
	}
	return "", fields
}

// paddleCapabilities refines the static PaddleOCR capabilities of a
// self-hosted service with what its probe read: pipeline is the version string
// ("paddleocr-vl", "pp-structurev3", anything else when unknown) and fields the
// request fields of its layout-parsing route (nil when not read). Charts are
// listed only when chart recognition is on and the service accepts the field.
func paddleCapabilities(pipeline string, fields map[string]bool, opts PaddleOCROptions) model.ServiceCapabilities {
	caps := StaticServiceCapabilities(ServicePaddleOCR, "", "", opts)
	if pipeline != "paddleocr-vl" && pipeline != "pp-structurev3" {
		return caps
	}
	caps.Engine = pipeline
	caps.Source = CapSourceProbe
	if pipeline == "pp-structurev3" {
		// Same layout classes (PP-DocLayout_plus-L has abstract, reference,
		// algorithm...), but the text is read by PP-OCR, not by the VLM.
		caps.Languages = "multilingual OCR (PP-OCRv5)"
	}
	if fields != nil && !fields["useChartRecognition"] {
		caps.Provides = slices.DeleteFunc(caps.Provides, func(f string) bool { return f == CapCharts })
	}
	return caps
}

// paddleCloudCapabilities states what the AI Studio model delivers.
func paddleCloudCapabilities(modelName string, opts PaddleOCROptions) model.ServiceCapabilities {
	caps := StaticServiceCapabilities(ServicePaddleOCR, ServiceModeCloud, "", opts)
	caps.Model = modelName
	caps.Engine = "paddleocr-vl"
	if strings.Contains(strings.ToLower(modelName), "structure") {
		caps.Engine = "pp-structurev3"
		caps.Languages = "multilingual OCR (PP-OCRv5)"
	}
	return caps
}

// capsEqual reports whether two capability statements are the same, so a probe
// that reads the same answer does not count as a status change.
func capsEqual(a, b *model.ServiceCapabilities) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Engine == b.Engine && a.Model == b.Model && a.Coords == b.Coords &&
		a.Languages == b.Languages && a.Source == b.Source && slices.Equal(a.Provides, b.Provides)
}
