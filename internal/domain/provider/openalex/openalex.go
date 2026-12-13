// Package openalex defines the upstream wire types and stateless response
// helpers for the OpenAlex Works API.
package openalex

import (
	"sort"
	"strings"
	"unicode"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/provider"
)

// DefaultBaseURL is the default OpenAlex Works API base URL.
const DefaultBaseURL = "https://api.openalex.org"

// ListResponse is the envelope returned by OpenAlex /works list queries.
type ListResponse struct {
	Results []Work `json:"results"`
}

// Work models an OpenAlex work record as returned by /works endpoints.
type Work struct {
	ID                    string           `json:"id"`
	DOI                   string           `json:"doi"`
	Title                 string           `json:"title"`
	DisplayName           string           `json:"display_name"`
	PublicationYear       *int             `json:"publication_year"`
	PublicationDate       string           `json:"publication_date"`
	Language              string           `json:"language"`
	Type                  string           `json:"type"`
	CitedByCount          *int             `json:"cited_by_count"`
	ReferencedWorks       []string         `json:"referenced_works"`
	IDs                   IDs              `json:"ids"`
	PrimaryLocation       *Location        `json:"primary_location"`
	BestOALocation        *Location        `json:"best_oa_location"`
	OpenAccess            *OA              `json:"open_access"`
	Biblio                *Biblio          `json:"biblio"`
	Authorships           []Author         `json:"authorships"`
	AbstractInvertedIndex map[string][]int `json:"abstract_inverted_index"`
}

// IDs holds canonical external identifiers attached to an OpenAlex work.
type IDs struct {
	OpenAlex string `json:"openalex"`
	DOI      string `json:"doi"`
	PMID     string `json:"pmid"`
	ArXiv    string `json:"arxiv"`
}

// Location models a primary or open-access location on an OpenAlex work.
type Location struct {
	IsOA          bool    `json:"is_oa"`
	LandingURL    string  `json:"landing_page_url"`
	PDFURL        string  `json:"pdf_url"`
	RawSourceName string  `json:"raw_source_name"`
	Source        *Source `json:"source"`
}

// Source identifies the publication venue or repository of a Location.
type Source struct {
	DisplayName      string `json:"display_name"`
	HostOrganization string `json:"host_organization_name"`
	Type             string `json:"type"`
}

// OA records open-access status and URL metadata for an OpenAlex work.
type OA struct {
	IsOA  bool   `json:"is_oa"`
	OAURL string `json:"oa_url"`
}

// Biblio holds bibliographic issue/page fields of an OpenAlex work.
type Biblio struct {
	Volume    string `json:"volume"`
	Issue     string `json:"issue"`
	FirstPage string `json:"first_page"`
	LastPage  string `json:"last_page"`
}

// Author models an authorship entry on an OpenAlex work.
type Author struct {
	RawAuthorName string        `json:"raw_author_name"`
	Author        AuthorProfile `json:"author"`
}

// AuthorProfile holds the canonical author profile inside an Author entry.
type AuthorProfile struct {
	DisplayName string `json:"display_name"`
	ORCID       string `json:"orcid"`
}

// SanitizeFilterValue strips OpenAlex filter syntax characters (commas, colons,
// pipes, quotes) and collapses whitespace.
func SanitizeFilterValue(s string) string {
	r := strings.NewReplacer(",", " ", ":", " ", "|", " ", "\"", " ")
	return strings.Join(strings.Fields(r.Replace(s)), " ")
}

// ReconstructAbstract rebuilds a plain-text abstract from an OpenAlex
// inverted index map.
func ReconstructAbstract(inv map[string][]int) string {
	if len(inv) == 0 {
		return ""
	}
	type wordPos struct {
		pos  int
		word string
	}
	var items []wordPos
	for word, positions := range inv {
		for _, pos := range positions {
			if pos >= 0 {
				items = append(items, wordPos{pos: pos, word: word})
			}
		}
	}
	if len(items) == 0 {
		return ""
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].pos < items[j].pos
	})
	words := make([]string, len(items))
	for i, it := range items {
		words[i] = it.word
	}
	return strings.Join(words, " ")
}

// ExtractVenue resolves the preferred venue display name and publisher from an
// OpenAlex location. It prefers RawSourceName when Source.DisplayName is
// entirely lowercase.
func ExtractVenue(loc *Location) (venue, publisher string) {
	if loc == nil {
		return "", ""
	}
	rawName := provider.CleanText(loc.RawSourceName)
	var dispName string
	if loc.Source != nil {
		dispName = provider.CleanText(loc.Source.DisplayName)
		publisher = provider.CleanText(loc.Source.HostOrganization)
	}
	if rawName != "" && (dispName == "" || !hasUppercase(dispName)) {
		venue = rawName
	} else if dispName != "" {
		venue = dispName
	} else {
		venue = rawName
	}
	return venue, publisher
}

func hasUppercase(s string) bool {
	for _, r := range s {
		if unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

// MapType maps an OpenAlex work type and primary location to Armari's canonical
// paper type and preprint flag.
func MapType(workType string, loc *Location, venue, doi string) (string, bool) {
	srcType := ""
	if loc != nil && loc.Source != nil {
		srcType = strings.ToLower(strings.TrimSpace(loc.Source.Type))
	}
	if ident.IsPreprintDOI(doi) || ident.IsPreprintVenue(venue) || srcType == "repository" {
		return "preprint", true
	}
	switch strings.ToLower(strings.TrimSpace(workType)) {
	case "preprint":
		return "preprint", true
	case "conference-paper":
		return "conference", false
	case "book":
		return "book", false
	case "book-chapter":
		return "chapter", false
	case "dissertation":
		return "thesis", false
	case "report":
		return "report", false
	case "article", "review":
		if srcType == "conference" {
			return "conference", false
		}
		return "article", false
	default:
		if srcType == "conference" {
			return "conference", false
		}
		return "other", false
	}
}
