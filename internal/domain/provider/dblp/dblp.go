// Package dblp defines the upstream wire types and polymorphic field decoders
// for the DBLP Publication Search API.
package dblp

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
)

var disambigRe = regexp.MustCompile(`\s+\d{4}$`)

// DefaultBaseURL is the default DBLP Publication Search API URL.
const DefaultBaseURL = "https://dblp.org/search/publ/api"

// Response is the envelope returned by the DBLP publication search API.
type Response struct {
	Result struct {
		Hits struct {
			Hit []Hit `json:"hit"`
		} `json:"hits"`
	} `json:"result"`
}

// Hit wraps a single DBLP search hit.
type Hit struct {
	Info Info `json:"info"`
}

// Info holds the publication metadata fields inside a DBLP Hit.
type Info struct {
	Title   string          `json:"title"`
	Authors AuthorsWrap     `json:"authors"`
	Venue   json.RawMessage `json:"venue"`
	Volume  string          `json:"volume"`
	Number  string          `json:"number"`
	Pages   string          `json:"pages"`
	Year    string          `json:"year"`
	Type    string          `json:"type"`
	Key     string          `json:"key"`
	DOI     string          `json:"doi"`
	EE      json.RawMessage `json:"ee"`
	URL     string          `json:"url"`
}

// AuthorsWrap wraps DBLP's polymorphic author field (array, object, or string).
type AuthorsWrap struct {
	Author json.RawMessage `json:"author"`
}

// AuthorObj models one DBLP author object.
type AuthorObj struct {
	PID  string `json:"@pid"`
	Text string `json:"text"`
}

// ParseAuthorObjects decodes DBLP's polymorphic author field into a slice of
// AuthorObj values.
func ParseAuthorObjects(raw json.RawMessage) []AuthorObj {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var objs []AuthorObj
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &objs); err != nil {
			// Fallback: array of plain strings (reset objs because failed Unmarshal may pre-populate empty elements).
			objs = nil
			var strs []string
			if err2 := json.Unmarshal(trimmed, &strs); err2 == nil {
				objs = make([]AuthorObj, 0, len(strs))
				for _, s := range strs {
					objs = append(objs, AuthorObj{Text: s})
				}
			}
		}
	case '{':
		var single AuthorObj
		if err := json.Unmarshal(trimmed, &single); err == nil {
			objs = append(objs, single)
		}
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			objs = append(objs, AuthorObj{Text: s})
		}
	}
	return objs
}

// ParseStringOrSlice decodes a DBLP field that may be either a JSON string or
// a JSON array of strings, joining non-empty array elements with ", ".
func ParseStringOrSlice(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	if trimmed[0] == '[' {
		var arr []string
		if err := json.Unmarshal(trimmed, &arr); err == nil && len(arr) > 0 {
			return strings.Join(arr, ", ")
		}
	}
	return ""
}

// ParseAuthors decodes DBLP's polymorphic author field into normalized
// model.Creator values, stripping DBLP's trailing 4-digit disambiguation tags.
func ParseAuthors(raw json.RawMessage) []model.Creator {
	objs := ParseAuthorObjects(raw)
	var creators []model.Creator
	for _, a := range objs {
		name := provider.CleanText(a.Text)
		name = disambigRe.ReplaceAllString(name, "")
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		creators = append(creators, provider.SplitAuthorName(name, ""))
	}
	return creators
}

// CleanTitle cleans HTML entities/whitespace and strips trailing DBLP periods.
func CleanTitle(raw string) string {
	t := provider.CleanText(raw)
	t = strings.TrimSuffix(t, ".")
	return strings.TrimSpace(t)
}

// MapType maps a DBLP publication type, venue, and record key to Armari's
// canonical paper type and preprint flag.
func MapType(dblpType, venue, key string) (string, bool) {
	if strings.EqualFold(venue, "CoRR") || strings.HasPrefix(key, "journals/corr/") {
		return "preprint", true
	}
	lower := strings.ToLower(strings.TrimSpace(dblpType))
	switch {
	case strings.Contains(lower, "conference") || strings.Contains(lower, "workshop"):
		return "conference", false
	case strings.Contains(lower, "journal"):
		return "article", false
	case strings.Contains(lower, "book") && strings.Contains(lower, "part"):
		return "chapter", false
	case strings.Contains(lower, "book") || strings.Contains(lower, "reference"):
		return "book", false
	case strings.Contains(lower, "informal") || strings.Contains(lower, "withdrawn"):
		return "preprint", true
	default:
		return "other", false
	}
}
