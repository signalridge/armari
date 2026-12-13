package model

import (
	"net/url"
	"strings"
)

// Canonical Extra keys for open-access PDF provenance shared across discover, scrape, library, ops, and wire.
const (
	ExtraKeyOpenAccessPDFURL   = "open_access_pdf_url"
	ExtraKeyOpenAccessEvidence = "oa_evidence"
)

// Canonical open-access evidence criterion identifiers.
const (
	OAEvidenceArXiv                   = "arxiv"
	OAEvidenceOpenAlexBestOALocation  = "openalex.best_oa_location.is_oa"
	OAEvidenceOpenAlexPrimaryLocation = "openalex.primary_location.is_oa"
	OAEvidenceEuropePMCOpenAccess     = "europepmc.isOpenAccess"
	OAEvidenceEuropePMCAvailabilityOA = "europepmc.availability_oa"
	OAEvidenceSemanticScholarOA       = "semanticscholar.isOpenAccess"
	OAEvidenceOpenReviewPDF           = "openreview.pdf"
	OAEvidenceUnpaywall               = "unpaywall"
)

// OpenAccessEvidence records the upstream source and criterion justifying why an
// open-access PDF URL may be downloaded automatically.
type OpenAccessEvidence struct {
	URL       string `json:"url"`
	Source    string `json:"source"`
	Criterion string `json:"criterion"`
}

// ParseOpenAccessEvidence extracts OpenAccessEvidence from a Paper or
// DiscoverResult Extra map, supporting both in-memory structs and JSON-decoded maps.
func ParseOpenAccessEvidence(extra map[string]any) (OpenAccessEvidence, bool) {
	if extra == nil {
		return OpenAccessEvidence{}, false
	}
	raw, ok := extra[ExtraKeyOpenAccessEvidence]
	if !ok || raw == nil {
		return OpenAccessEvidence{}, false
	}
	switch v := raw.(type) {
	case OpenAccessEvidence:
		if strings.TrimSpace(v.URL) == "" || strings.TrimSpace(v.Criterion) == "" {
			return OpenAccessEvidence{}, false
		}
		return v, true
	case *OpenAccessEvidence:
		if v == nil || strings.TrimSpace(v.URL) == "" || strings.TrimSpace(v.Criterion) == "" {
			return OpenAccessEvidence{}, false
		}
		return *v, true
	case map[string]any:
		ev := OpenAccessEvidence{}
		if s, ok := v["url"].(string); ok {
			ev.URL = strings.TrimSpace(s)
		}
		if s, ok := v["source"].(string); ok {
			ev.Source = strings.TrimSpace(s)
		}
		if s, ok := v["criterion"].(string); ok {
			ev.Criterion = strings.TrimSpace(s)
		}
		if ev.URL == "" || ev.Criterion == "" {
			return OpenAccessEvidence{}, false
		}
		return ev, true
	default:
		return OpenAccessEvidence{}, false
	}
}

func isCanonicalOACriterion(criterion string) bool {
	switch strings.TrimSpace(criterion) {
	case OAEvidenceArXiv,
		OAEvidenceOpenAlexBestOALocation,
		OAEvidenceOpenAlexPrimaryLocation,
		OAEvidenceEuropePMCOpenAccess,
		OAEvidenceEuropePMCAvailabilityOA,
		OAEvidenceSemanticScholarOA,
		OAEvidenceOpenReviewPDF,
		OAEvidenceUnpaywall:
		return true
	default:
		return false
	}
}

func isValidHTTPSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(u.Scheme, "https") && u.Hostname() != ""
}

// IsVerifiedOpenAccessEvidence validates that oaURL is a non-empty HTTPS URL
// backed by non-nil evidence pointing to the same URL with a canonical criterion.
func IsVerifiedOpenAccessEvidence(oaURL string, ev *OpenAccessEvidence) (OpenAccessEvidence, bool) {
	u := strings.TrimSpace(oaURL)
	if u == "" || !isValidHTTPSURL(u) || ev == nil {
		return OpenAccessEvidence{}, false
	}
	if strings.TrimSpace(ev.URL) != u || !isCanonicalOACriterion(ev.Criterion) {
		return OpenAccessEvidence{}, false
	}
	out := *ev
	out.URL = u
	out.Source = strings.TrimSpace(out.Source)
	out.Criterion = strings.TrimSpace(out.Criterion)
	return out, true
}

// VerifiedExtraOpenAccessEvidence extracts verified open-access evidence from
// direct candidate evidence or an extra map paired with oaURL.
func VerifiedExtraOpenAccessEvidence(oaURL string, extra map[string]any, direct *OpenAccessEvidence) (OpenAccessEvidence, bool) {
	if ev, ok := IsVerifiedOpenAccessEvidence(oaURL, direct); ok {
		return ev, true
	}
	if parsed, ok := ParseOpenAccessEvidence(extra); ok {
		return IsVerifiedOpenAccessEvidence(oaURL, &parsed)
	}
	return OpenAccessEvidence{}, false
}

// VerifiedPaperOpenAccessEvidence returns verified open-access evidence for paper
// from its Extra fields or normalized ArXivID.
func VerifiedPaperOpenAccessEvidence(paper Paper) (OpenAccessEvidence, bool) {
	if paper.Extra != nil {
		oaURL, _ := paper.Extra[ExtraKeyOpenAccessPDFURL].(string)
		if ev, ok := VerifiedExtraOpenAccessEvidence(oaURL, paper.Extra, nil); ok {
			return ev, true
		}
	}
	if aid := strings.TrimSpace(paper.ArXivID); aid != "" {
		clean := strings.TrimPrefix(strings.TrimPrefix(aid, "arXiv:"), "arxiv:")
		if clean != "" {
			return OpenAccessEvidence{
				URL:       "https://arxiv.org/pdf/" + clean,
				Source:    "arxiv",
				Criterion: OAEvidenceArXiv,
			}, true
		}
	}
	return OpenAccessEvidence{}, false
}
