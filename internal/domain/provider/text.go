// Package provider defines shared text normalization, creator parsing, and
// field classification helpers reused across upstream academic metadata sources.
package provider

import (
	"html"
	"regexp"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

var (
	xmlTagRe     = regexp.MustCompile(`<[^>]+>`)
	whitespaceRe = regexp.MustCompile(`\s+`)
)

// CleanText unescapes HTML entities, collapses whitespace, and trims edges.
func CleanText(s string) string {
	if s == "" {
		return ""
	}
	s = html.UnescapeString(s)
	return strings.TrimSpace(whitespaceRe.ReplaceAllString(s, " "))
}

// StripMarkupAndClean removes XML/HTML tags, unescapes HTML entities, and
// collapses whitespace.
func StripMarkupAndClean(s string) string {
	if s == "" {
		return ""
	}
	s = xmlTagRe.ReplaceAllString(s, " ")
	return CleanText(s)
}

// CleanORCID trims whitespace and strips standard https/http orcid.org prefixes.
func CleanORCID(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://orcid.org/")
	s = strings.TrimPrefix(s, "http://orcid.org/")
	return s
}

// SplitAuthorNameRaw parses a display name such as "Ashish Vaswani" or
// "Vaswani, Ashish" into an unnormalized model.Creator.
func SplitAuthorNameRaw(raw, orcid string) model.Creator {
	name := CleanText(raw)
	c := model.Creator{
		ORCID: CleanORCID(orcid),
		Role:  "author",
	}
	if name == "" {
		return c
	}
	if strings.Contains(name, ",") {
		parts := strings.SplitN(name, ",", 2)
		c.Family = strings.TrimSpace(parts[0])
		c.Given = strings.TrimSpace(parts[1])
		return c
	}
	fields := strings.Fields(name)
	if len(fields) == 1 {
		c.Literal = name
		return c
	}
	fam := model.FamilyStart(fields)
	c.Family = strings.Join(fields[fam:], " ")
	c.Given = strings.Join(fields[:fam], " ")
	return c
}

// SplitAuthorName parses a display name into a normalized model.Creator.
func SplitAuthorName(raw, orcid string) model.Creator {
	return model.NormalizeCreator(SplitAuthorNameRaw(raw, orcid))
}

// ParseISODatePrefix extracts an ISO-8601 date prefix (YYYY, YYYY-MM, or
// YYYY-MM-DD) and 4-digit year in [1800, 2100].
func ParseISODatePrefix(raw string) (date string, year int, ok bool) {
	s := strings.TrimSpace(raw)
	if len(s) < 4 {
		return "", 0, false
	}
	y, err := strconv.Atoi(s[:4])
	if err != nil || y < 1800 || y > 2100 {
		return "", 0, false
	}
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10], y, true
	}
	if len(s) >= 7 && s[4] == '-' {
		return s[:7], y, true
	}
	return s[:4], y, true
}

// IsPublicationField reports whether field is a formal publication-venue or
// bibliographic field where published records outrank preprints.
func IsPublicationField(field string) bool {
	switch field {
	case "type", "venue", "venue_short", "year", "date", "volume", "issue", "pages", "publisher", "doi":
		return true
	default:
		return false
	}
}
