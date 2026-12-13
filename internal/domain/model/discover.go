package model

// Canonical discover data-source identifiers.
const (
	DiscoverSourceArXiv           = "arxiv"
	DiscoverSourceCrossref        = "crossref"
	DiscoverSourceDBLP            = "dblp"
	DiscoverSourceOpenAlex        = "openalex"
	DiscoverSourceSemanticScholar = "semanticscholar"
	DiscoverSourceEuropePMC       = "europepmc"
	DiscoverSourcePubMed          = "pubmed"
	DiscoverSourceOpenReview      = "openreview"
	DiscoverSourceLacuna          = "lacuna"
	DiscoverSourceAlphaXiv        = "alphaxiv"
)

// Provider execution status values reported in DiscoverProviderStatus.
const (
	ProviderStatusOK          = "ok"
	ProviderStatusError       = "error"
	ProviderStatusRateLimited = "rate_limited"
	ProviderStatusDisabled    = "disabled"
)

// DiscoverRateLimit captures rate-limit and quota header details returned by
// an upstream source (notably OpenAlex x-ratelimit-* headers).
type DiscoverRateLimit struct {
	Limit        *int     `json:"limit,omitempty"`
	Remaining    *int     `json:"remaining,omitempty"`
	ResetSeconds *int64   `json:"resetSeconds,omitempty"`
	LimitUSD     *float64 `json:"limitUsd,omitempty"`
	RemainingUSD *float64 `json:"remainingUsd,omitempty"`
	CostUSD      *float64 `json:"costUsd,omitempty"`
	Exhausted    bool     `json:"exhausted,omitempty"`
	QuotaNotice  string   `json:"quotaNotice,omitempty"`
}

// DiscoverProviderStatus reports the per-source outcome of a discover search.
type DiscoverProviderStatus struct {
	Source     string             `json:"source"`
	Status     string             `json:"status"` // ok, error, rate_limited, disabled
	Count      int                `json:"count"`
	DurationMs int64              `json:"durationMs"`
	Error      string             `json:"error,omitempty"`
	ErrorClass string             `json:"errorClass,omitempty"` // transient, needs_user, permanent
	RateLimit  *DiscoverRateLimit `json:"rateLimit,omitempty"`
}
