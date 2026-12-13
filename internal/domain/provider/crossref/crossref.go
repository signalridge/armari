// Package crossref defines the upstream wire types and stateless date helpers
// for the Crossref Works API.
package crossref

import (
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/provider"
)

// DefaultBaseURL is the default Crossref API base URL.
const DefaultBaseURL = "https://api.crossref.org"

// SingleResponse is the envelope returned by Crossref /works/{doi}.
type SingleResponse struct {
	Status  string `json:"status"`
	Message Work   `json:"message"`
}

// ListResponse is the envelope returned by Crossref /works search queries.
type ListResponse struct {
	Status  string `json:"status"`
	Message struct {
		Items []Work `json:"items"`
	} `json:"message"`
}

// Work models a Crossref work record.
type Work struct {
	DOI                 string   `json:"DOI"`
	URL                 string   `json:"URL"`
	Type                string   `json:"type"`
	Title               []string `json:"title"`
	Subtitle            []string `json:"subtitle"`
	ContainerTitle      []string `json:"container-title"`
	ShortContainerTitle []string `json:"short-container-title"`
	Volume              string   `json:"volume"`
	Issue               string   `json:"issue"`
	Page                string   `json:"page"`
	Publisher           string   `json:"publisher"`
	Language            string   `json:"language"`
	Abstract            string   `json:"abstract"`
	IsReferencedByCount int      `json:"is-referenced-by-count"`
	Author              []Author `json:"author"`
	Published           *Date    `json:"published"`
	PublishedPrint      *Date    `json:"published-print"`
	PublishedOnline     *Date    `json:"published-online"`
	Issued              *Date    `json:"issued"`
	Event               *Event   `json:"event"`
	Link                []Link   `json:"link"`
}

// Author models an author entry in a Crossref work.
type Author struct {
	Family string `json:"family"`
	Given  string `json:"given"`
	Name   string `json:"name"`
	ORCID  string `json:"ORCID"`
}

// Date holds Crossref date-parts arrays.
type Date struct {
	DateParts [][]int `json:"date-parts"`
}

// Event holds conference event metadata in a Crossref work.
type Event struct {
	Name    string `json:"name"`
	Acronym string `json:"acronym"`
}

// Link holds a resource link on a Crossref work.
type Link struct {
	URL         string `json:"URL"`
	ContentType string `json:"content-type"`
}

// PickDate extracts the first valid ISO-8601 date prefix and year from dates
// ordered by preference.
func PickDate(dates ...*Date) (string, *int) {
	for _, d := range dates {
		if d == nil || len(d.DateParts) == 0 || len(d.DateParts[0]) == 0 {
			continue
		}
		parts := d.DateParts[0]
		y := parts[0]
		if y <= 0 {
			continue
		}
		year := y
		switch {
		case len(parts) >= 3 && parts[1] >= 1 && parts[1] <= 12 && parts[2] >= 1 && parts[2] <= 31:
			return fmt.Sprintf("%04d-%02d-%02d", y, parts[1], parts[2]), &year
		case len(parts) >= 2 && parts[1] >= 1 && parts[1] <= 12:
			return fmt.Sprintf("%04d-%02d", y, parts[1]), &year
		default:
			return fmt.Sprintf("%04d", y), &year
		}
	}
	return "", nil
}

// ExtractTitle builds the full display title for a Crossref work, appending
// Subtitle[0] when present and not already contained in Title[0].
func ExtractTitle(w Work) string {
	if len(w.Title) == 0 {
		return ""
	}
	mainTitle := provider.CleanText(w.Title[0])
	if mainTitle == "" {
		return ""
	}
	if len(w.Subtitle) > 0 {
		sub := provider.CleanText(w.Subtitle[0])
		if sub != "" && !strings.Contains(strings.ToLower(mainTitle), strings.ToLower(sub)) {
			return mainTitle + ": " + sub
		}
	}
	return mainTitle
}

// MapType maps a Crossref work type to Armari's canonical paper type and
// preprint flag.
func MapType(t string) (paperType string, isPreprint bool) {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "journal-article":
		return "article", false
	case "proceedings-paper":
		return "conference", false
	case "posted-content":
		return "preprint", true
	case "book", "monograph", "edited-book", "reference-book":
		return "book", false
	case "book-chapter", "book-section", "book-part":
		return "chapter", false
	case "dissertation":
		return "thesis", false
	case "report":
		return "report", false
	default:
		return "other", false
	}
}
