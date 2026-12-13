package ident

import (
	"net/url"
	"regexp"
	"strings"
)

// URLIdentifiers holds normalized bibliographic identifiers extracted locally
// from a paper or publisher URL without making network requests (M-P-01/02, §6.2).
type URLIdentifiers struct {
	DOI          string
	ArXivID      string
	ArXivVersion string
}

var biorxivDOISuffixRe = regexp.MustCompile(`^10\.1101/\d{4}\.\d{2}\.\d{2}\.\d+(?:v\d+)?`)

// ExtractURLIdentifiers extracts normalized DOI and arXiv identifiers from an
// http or https URL path and query parameters.
func ExtractURLIdentifiers(rawURL string) URLIdentifiers {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return URLIdentifiers{}
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return URLIdentifiers{}
	}

	var out URLIdentifiers

	// Inspect the unescaped path first so query/fragment strings never pollute a DOI suffix.
	pathStr := u.Path
	if unesc, err := url.PathUnescape(u.EscapedPath()); err == nil && unesc != "" {
		pathStr = unesc
	}
	host := strings.ToLower(u.Hostname())

	if dois := FindDOIMatches(pathStr); len(dois) > 0 {
		doi := dois[0].DOI
		if strings.Contains(host, "biorxiv.org") || strings.Contains(host, "medrxiv.org") {
			if m := biorxivDOISuffixRe.FindString(doi); m != "" {
				// Strip bioRxiv/medRxiv view suffixes (.full, .full.pdf, .abstract) and version suffix.
				if vIdx := strings.LastIndex(m, "v"); vIdx > strings.LastIndex(m, ".") {
					m = m[:vIdx]
				}
				doi = m
			}
		}
		for _, ext := range []string{".pdf", ".html"} {
			if strings.HasSuffix(doi, ext) {
				if trimmedDOI, ok := NormalizeDOI(strings.TrimSuffix(doi, ext)); ok {
					doi = trimmedDOI
				}
				break
			}
		}
		out.DOI = doi
	}

	if out.DOI == "" {
		q := u.Query()
		for _, key := range []string{"doi", "DOI"} {
			if v := strings.TrimSpace(q.Get(key)); v != "" {
				if norm, ok := NormalizeDOI(v); ok {
					out.DOI = norm
					break
				}
			}
		}
	}

	if aid, ver, ok := extractArXivFromURL(u, pathStr, out.DOI); ok {
		out.ArXivID = aid
		out.ArXivVersion = ver
	}
	return out
}

func extractArXivFromURL(u *url.URL, pathStr, extractedDOI string) (string, string, bool) {
	if strings.HasPrefix(extractedDOI, "10.48550/arxiv.") {
		if aid, ver, ok := NormalizeArXiv(strings.TrimPrefix(extractedDOI, "10.48550/arxiv.")); ok {
			return aid, ver, true
		}
	}
	if matches := FindArXivIDs(u.Scheme + "://" + u.Host + pathStr); len(matches) > 0 {
		return matches[0].ID, matches[0].Version, true
	}
	return "", "", false
}

// IsArXivHTTPSURL reports whether raw is an https:// URL hosted on arxiv.org
// (arxiv.org, www.arxiv.org, or export.arxiv.org) with no userinfo.
func IsArXivHTTPSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	switch host {
	case "arxiv.org", "www.arxiv.org", "export.arxiv.org":
		return true
	default:
		return false
	}
}
