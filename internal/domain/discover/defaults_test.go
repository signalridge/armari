package discover

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestDefaultsConditionalS2UserOverrideAndExplicitEnable(t *testing.T) {
	priv := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	cfg := DefaultAllSourcesConfig(priv)

	// 1. Initial defaults without Semantic Scholar API key:
	// arXiv, OpenAlex, Crossref, OpenReview pre-selected;
	// Semantic Scholar, DBLP (with reason), EuropePMC, PubMed off.
	list := ListSourceDescriptors(cfg, nil)
	if len(list) != 10 {
		t.Fatalf("expected 10 sources, got %d", len(list))
	}
	byName := make(map[string]SourceDescriptor, len(list))
	for _, item := range list {
		byName[item.Name] = item
	}
	for _, wantOn := range []string{
		model.DiscoverSourceArXiv,
		model.DiscoverSourceOpenAlex,
		model.DiscoverSourceCrossref,
		model.DiscoverSourceOpenReview,
	} {
		if !byName[wantOn].Enabled || !byName[wantOn].DefaultEnabled {
			t.Errorf("expected %s enabled by default, got %+v", wantOn, byName[wantOn])
		}
	}
	for _, wantOff := range []string{
		model.DiscoverSourceSemanticScholar,
		model.DiscoverSourceDBLP,
		model.DiscoverSourceEuropePMC,
		model.DiscoverSourcePubMed,
		model.DiscoverSourceLacuna,
	} {
		if byName[wantOff].Enabled || byName[wantOff].DefaultEnabled {
			t.Errorf("expected %s off by default, got %+v", wantOff, byName[wantOff])
		}
	}
	if byName[model.DiscoverSourceDBLP].DisabledReason == "" {
		t.Errorf("expected non-empty DisabledReason explaining why DBLP defaults off")
	}

	// 2. Configuring a Semantic Scholar API key adds S2 to default pre-selection.
	cfgWithS2 := cfg
	cfgWithS2.SemanticScholar.SemanticScholarAPIKey = "s2-test-key"
	byNameKey := make(map[string]SourceDescriptor, 8)
	for _, item := range ListSourceDescriptors(cfgWithS2, nil) {
		byNameKey[item.Name] = item
	}
	if !byNameKey[model.DiscoverSourceSemanticScholar].DefaultEnabled || !byNameKey[model.DiscoverSourceSemanticScholar].Enabled || !byNameKey[model.DiscoverSourceSemanticScholar].HasAPIKey {
		t.Fatalf("expected S2 auto-enabled when API key configured, got %+v", byNameKey[model.DiscoverSourceSemanticScholar])
	}

	// 3. Explicit user unchecking overrides both initial defaults AND API key pre-selection.
	userPrefs := map[string]bool{
		model.DiscoverSourceSemanticScholar: false,
		model.DiscoverSourceArXiv:           false,
		model.DiscoverSourceDBLP:            true,
	}
	byNamePref := make(map[string]SourceDescriptor, 8)
	for _, item := range ListSourceDescriptors(cfgWithS2, userPrefs) {
		byNamePref[item.Name] = item
	}
	if !byNamePref[model.DiscoverSourceSemanticScholar].DefaultEnabled {
		t.Errorf("DefaultEnabled should remain true when S2 key present")
	}
	if byNamePref[model.DiscoverSourceSemanticScholar].Enabled {
		t.Errorf("user uncheck must override S2 API key pre-selection")
	}
	if byNamePref[model.DiscoverSourceArXiv].Enabled {
		t.Errorf("user uncheck must override arXiv initial default")
	}
	if !byNamePref[model.DiscoverSourceDBLP].Enabled {
		t.Errorf("explicit user opt-in must enable DBLP")
	}

	// 4. Per-query explicit source list overrides defaults even for default-off sources.
	var dblpHits atomic.Int32
	dblpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dblpHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustReadTestdata(t, "dblp_search.json"))
	}))
	defer dblpSrv.Close()

	cfgRun := cfgWithS2
	cfgRun.DBLP.BaseURL = dblpSrv.URL
	cfgRun.DBLP.DisableRateLimit = true

	svc := NewService(cfgRun)
	eff, err := ResolveEffectiveConfig(cfgRun, userPrefs, []string{model.DiscoverSourceDBLP})
	if err != nil {
		t.Fatalf("ResolveEffectiveConfig explicit dblp: %v", err)
	}
	if !eff.DBLP.Enabled || eff.ArXiv.Enabled || eff.OpenAlex.Enabled {
		t.Fatalf("unexpected effective config for explicit [dblp]: %+v", eff)
	}
	resp, err := svc.SearchSources(context.Background(), Query{Keywords: "attention", Limit: 5}, map[string]bool{
		model.DiscoverSourceDBLP: eff.DBLP.Enabled,
	})
	if err != nil {
		t.Fatalf("SearchSources: %v", err)
	}
	if dblpHits.Load() != 1 {
		t.Fatalf("expected explicit [dblp] search to hit DBLP once, got %d", dblpHits.Load())
	}
	if len(resp.Results) == 0 {
		t.Fatalf("expected results from DBLP replay fixture")
	}

	if _, err := ResolveEffectiveConfig(cfgRun, nil, []string{"unknown_source"}); err == nil {
		t.Fatalf("expected unknown source name to fail validation")
	}
}
