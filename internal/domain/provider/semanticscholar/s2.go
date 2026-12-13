// Package semanticscholar defines the upstream wire types for the Semantic
// Scholar Academic Graph API.
package semanticscholar

import (
	"strings"

	"github.com/signalridge/armari/internal/domain/ident"
)

// DefaultBaseURL is the default Semantic Scholar Graph API base URL.
const DefaultBaseURL = "https://api.semanticscholar.org/graph/v1"

// SearchResponse is the envelope returned by Semantic Scholar /paper/search.
type SearchResponse struct {
	Total int     `json:"total"`
	Data  []Paper `json:"data"`
}

// Paper models a Semantic Scholar paper record across search, lookup, and
// citation-graph endpoints.
type Paper struct {
	PaperID          string            `json:"paperId"`
	URL              string            `json:"url"`
	Title            string            `json:"title"`
	Abstract         string            `json:"abstract"`
	Venue            string            `json:"venue"`
	Year             *int              `json:"year"`
	PublicationDate  string            `json:"publicationDate"`
	CitationCount    *int              `json:"citationCount"`
	IsOpenAccess     bool              `json:"isOpenAccess"`
	PublicationTypes []string          `json:"publicationTypes"`
	PublicationVenue *PublicationVenue `json:"publicationVenue"`
	Journal          *Journal          `json:"journal"`
	Authors          []Author          `json:"authors"`
	ExternalIDs      *ExternalIDs      `json:"externalIds"`
	OpenAccessPDF    *OpenAccessPDF    `json:"openAccessPdf"`
}

// PublicationVenue models the publicationVenue object on a Paper.
type PublicationVenue struct {
	Name           string   `json:"name"`
	Type           string   `json:"type"`
	AlternateNames []string `json:"alternate_names"`
}

// Journal models journal metadata on a Paper.
type Journal struct {
	Name   string `json:"name"`
	Volume string `json:"volume"`
	Pages  string `json:"pages"`
}

// Author models an author entry on a Paper.
type Author struct {
	AuthorID string `json:"authorId"`
	Name     string `json:"name"`
}

// ExternalIDs holds cross-provider identifiers on a Paper.
type ExternalIDs struct {
	DOI    string `json:"DOI"`
	ArXiv  string `json:"ArXiv"`
	PubMed string `json:"PubMed"`
	DBLP   string `json:"DBLP"`
}

// OpenAccessPDF holds an open-access PDF link on a Paper.
type OpenAccessPDF struct {
	URL    string `json:"url"`
	Status string `json:"status"`
}

// RefItem models one outgoing reference edge returned by /paper/{id}/references.
type RefItem struct {
	Contexts      []string `json:"contexts"`
	Intents       []string `json:"intents"`
	IsInfluential bool     `json:"isInfluential"`
	CitedPaper    *Paper   `json:"citedPaper"`
}

// CiteItem models one incoming citation edge returned by /paper/{id}/citations.
type CiteItem struct {
	Contexts      []string `json:"contexts"`
	Intents       []string `json:"intents"`
	IsInfluential bool     `json:"isInfluential"`
	CitingPaper   *Paper   `json:"citingPaper"`
}

// RefsResponse is the envelope returned by /paper/{id}/references.
type RefsResponse struct {
	Data []RefItem `json:"data"`
}

// CitesResponse is the envelope returned by /paper/{id}/citations.
type CitesResponse struct {
	Data []CiteItem `json:"data"`
}

// MapType maps Semantic Scholar publication metadata to Armari's canonical
// paper type and preprint flag.
func MapType(pubTypes []string, pubVenue *PublicationVenue, venue, journalName, doi string) (string, bool) {
	if ident.IsPreprintDOI(doi) || ident.IsPreprintVenue(venue) || ident.IsPreprintVenue(journalName) {
		return "preprint", true
	}
	if pubVenue != nil {
		if ident.IsPreprintVenue(pubVenue.Name) {
			return "preprint", true
		}
		switch strings.ToLower(strings.TrimSpace(pubVenue.Type)) {
		case "conference":
			return "conference", false
		case "journal":
			return "article", false
		}
	}
	for _, pt := range pubTypes {
		switch strings.ToLower(strings.TrimSpace(pt)) {
		case "conference":
			return "conference", false
		case "journalarticle":
			return "article", false
		case "book":
			return "book", false
		}
	}
	if strings.TrimSpace(venue) == "" {
		return "preprint", true
	}
	return "article", false
}
