package scrape

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestPrepareScholarSearch(t *testing.T) {
	ctx := context.Background()

	t.Run("offline mode blocks Scholar entry", func(t *testing.T) {
		mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
		_, err := PrepareScholarSearch(ctx, mgr, ScholarSearchRequest{
			Title:     "Attention Is All You Need",
			Confirmed: true,
		})
		if !errors.Is(err, privacy.ErrDenied) || !errors.Is(err, privacy.ErrOffline) {
			t.Fatalf("expected offline ErrDenied, got %v", err)
		}
	})

	t.Run("identifiers_only mode blocks sending title to Google Scholar", func(t *testing.T) {
		mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
		_, err := PrepareScholarSearch(ctx, mgr, ScholarSearchRequest{
			Title:     "Attention Is All You Need",
			Confirmed: true,
		})
		if !errors.Is(err, privacy.ErrDenied) || !errors.Is(err, privacy.ErrTitleQueryNotAllowed) {
			t.Fatalf("expected title query ErrDenied in identifiers_only mode, got %v", err)
		}
	})

	t.Run("private paper is never sent to Google Scholar", func(t *testing.T) {
		mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
		_, err := PrepareScholarSearch(ctx, mgr, ScholarSearchRequest{
			PaperID:   "p-priv",
			Private:   true,
			Title:     "Confidential Draft",
			Confirmed: true,
		})
		if !errors.Is(err, privacy.ErrDenied) || !errors.Is(err, privacy.ErrPrivatePaper) {
			t.Fatalf("expected private paper ErrDenied, got %v", err)
		}
	})

	t.Run("unconfirmed gesture returns disclosure without URL", func(t *testing.T) {
		mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
		plan, err := PrepareScholarSearch(ctx, mgr, ScholarSearchRequest{
			Title:     "Attention Is All You Need",
			Confirmed: false,
		})
		if err != nil {
			t.Fatalf("PrepareScholarSearch unconfirmed: %v", err)
		}
		if !plan.RequiresConfirmation || plan.Confirmed || plan.URL != "" {
			t.Fatalf("expected confirmation required with empty URL before gesture, got %+v", plan)
		}
		if !strings.Contains(plan.Disclosure, "Google") || plan.DisclosureKey != ScholarDisclosureKey {
			t.Fatalf("disclosure must explain title will be sent to Google with i18n key: %q key=%q", plan.Disclosure, plan.DisclosureKey)
		}
	})

	t.Run("confirmed gesture produces encoded Scholar search URL", func(t *testing.T) {
		mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
		plan, err := PrepareScholarSearch(ctx, mgr, ScholarSearchRequest{
			PaperID:   "p-1",
			Title:     "  Attention   Is All You Need ",
			Confirmed: true,
		})
		if err != nil {
			t.Fatalf("PrepareScholarSearch confirmed: %v", err)
		}
		if plan.RequiresConfirmation || !plan.Confirmed {
			t.Fatalf("expected confirmed plan, got %+v", plan)
		}
		want := "https://scholar.google.com/scholar?q=Attention+Is+All+You+Need"
		if plan.URL != want {
			t.Fatalf("URL = %q, want %q", plan.URL, want)
		}
	})

	t.Run("empty title fails with ErrInvalidInput", func(t *testing.T) {
		mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
		_, err := PrepareScholarSearch(ctx, mgr, ScholarSearchRequest{
			Title:     "   ",
			Confirmed: true,
		})
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput, got %v", err)
		}
	})

	t.Run("nil privacy checker fails closed", func(t *testing.T) {
		_, err := PrepareScholarSearch(ctx, nil, ScholarSearchRequest{
			Title:     "Some Title",
			Confirmed: true,
		})
		if !errors.Is(err, privacy.ErrDenied) {
			t.Fatalf("expected fail-closed privacy.ErrDenied, got %v", err)
		}
	})

	t.Run("BuildScholarSearchURL validates target host", func(t *testing.T) {
		u, err := BuildScholarSearchURL("Deep Learning")
		if err != nil {
			t.Fatalf("BuildScholarSearchURL: %v", err)
		}
		parsed, err := url.Parse(u)
		if err != nil || parsed.Scheme != "https" || parsed.Host != "scholar.google.com" {
			t.Fatalf("unexpected Scholar URL: %q (%v)", u, err)
		}
	})
}
