package discover

import (
	"fmt"
	"slices"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// ReasonDBLPDefaultOff explains why DBLP is disabled by default per M-P-24.
const ReasonDBLPDefaultOff = "Disabled by default because DBLP may return Anubis anti-bot HTML challenges; enable manually if needed."

// ReasonS2RequiresKey explains why Semantic Scholar is not pre-selected when no API key is configured.
const ReasonS2RequiresKey = "Not pre-selected without a Semantic Scholar API key; configure a key or enable manually."

// SourceDescriptor describes the effective configuration state of one discovery source.
type SourceDescriptor struct {
	Name           string
	Enabled        bool
	DefaultEnabled bool
	HasAPIKey      bool
	DisabledReason string
	Description    string
	EndpointOrigin string
}

// canonicalDiscoverSources is the single list of built-in sources in display
// order; every helper below iterates it instead of naming sources one by one.
var canonicalDiscoverSources = []string{
	model.DiscoverSourceArXiv,
	model.DiscoverSourceOpenAlex,
	model.DiscoverSourceCrossref,
	model.DiscoverSourceOpenReview,
	model.DiscoverSourceSemanticScholar,
	model.DiscoverSourceDBLP,
	model.DiscoverSourceEuropePMC,
	model.DiscoverSourcePubMed,
	model.DiscoverSourceLacuna,
	model.DiscoverSourceAlphaXiv,
}

// CanonicalSources returns the built-in discovery source names in canonical order.
func CanonicalSources() []string {
	return slices.Clone(canonicalDiscoverSources)
}

// ForEachSourceConfig calls fn with every built-in source name and a pointer to
// its SourceConfig inside cfg, in canonical order. Use it instead of listing the
// sources by hand when applying something to every source.
func ForEachSourceConfig(cfg *AllSourcesConfig, fn func(name string, sc *SourceConfig)) {
	if cfg == nil || fn == nil {
		return
	}
	for _, name := range canonicalDiscoverSources {
		if sc, ok := SourceConfigPtr(cfg, name); ok {
			fn(name, sc)
		}
	}
}

// EnabledMap returns the Enabled flag of every built-in source keyed by name.
func EnabledMap(cfg AllSourcesConfig) map[string]bool {
	out := make(map[string]bool, len(canonicalDiscoverSources))
	ForEachSourceConfig(&cfg, func(name string, sc *SourceConfig) {
		out[name] = sc.Enabled
	})
	return out
}

// IsValidSource reports whether name is one of the canonical discover sources.
func IsValidSource(name string) bool {
	norm := strings.ToLower(strings.TrimSpace(name))
	for _, s := range canonicalDiscoverSources {
		if s == norm {
			return true
		}
	}
	return false
}

// DefaultSourceEnabled reports whether source should be initially pre-selected
// given the current AllSourcesConfig (M-P-24).
// arXiv, OpenAlex, Crossref, and OpenReview are pre-selected by default;
// Semantic Scholar is pre-selected when a Semantic Scholar API key is configured;
// DBLP, EuropePMC, PubMed, Lacuna, and alphaXiv default to off.
func DefaultSourceEnabled(source string, cfg AllSourcesConfig) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case model.DiscoverSourceArXiv,
		model.DiscoverSourceOpenAlex,
		model.DiscoverSourceCrossref,
		model.DiscoverSourceOpenReview:
		return true
	case model.DiscoverSourceSemanticScholar:
		return strings.TrimSpace(cfg.SemanticScholar.SemanticScholarAPIKey) != ""
	case model.DiscoverSourceDBLP,
		model.DiscoverSourceEuropePMC,
		model.DiscoverSourcePubMed,
		model.DiscoverSourceLacuna,
		model.DiscoverSourceAlphaXiv:
		return false
	default:
		return false
	}
}

// SourceConfigPtr returns a pointer to the named source's SourceConfig inside cfg.
func SourceConfigPtr(cfg *AllSourcesConfig, source string) (*SourceConfig, bool) {
	if cfg == nil {
		return nil, false
	}
	switch strings.ToLower(strings.TrimSpace(source)) {
	case model.DiscoverSourceArXiv:
		return &cfg.ArXiv, true
	case model.DiscoverSourceCrossref:
		return &cfg.Crossref, true
	case model.DiscoverSourceDBLP:
		return &cfg.DBLP, true
	case model.DiscoverSourceOpenAlex:
		return &cfg.OpenAlex, true
	case model.DiscoverSourceSemanticScholar:
		return &cfg.SemanticScholar, true
	case model.DiscoverSourceEuropePMC:
		return &cfg.EuropePMC, true
	case model.DiscoverSourcePubMed:
		return &cfg.PubMed, true
	case model.DiscoverSourceOpenReview:
		return &cfg.OpenReview, true
	case model.DiscoverSourceLacuna:
		return &cfg.Lacuna, true
	case model.DiscoverSourceAlphaXiv:
		return &cfg.AlphaXiv, true
	default:
		return nil, false
	}
}

// ResolveEffectiveConfig computes an effective AllSourcesConfig from base defaults,
// configured API keys, and explicit user source preferences ("用户取消勾选优先").
// When explicitSources is non-empty (e.g. per-query source selection), only those sources
// are enabled — even if a source is off by default (like DBLP, PubMed, or unkeyed S2).
func ResolveEffectiveConfig(base AllSourcesConfig, userPrefs map[string]bool, explicitSources []string) (AllSourcesConfig, error) {
	out := base
	if len(explicitSources) > 0 {
		allow := make(map[string]bool, len(explicitSources))
		for _, raw := range explicitSources {
			norm := strings.ToLower(strings.TrimSpace(raw))
			if !IsValidSource(norm) {
				return AllSourcesConfig{}, fmt.Errorf("discover: unknown source %q", raw)
			}
			allow[norm] = true
		}
		for _, src := range canonicalDiscoverSources {
			if ptr, ok := SourceConfigPtr(&out, src); ok {
				ptr.Enabled = allow[src]
			}
		}
		return out, nil
	}

	normalizedPrefs := make(map[string]bool, len(userPrefs))
	for k, v := range userPrefs {
		norm := strings.ToLower(strings.TrimSpace(k))
		if IsValidSource(norm) {
			normalizedPrefs[norm] = v
		}
	}

	for _, src := range canonicalDiscoverSources {
		ptr, ok := SourceConfigPtr(&out, src)
		if !ok {
			continue
		}
		enabled := DefaultSourceEnabled(src, base)
		if pref, hasPref := normalizedPrefs[src]; hasPref {
			enabled = pref
		}
		ptr.Enabled = enabled
	}
	return out, nil
}

// ListSourceDescriptors returns metadata and effective selection state for all
// built-in discovery sources in canonical display order.
func ListSourceDescriptors(base AllSourcesConfig, userPrefs map[string]bool) []SourceDescriptor {
	eff, _ := ResolveEffectiveConfig(base, userPrefs, nil)
	return []SourceDescriptor{
		{
			Name:           model.DiscoverSourceArXiv,
			Enabled:        eff.ArXiv.Enabled,
			DefaultEnabled: true,
			Description:    "arXiv preprints",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourceArXiv),
		},
		{
			Name:           model.DiscoverSourceOpenAlex,
			Enabled:        eff.OpenAlex.Enabled,
			DefaultEnabled: true,
			HasAPIKey:      strings.TrimSpace(base.OpenAlex.OpenAlexAPIKey) != "",
			Description:    "OpenAlex open catalog",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourceOpenAlex),
		},
		{
			Name:           model.DiscoverSourceCrossref,
			Enabled:        eff.Crossref.Enabled,
			DefaultEnabled: true,
			Description:    "Crossref metadata registry",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourceCrossref),
		},
		{
			Name:           model.DiscoverSourceOpenReview,
			Enabled:        eff.OpenReview.Enabled,
			DefaultEnabled: true,
			Description:    "OpenReview venues",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourceOpenReview),
		},
		{
			Name:           model.DiscoverSourceSemanticScholar,
			Enabled:        eff.SemanticScholar.Enabled,
			DefaultEnabled: DefaultSourceEnabled(model.DiscoverSourceSemanticScholar, base),
			HasAPIKey:      strings.TrimSpace(base.SemanticScholar.SemanticScholarAPIKey) != "",
			DisabledReason: conditionalReason(!eff.SemanticScholar.Enabled && strings.TrimSpace(base.SemanticScholar.SemanticScholarAPIKey) == "", ReasonS2RequiresKey),
			Description:    "Semantic Scholar corpus",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourceSemanticScholar),
		},
		{
			Name:           model.DiscoverSourceDBLP,
			Enabled:        eff.DBLP.Enabled,
			DefaultEnabled: false,
			DisabledReason: conditionalReason(!eff.DBLP.Enabled, ReasonDBLPDefaultOff),
			Description:    "DBLP computer science bibliography",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourceDBLP),
		},
		{
			Name:           model.DiscoverSourceEuropePMC,
			Enabled:        eff.EuropePMC.Enabled,
			DefaultEnabled: false,
			Description:    "Europe PMC biomedical literature",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourceEuropePMC),
		},
		{
			Name:           model.DiscoverSourcePubMed,
			Enabled:        eff.PubMed.Enabled,
			DefaultEnabled: false,
			HasAPIKey:      strings.TrimSpace(base.PubMed.PubMedAPIKey) != "",
			Description:    "PubMed E-utilities",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourcePubMed),
		},
		{
			Name:           model.DiscoverSourceLacuna,
			Enabled:        eff.Lacuna.Enabled,
			DefaultEnabled: false,
			Description:    "Lacuna Research ML/AI papers (no authors or abstracts in results)",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourceLacuna),
		},
		{
			Name:           model.DiscoverSourceAlphaXiv,
			Enabled:        eff.AlphaXiv.Enabled,
			DefaultEnabled: false,
			Description:    "alphaXiv paper search over your alphaXiv account (uses your alphaXiv assistant quota)",
			EndpointOrigin: SourceEndpointURL(base, model.DiscoverSourceAlphaXiv),
		},
	}
}

// SourceEndpointURL returns the configured (or default) base URL for source.
func SourceEndpointURL(cfg AllSourcesConfig, source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case model.DiscoverSourceArXiv:
		if u := strings.TrimSpace(cfg.ArXiv.BaseURL); u != "" {
			return u
		}
		return "https://export.arxiv.org"
	case model.DiscoverSourceCrossref:
		if u := strings.TrimSpace(cfg.Crossref.BaseURL); u != "" {
			return u
		}
		return "https://api.crossref.org"
	case model.DiscoverSourceDBLP:
		if u := strings.TrimSpace(cfg.DBLP.BaseURL); u != "" {
			return u
		}
		return "https://dblp.org"
	case model.DiscoverSourceOpenAlex:
		if u := strings.TrimSpace(cfg.OpenAlex.BaseURL); u != "" {
			return u
		}
		return "https://api.openalex.org"
	case model.DiscoverSourceSemanticScholar:
		if u := strings.TrimSpace(cfg.SemanticScholar.BaseURL); u != "" {
			return u
		}
		return "https://api.semanticscholar.org"
	case model.DiscoverSourceEuropePMC:
		if u := strings.TrimSpace(cfg.EuropePMC.BaseURL); u != "" {
			return u
		}
		return "https://www.ebi.ac.uk"
	case model.DiscoverSourcePubMed:
		if u := strings.TrimSpace(cfg.PubMed.BaseURL); u != "" {
			return u
		}
		return "https://eutils.ncbi.nlm.nih.gov"
	case model.DiscoverSourceOpenReview:
		if u := strings.TrimSpace(cfg.OpenReview.BaseURL); u != "" {
			return u
		}
		return "https://api2.openreview.net"
	case model.DiscoverSourceLacuna:
		if u := strings.TrimSpace(cfg.Lacuna.BaseURL); u != "" {
			return u
		}
		return defaultLacunaBaseURL
	case model.DiscoverSourceAlphaXiv:
		if u := strings.TrimSpace(cfg.AlphaXiv.BaseURL); u != "" {
			return u
		}
		return defaultAlphaXivBaseURL
	default:
		return ""
	}
}

func conditionalReason(cond bool, msg string) string {
	if !cond {
		return ""
	}
	return msg
}
