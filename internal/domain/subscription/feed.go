package subscription

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/html/charset"

	"github.com/signalridge/armari/internal/domain/ident"
)

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

// ParseFeed parses RSS 2.0, RSS 1.0 (RDF) or Atom 1.0 XML bytes into normalized FeedEntryDraft items.
func ParseFeed(data []byte, sourceURL string) ([]FeedEntryDraft, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty feed document", ErrInvalidInput)
	}

	rootName, err := sniffRootElement(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid feed XML: %v", ErrInvalidInput, err)
	}

	switch strings.ToLower(rootName) {
	case "rss", "rdf":
		return parseRSS(trimmed, sourceURL)
	case "feed":
		return parseAtom(trimmed, sourceURL)
	default:
		return nil, fmt.Errorf("%w: unsupported feed root element %q", ErrInvalidInput, rootName)
	}
}

// newFeedDecoder returns an XML decoder that also reads feeds declaring a
// non-UTF-8 encoding.
func newFeedDecoder(data []byte) *xml.Decoder {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.CharsetReader = charset.NewReaderLabel
	return dec
}

func sniffRootElement(data []byte) (string, error) {
	dec := newFeedDecoder(data)
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name.Local, nil
		}
	}
}

type rssDoc struct {
	Channel struct {
		Title string    `xml:"title"`
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
	// RSS 1.0 (RDF) lists items next to the channel instead of inside it.
	Items []rssItem `xml:"item"`
}

type rssItem struct {
	GUID        string `xml:"guid"`
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	Author      string `xml:"author"`
	Creator     string `xml:"creator"`
	PubDate     string `xml:"pubDate"`
	DCDate      string `xml:"date"`
	Identifier  string `xml:"identifier"`
	PrismDOI    string `xml:"doi"`
}

func parseRSS(data []byte, sourceURL string) ([]FeedEntryDraft, error) {
	var doc rssDoc
	if err := newFeedDecoder(data).Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: parse RSS: %v", ErrInvalidInput, err)
	}
	items := append(doc.Channel.Items, doc.Items...)
	out := make([]FeedEntryDraft, 0, len(items))
	for _, it := range items {
		title := cleanText(it.Title)
		link := strings.TrimSpace(it.Link)
		extID := strings.TrimSpace(it.GUID)
		if extID == "" {
			extID = link
		}
		if extID == "" {
			extID = title
		}
		if extID == "" {
			continue
		}
		abstract := cleanText(it.Description)
		var authors []string
		for _, rawAuth := range []string{it.Creator, it.Author} {
			if a := cleanText(rawAuth); a != "" {
				authors = append(authors, a)
			}
		}
		pubAt, year := parseFeedDate(firstNonEmpty(it.PubDate, it.DCDate))
		doi, arxiv := extractIdentifiers([]string{it.PrismDOI, it.Identifier, link, extID}, abstract)
		rawBytes, _ := json.Marshal(map[string]any{
			"guid":    extID,
			"title":   title,
			"link":    link,
			"feedUrl": sourceURL,
		})
		out = append(out, FeedEntryDraft{
			ExternalID:  extID,
			Title:       title,
			Abstract:    abstract,
			Authors:     authors,
			Year:        year,
			PublishedAt: pubAt,
			Venue:       cleanText(doc.Channel.Title),
			DOI:         doi,
			ArXivID:     arxiv,
			URL:         link,
			Source:      "rss",
			RawJSON:     string(rawBytes),
		})
	}
	return out, nil
}

type atomFeed struct {
	Title   string      `xml:"title"`
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID        string       `xml:"id"`
	Title     string       `xml:"title"`
	Summary   string       `xml:"summary"`
	Content   string       `xml:"content"`
	Published string       `xml:"published"`
	Updated   string       `xml:"updated"`
	Links     []atomLink   `xml:"link"`
	Authors   []atomAuthor `xml:"author"`
	DOI       string       `xml:"doi"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type atomAuthor struct {
	Name string `xml:"name"`
}

func parseAtom(data []byte, sourceURL string) ([]FeedEntryDraft, error) {
	var feed atomFeed
	if err := newFeedDecoder(data).Decode(&feed); err != nil {
		return nil, fmt.Errorf("%w: parse Atom: %v", ErrInvalidInput, err)
	}
	out := make([]FeedEntryDraft, 0, len(feed.Entries))
	for _, en := range feed.Entries {
		title := cleanText(en.Title)
		var link, pdfURL string
		for _, l := range en.Links {
			href := strings.TrimSpace(l.Href)
			if href == "" {
				continue
			}
			if strings.EqualFold(l.Type, "application/pdf") {
				pdfURL = href
				continue
			}
			if link == "" || l.Rel == "" || strings.EqualFold(l.Rel, "alternate") {
				link = href
			}
		}
		extID := strings.TrimSpace(en.ID)
		if extID == "" {
			extID = link
		}
		if extID == "" {
			extID = title
		}
		if extID == "" {
			continue
		}
		abstract := cleanText(firstNonEmpty(en.Summary, en.Content))
		authors := make([]string, 0, len(en.Authors))
		for _, a := range en.Authors {
			if name := cleanText(a.Name); name != "" {
				authors = append(authors, name)
			}
		}
		pubAt, year := parseFeedDate(firstNonEmpty(en.Published, en.Updated))
		doi, arxiv := extractIdentifiers([]string{en.DOI, link, extID}, abstract)
		rawBytes, _ := json.Marshal(map[string]any{
			"id":      extID,
			"title":   title,
			"link":    link,
			"pdfUrl":  pdfURL,
			"feedUrl": sourceURL,
		})
		out = append(out, FeedEntryDraft{
			ExternalID:  extID,
			Title:       title,
			Abstract:    abstract,
			Authors:     authors,
			Year:        year,
			PublishedAt: pubAt,
			Venue:       cleanText(feed.Title),
			DOI:         doi,
			ArXivID:     arxiv,
			URL:         link,
			PDFURL:      pdfURL,
			Source:      "atom",
			RawJSON:     string(rawBytes),
		})
	}
	return out, nil
}

func cleanText(raw string) string {
	noTags := htmlTagRe.ReplaceAllString(raw, " ")
	unescaped := html.UnescapeString(noTags)
	return strings.Join(strings.Fields(strings.TrimSpace(unescaped)), " ")
}

func parseFeedDate(raw string) (*int64, *int) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	layouts := []string{
		time.RFC3339,
		time.RFC3339Nano,
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
		"Mon, 2 Jan 2006 15:04 -0700",
		"Mon, 2 Jan 2006 15:04 MST",
		"2 Jan 2006 15:04:05 -0700",
		"2 Jan 2006 15:04:05 MST",
		"Mon, 2 Jan 2006",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04Z07:00",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			ms := t.UnixMilli()
			y := t.Year()
			return &ms, &y
		}
	}
	return nil, nil
}

// extractIdentifiers returns the DOI and arXiv ID of a feed entry. ids are fields
// that identify the entry itself (identifier elements, link, GUID); prose is only
// used when it names exactly one DOI, because abstracts can cite other papers.
func extractIdentifiers(ids []string, prose string) (doi, arxiv string) {
	for _, v := range ids {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		fromURL := ident.ExtractURLIdentifiers(v)
		if doi == "" {
			doi = fromURL.DOI
		}
		if doi == "" {
			if d, ok := ident.NormalizeDOI(v); ok {
				doi = d
			}
		}
		if arxiv == "" {
			arxiv = fromURL.ArXivID
		}
		if arxiv == "" {
			if a, _, ok := ident.NormalizeArXiv(v); ok {
				arxiv = a
			}
		}
	}
	if doi == "" {
		if dois := ident.FindDOIs(prose); len(dois) == 1 {
			doi = dois[0]
		}
	}
	if arxiv == "" {
		if a, _, ok := ident.NormalizeArXiv(prose); ok {
			arxiv = a
		}
	}
	return doi, arxiv
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
