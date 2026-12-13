// Package arxiv defines the upstream Atom XML wire types and feed parser for
// the arXiv Export API.
package arxiv

import (
	"encoding/xml"
	"strings"
)

// DefaultBaseURL is the default arXiv Atom query API URL.
const DefaultBaseURL = "https://export.arxiv.org/api/query"

// Feed is the root Atom feed returned by the arXiv query API.
type Feed struct {
	Entries []Entry `xml:"entry"`
}

// Entry models one <entry> element in an arXiv Atom feed.
type Entry struct {
	ID              string     `xml:"id"`
	Title           string     `xml:"title"`
	Summary         string     `xml:"summary"`
	Published       string     `xml:"published"`
	Authors         []Author   `xml:"author"`
	DOI             string     `xml:"http://arxiv.org/schemas/atom doi"`
	JournalRef      string     `xml:"http://arxiv.org/schemas/atom journal_ref"`
	PrimaryCategory Category   `xml:"http://arxiv.org/schemas/atom primary_category"`
	Categories      []Category `xml:"category"`
	Links           []Link     `xml:"link"`
}

// Author models an Atom <author> element.
type Author struct {
	Name string `xml:"name"`
}

// Category models an Atom or arXiv <category> element.
type Category struct {
	Term string `xml:"term,attr"`
}

// Link models an Atom <link> element.
type Link struct {
	Href  string `xml:"href,attr"`
	Rel   string `xml:"rel,attr"`
	Title string `xml:"title,attr"`
	Type  string `xml:"type,attr"`
}

// ParseFeed unmarshals an arXiv Atom XML payload, filtering out error sentinel
// entries and empty records.
func ParseFeed(data []byte) ([]Entry, error) {
	var feed Feed
	if err := xml.Unmarshal(data, &feed); err != nil {
		return nil, err
	}
	var out []Entry
	for _, e := range feed.Entries {
		// arXiv encodes API errors as an <entry> whose <id> points to api/errors#.
		if strings.Contains(e.ID, "/api/errors#") {
			continue
		}
		if strings.TrimSpace(e.Title) == "" && strings.TrimSpace(e.ID) == "" {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}
