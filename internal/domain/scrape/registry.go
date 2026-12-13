package scrape

import (
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
)

// AllSourcesConfig configures the built-in metadata sources: the five M1
// sources plus PubMed (spec.md §6.2).
type AllSourcesConfig struct {
	Privacy         privacy.Checker
	ArXiv           SourceConfig
	Crossref        SourceConfig
	DBLP            SourceConfig
	OpenAlex        SourceConfig
	SemanticScholar SourceConfig
	// PubMed configures the NCBI E-utilities source. The zero value leaves it
	// disabled, so callers that build the struct literally opt in explicitly.
	PubMed SourceConfig
	// PubMedAPIKey is the optional NCBI API key (raises the polite rate limit).
	PubMedAPIKey string
}

// DefaultAllSourcesConfig returns a default configuration with all five M1
// sources and PubMed enabled and polite rate limits. Every request still goes
// through the privacy checker and outbound approvals.
func DefaultAllSourcesConfig(checker privacy.Checker) AllSourcesConfig {
	return AllSourcesConfig{
		Privacy: checker,
		ArXiv: SourceConfig{
			Enabled:     true,
			MinInterval: 3 * time.Second,
			MaxRetries:  2,
			BaseBackoff: time.Second,
		},
		Crossref: SourceConfig{
			Enabled:     true,
			MinInterval: 100 * time.Millisecond,
			MaxRetries:  2,
			BaseBackoff: 500 * time.Millisecond,
		},
		DBLP: SourceConfig{
			Enabled:     true,
			MinInterval: 1 * time.Second,
			MaxRetries:  2,
			BaseBackoff: 500 * time.Millisecond,
		},
		OpenAlex: SourceConfig{
			Enabled:     true,
			MinInterval: 150 * time.Millisecond,
			MaxRetries:  2,
			BaseBackoff: 500 * time.Millisecond,
		},
		SemanticScholar: SourceConfig{
			Enabled:     true,
			MinInterval: 1100 * time.Millisecond,
			MaxRetries:  2,
			BaseBackoff: time.Second,
		},
		PubMed: SourceConfig{
			Enabled:     true,
			MaxRetries:  2,
			BaseBackoff: 500 * time.Millisecond,
		},
	}
}

// NewDefaultScrapers builds identifier and title Scrapers for the built-in
// metadata sources (Crossref, arXiv, DBLP, OpenAlex, Semantic Scholar, PubMed)
// in recommended query order. PubMed comes last: it is the biomedical fallback.
func NewDefaultScrapers(cfg AllSourcesConfig) []Scraper {
	withPrivacy := func(sc SourceConfig) SourceConfig {
		if sc.Privacy == nil {
			sc.Privacy = cfg.Privacy
		}
		return sc
	}

	crID, crTitle := NewCrossrefScrapers(withPrivacy(cfg.Crossref))
	axID, axTitle := NewArXivScrapers(withPrivacy(cfg.ArXiv))
	dbID, dbTitle := NewDBLPScrapers(withPrivacy(cfg.DBLP))
	oaID, oaTitle := NewOpenAlexScrapers(withPrivacy(cfg.OpenAlex))
	s2ID, s2Title := NewSemanticScholarScrapers(withPrivacy(cfg.SemanticScholar))

	pmID, pmTitle := NewPubMedScrapers(withPrivacy(cfg.PubMed), WithPubMedAPIKey(cfg.PubMedAPIKey))

	return []Scraper{
		crID, axID, dbID, oaID, s2ID, pmID,
		crTitle, dbTitle, oaTitle, s2Title, axTitle, pmTitle,
	}
}
