package pdftext

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"

	"github.com/ledongthuc/pdf"
)

const maxCatalogXMPBytes = 512 << 10 // 512 KiB bound for Catalog XMP stream reads.

// extractCatalogXMP reads and parses the PDF Catalog's /Metadata XMP packet.
// Returns nil if no Catalog /Metadata stream exists or parsing fails.
func extractCatalogXMP(path string) (meta *XMPMetadata) {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	defer func() {
		if recover() != nil {
			meta = nil
		}
	}()

	f, r, err := pdf.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	root := r.Trailer().Key("Root")
	if root.IsNull() {
		return nil
	}
	md := root.Key("Metadata")
	if md.IsNull() {
		return nil
	}
	rc := md.Reader()
	if rc == nil {
		return nil
	}
	defer func() { _ = rc.Close() }()

	raw, err := io.ReadAll(io.LimitReader(rc, maxCatalogXMPBytes))
	if err != nil || len(raw) == 0 {
		return nil
	}
	return parseXMPPacket(raw)
}

// parseXMPPacket parses RDF/XML XMP bytes from a PDF Catalog metadata stream.
func parseXMPPacket(raw []byte) *XMPMetadata {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	// Strip <?xpacket ...?> processing instructions if XML decoder dislikes leading/trailing PIs,
	// or start directly at <x:xmpmeta / <rdf:RDF.
	if idx := bytes.Index(trimmed, []byte("<x:xmpmeta")); idx >= 0 {
		trimmed = trimmed[idx:]
	} else if idx := bytes.Index(trimmed, []byte("<rdf:RDF")); idx >= 0 {
		trimmed = trimmed[idx:]
	}
	if end := bytes.Index(trimmed, []byte("</x:xmpmeta>")); end >= 0 {
		trimmed = trimmed[:end+len("</x:xmpmeta>")]
	} else if end := bytes.Index(trimmed, []byte("</rdf:RDF>")); end >= 0 {
		trimmed = trimmed[:end+len("</rdf:RDF>")]
	}

	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	dec.Strict = false

	var out XMPMetadata
	var stack []string
	var curText strings.Builder
	inLi := false
	inTitle := false
	inCreator := false
	inSubject := false
	inDesc := false
	inIdent := false
	inDate := false
	inDOI := false
	inArXiv := false

	addUnique := func(dst *[]string, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		for _, existing := range *dst {
			if existing == val {
				return
			}
		}
		*dst = append(*dst, val)
	}

	localLower := func(n xml.Name) string {
		if n.Space != "" {
			return strings.ToLower(n.Space) + ":" + strings.ToLower(n.Local)
		}
		return strings.ToLower(n.Local)
	}
	isNS := func(n xml.Name, nsPart, local string) bool {
		if !strings.EqualFold(n.Local, local) {
			return false
		}
		sp := strings.ToLower(n.Space)
		return sp == "" || strings.Contains(sp, nsPart)
	}

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			stack = append(stack, name)

			// Check attributes on Description or similar elements (short-form RDF).
			for _, attr := range t.Attr {
				al := strings.ToLower(attr.Name.Local)
				as := strings.ToLower(attr.Name.Space)
				val := strings.TrimSpace(attr.Value)
				if val == "" {
					continue
				}
				switch {
				case al == "doi" && (strings.Contains(as, "prism") || strings.Contains(as, "pdfx") || strings.Contains(as, "crossmark") || strings.Contains(as, "dc") || as == ""):
					if out.DOI == "" {
						out.DOI = val
					}
					addUnique(&out.Identifiers, val)
				case (al == "arxiv_id" || al == "arxivid") && val != "":
					if out.ArXivID == "" {
						out.ArXivID = val
					}
					addUnique(&out.Identifiers, val)
				case al == "identifier" && strings.Contains(as, "elements/1.1"):
					addUnique(&out.Identifiers, val)
				case al == "title" && strings.Contains(as, "elements/1.1") && out.Title == "":
					out.Title = val
				case al == "creator" && strings.Contains(as, "elements/1.1"):
					addUnique(&out.Authors, val)
				case (al == "publicationdate" || al == "coverdate") && strings.Contains(as, "prism") && out.Date == "":
					out.Date = val
				}
			}

			switch {
			case isNS(t.Name, "elements/1.1", "title") || localLower(t.Name) == "dc:title":
				inTitle = true
				curText.Reset()
			case isNS(t.Name, "elements/1.1", "creator") || localLower(t.Name) == "dc:creator":
				inCreator = true
				curText.Reset()
			case isNS(t.Name, "elements/1.1", "subject") || localLower(t.Name) == "dc:subject":
				inSubject = true
				curText.Reset()
			case isNS(t.Name, "elements/1.1", "description") || localLower(t.Name) == "dc:description":
				inDesc = true
				curText.Reset()
			case isNS(t.Name, "elements/1.1", "identifier") || localLower(t.Name) == "dc:identifier":
				inIdent = true
				curText.Reset()
			case isNS(t.Name, "elements/1.1", "date") || localLower(t.Name) == "dc:date" ||
				((name == "publicationdate" || name == "coverdate") && strings.Contains(strings.ToLower(t.Name.Space), "prism")):
				inDate = true
				curText.Reset()
			case name == "doi":
				inDOI = true
				curText.Reset()
			case name == "arxiv_id" || name == "arxivid":
				inArXiv = true
				curText.Reset()
			case name == "li":
				inLi = true
				curText.Reset()
			}

		case xml.CharData:
			if inLi || inTitle || inCreator || inSubject || inDesc || inIdent || inDate || inDOI || inArXiv {
				curText.Write(t)
			}

		case xml.EndElement:
			name := strings.ToLower(t.Name.Local)
			txt := strings.TrimSpace(curText.String())
			if name == "li" {
				if txt != "" {
					switch {
					case inTitle && out.Title == "":
						out.Title = txt
					case inCreator:
						addUnique(&out.Authors, txt)
					case inSubject:
						addUnique(&out.Subjects, txt)
					case inDesc && out.Description == "":
						out.Description = txt
					case inIdent:
						addUnique(&out.Identifiers, txt)
					case inDate && out.Date == "":
						out.Date = txt
					}
				}
				inLi = false
				curText.Reset()
			} else {
				switch {
				case isNS(t.Name, "elements/1.1", "title") || localLower(t.Name) == "dc:title":
					if out.Title == "" && txt != "" {
						out.Title = txt
					}
					inTitle = false
				case isNS(t.Name, "elements/1.1", "creator") || localLower(t.Name) == "dc:creator":
					if len(out.Authors) == 0 && txt != "" {
						addUnique(&out.Authors, txt)
					}
					inCreator = false
				case isNS(t.Name, "elements/1.1", "subject") || localLower(t.Name) == "dc:subject":
					if txt != "" {
						addUnique(&out.Subjects, txt)
					}
					inSubject = false
				case isNS(t.Name, "elements/1.1", "description") || localLower(t.Name) == "dc:description":
					if out.Description == "" && txt != "" {
						out.Description = txt
					}
					inDesc = false
				case isNS(t.Name, "elements/1.1", "identifier") || localLower(t.Name) == "dc:identifier":
					if txt != "" {
						addUnique(&out.Identifiers, txt)
					}
					inIdent = false
				case isNS(t.Name, "elements/1.1", "date") || localLower(t.Name) == "dc:date" ||
					((name == "publicationdate" || name == "coverdate") && strings.Contains(strings.ToLower(t.Name.Space), "prism")):
					if out.Date == "" && txt != "" {
						out.Date = txt
					}
					inDate = false
				case name == "doi":
					if out.DOI == "" && txt != "" {
						out.DOI = txt
					}
					if txt != "" {
						addUnique(&out.Identifiers, txt)
					}
					inDOI = false
				case name == "arxiv_id" || name == "arxivid":
					if out.ArXivID == "" && txt != "" {
						out.ArXivID = txt
					}
					if txt != "" {
						addUnique(&out.Identifiers, txt)
					}
					inArXiv = false
				}
				curText.Reset()
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}

	if out.Title == "" && len(out.Authors) == 0 && out.DOI == "" && out.ArXivID == "" &&
		out.Description == "" && len(out.Subjects) == 0 && len(out.Identifiers) == 0 && out.Date == "" {
		return nil
	}
	return &out
}
